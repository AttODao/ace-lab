package acp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/AttODao/ace-lab/internal/config"
)

func TestMiddlewareChainNilAndUnknownIDFailClosed(t *testing.T) {
	ctx := context.Background()
	mctx := MiddlewareContext{SessionID: "s-mw-hard", TurnSeq: 1, RoleID: "implementer", ModelID: "m1"}

	t.Run("empty_ids_passes_through_even_on_nil_chain", func(t *testing.T) {
		var nilChain *MiddlewareChain
		got, err := nilChain.RunPrePrompt(ctx, nil, mctx, "hello")
		if err != nil || got != "hello" {
			t.Fatalf("nil.RunPrePrompt(nil) = (%q, %v), want (%q, nil)", got, err, "hello")
		}
		got, err = nilChain.RunPostResponse(ctx, []string{}, mctx, "world")
		if err != nil || got != "world" {
			t.Fatalf("nil.RunPostResponse(empty) = (%q, %v), want (%q, nil)", got, err, "world")
		}
	})

	t.Run("nil_chain_with_configured_ids_fails_closed", func(t *testing.T) {
		var nilChain *MiddlewareChain
		if _, err := nilChain.RunPrePrompt(ctx, []string{"mw-a"}, mctx, "hello"); !errors.Is(err, ErrMiddlewareFailed) {
			t.Fatalf("nil.RunPrePrompt(mw-a) err = %v, want ErrMiddlewareFailed", err)
		}
		if _, err := nilChain.RunPostResponse(ctx, []string{"mw-a"}, mctx, "world"); !errors.Is(err, ErrMiddlewareFailed) {
			t.Fatalf("nil.RunPostResponse(mw-a) err = %v, want ErrMiddlewareFailed", err)
		}
	})

	t.Run("unknown_id_fails_closed_with_zero_side_effects_even_with_fail_open_peers", func(t *testing.T) {
		var calls atomic.Int64
		mwFailOpen := &funcMiddleware{
			id: "mw-open",
			prePrompt: func(_ context.Context, _ MiddlewareContext, p string) (string, error) {
				calls.Add(1)
				return p + "[open]", nil
			},
			postResponse: func(_ context.Context, _ MiddlewareContext, r string) (string, error) {
				calls.Add(1)
				return r + "[open]", nil
			},
		}
		chain := NewMiddlewareChain(mwFailOpen)

		if _, err := chain.RunPrePrompt(ctx, []string{"mw-open", "mw-unknown"}, mctx, "hello"); !errors.Is(err, ErrMiddlewareFailed) {
			t.Fatalf("RunPrePrompt unknown ID err = %v, want ErrMiddlewareFailed", err)
		}
		if _, err := chain.RunPostResponse(ctx, []string{"mw-open", "mw-unknown"}, mctx, "world"); !errors.Is(err, ErrMiddlewareFailed) {
			t.Fatalf("RunPostResponse unknown ID err = %v, want ErrMiddlewareFailed", err)
		}
		if _, err := chain.RunPrePrompt(ctx, []string{""}, mctx, "hello"); !errors.Is(err, ErrMiddlewareFailed) {
			t.Fatalf("RunPrePrompt empty ID err = %v, want ErrMiddlewareFailed", err)
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("registered peer middleware executed %d times despite unknown ID in chain, want 0", got)
		}
	})
}

func TestSpecMiddlewareFailClosedHTTPAndStdioVectors(t *testing.T) {
	ctx := context.Background()
	mctx := MiddlewareContext{SessionID: "s-mw-fc", TurnSeq: 2, RoleID: "implementer", ModelID: "m1"}

	releaseBlock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write([]byte(`{"text":"transformed"}`)); err != nil {
				t.Errorf("write /ok: %v", err)
			}
		case "/http-500":
			http.Error(w, "internal error", http.StatusInternalServerError)
		case "/http-302":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/bad-json":
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write([]byte(`{not-json`)); err != nil {
				t.Errorf("write /bad-json: %v", err)
			}
		case "/missing-text":
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write([]byte(`{"other":"value"}`)); err != nil {
				t.Errorf("write /missing-text: %v", err)
			}
		case "/null-text":
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write([]byte(`{"text":null}`)); err != nil {
				t.Errorf("write /null-text: %v", err)
			}
		case "/block":
			select {
			case <-r.Context().Done():
			case <-releaseBlock:
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		close(releaseBlock)
		srv.CloseClientConnections()
		srv.Close()
	})

	t.Run("positive_valid_http_json", func(t *testing.T) {
		mw, err := NewMiddlewareFromSpec(config.MiddlewareSpec{
			ID:       "mw-http-ok",
			Kind:     "http_json",
			Endpoint: srv.URL + "/ok",
			Stage:    "both",
			TimeoutS: 5,
			FailOpen: false,
		})
		if err != nil {
			t.Fatalf("NewMiddlewareFromSpec: %v", err)
		}
		chain := NewMiddlewareChain(mw)
		got, err := chain.RunPrePrompt(ctx, []string{"mw-http-ok"}, mctx, "orig")
		if err != nil || got != "transformed" {
			t.Fatalf("RunPrePrompt = (%q, %v), want (%q, nil)", got, err, "transformed")
		}
	})

	httpFailCases := []struct {
		name string
		path string
	}{
		{name: "http_500", path: "/http-500"},
		{name: "http_302_redirect_refused", path: "/http-302"},
		{name: "malformed_json", path: "/bad-json"},
		{name: "missing_text_field", path: "/missing-text"},
		{name: "null_text_field", path: "/null-text"},
	}
	for _, tc := range httpFailCases {
		t.Run("http_fail_closed_"+tc.name, func(t *testing.T) {
			var warnings atomic.Int64
			mw, err := NewMiddlewareFromSpec(config.MiddlewareSpec{
				ID:       "mw-" + tc.name,
				Kind:     "http_json",
				Endpoint: srv.URL + tc.path,
				Stage:    "both",
				TimeoutS: 5,
				FailOpen: false,
			})
			if err != nil {
				t.Fatalf("NewMiddlewareFromSpec: %v", err)
			}
			chain := NewMiddlewareChain(mw)
			chain.SetOnWarning(func(_, _ string, _ MiddlewareContext, _ error) {
				warnings.Add(1)
			})
			if _, err := chain.RunPrePrompt(ctx, []string{mw.ID()}, mctx, "orig"); !errors.Is(err, ErrMiddlewareFailed) {
				t.Fatalf("RunPrePrompt(%s) err = %v, want ErrMiddlewareFailed", tc.name, err)
			}
			if _, err := chain.RunPostResponse(ctx, []string{mw.ID()}, mctx, "orig"); !errors.Is(err, ErrMiddlewareFailed) {
				t.Fatalf("RunPostResponse(%s) err = %v, want ErrMiddlewareFailed", tc.name, err)
			}
			if got := warnings.Load(); got != 0 {
				t.Fatalf("fail-closed middleware emitted %d fail-open warnings, want 0", got)
			}
		})
	}

	t.Run("http_fail_closed_timeout", func(t *testing.T) {
		mw, err := NewMiddlewareFromSpec(config.MiddlewareSpec{
			ID:       "mw-http-timeout",
			Kind:     "http_json",
			Endpoint: srv.URL + "/block",
			Stage:    "both",
			TimeoutS: 1,
			FailOpen: false,
		})
		if err != nil {
			t.Fatalf("NewMiddlewareFromSpec: %v", err)
		}
		chain := NewMiddlewareChain(mw)
		_, rerr := chain.RunPrePrompt(ctx, []string{mw.ID()}, mctx, "orig")
		if !errors.Is(rerr, ErrMiddlewareFailed) || !errors.Is(rerr, context.DeadlineExceeded) {
			t.Fatalf("RunPrePrompt(timeout) err = %v, want wrapping ErrMiddlewareFailed and DeadlineExceeded", rerr)
		}
	})

	t.Run("stdio_fail_closed_nonzero_exit", func(t *testing.T) {
		mw, err := NewMiddlewareFromSpec(config.MiddlewareSpec{
			ID:       "mw-stdio-exit",
			Kind:     "command_stdio",
			Command:  []string{"sh", "-c", "echo boom >&2; exit 2"},
			Stage:    "both",
			TimeoutS: 5,
			FailOpen: false,
		})
		if err != nil {
			t.Fatalf("NewMiddlewareFromSpec: %v", err)
		}
		chain := NewMiddlewareChain(mw)
		_, rerr := chain.RunPrePrompt(ctx, []string{mw.ID()}, mctx, "orig")
		if !errors.Is(rerr, ErrMiddlewareFailed) || !strings.Contains(rerr.Error(), "boom") {
			t.Fatalf("RunPrePrompt(stdio nonzero) err = %v, want ErrMiddlewareFailed mentioning boom", rerr)
		}
	})

	t.Run("stdio_fail_closed_malformed_and_missing_text", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			out  string
		}{
			{name: "invalid_json", out: "not-json"},
			{name: "empty_object", out: "{}"},
			{name: "null_payload", out: "null"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mw, err := NewMiddlewareFromSpec(config.MiddlewareSpec{
					ID:       "mw-stdio-" + tc.name,
					Kind:     "command_stdio",
					Command:  []string{"printf", "%s", tc.out},
					Stage:    "both",
					TimeoutS: 5,
					FailOpen: false,
				})
				if err != nil {
					t.Fatalf("NewMiddlewareFromSpec: %v", err)
				}
				chain := NewMiddlewareChain(mw)
				if _, rerr := chain.RunPostResponse(ctx, []string{mw.ID()}, mctx, "orig"); !errors.Is(rerr, ErrMiddlewareFailed) {
					t.Fatalf("RunPostResponse(%s) err = %v, want ErrMiddlewareFailed", tc.name, rerr)
				}
			})
		}
	})

	t.Run("stdio_fail_closed_timeout", func(t *testing.T) {
		mw, err := NewMiddlewareFromSpec(config.MiddlewareSpec{
			ID:       "mw-stdio-timeout",
			Kind:     "command_stdio",
			Command:  []string{"sh", "-c", "exec sleep 30"},
			Stage:    "both",
			TimeoutS: 1,
			FailOpen: false,
		})
		if err != nil {
			t.Fatalf("NewMiddlewareFromSpec: %v", err)
		}
		chain := NewMiddlewareChain(mw)
		_, rerr := chain.RunPostResponse(ctx, []string{mw.ID()}, mctx, "orig")
		if !errors.Is(rerr, ErrMiddlewareFailed) || !errors.Is(rerr, context.DeadlineExceeded) {
			t.Fatalf("RunPostResponse(stdio timeout) err = %v, want wrapping ErrMiddlewareFailed and DeadlineExceeded", rerr)
		}
	})
}
