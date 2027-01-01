package gate_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/AttODao/ace-lab/internal/gate"
)

type shutdownStubBackend struct {
	name          string
	runs          atomic.Int32
	stops         atomic.Int32
	shutdownCalls atomic.Int32
	shutdownErr   error
}

func (s *shutdownStubBackend) SubmitOrRun(_ context.Context, req gate.ExecRequest) (gate.ExecOutcome, error) {
	s.runs.Add(1)
	return gate.ExecOutcome{JobID: req.JobID, Status: gate.ExecStatusPassed, Output: s.name}, nil
}

func (s *shutdownStubBackend) StopSession(_ context.Context, _ string) error {
	s.stops.Add(1)
	return nil
}

func (s *shutdownStubBackend) Shutdown(_ context.Context) error {
	s.shutdownCalls.Add(1)
	return s.shutdownErr
}

func TestExecutionRouterDefaultGuardConcurrencyAndShutdown(t *testing.T) {
	local := &shutdownStubBackend{name: "local"}
	offload := &shutdownStubBackend{name: "offload", shutdownErr: errors.New("offload shutdown err")}
	extra := &shutdownStubBackend{name: "gpu"}
	shadow := &shutdownStubBackend{name: "shadow"}

	router := &gate.ExecutionRouter{}
	router.Register("local", local)
	router.Register("offload", offload)
	router.Register("gpu", extra)
	// "default" must be rejected and never shadow default routing. A heavy request routes to
	// Offload under the documented default-routing contract (lock_class=heavy).
	router.Register("default", shadow)

	out, err := router.SubmitOrRun(context.Background(), gate.ExecRequest{JobID: "j1", Backend: "default", LockClass: "heavy"})
	if err != nil || out.Output != "offload" {
		t.Fatalf("default backend routed to %q (err=%v), want offload", out.Output, err)
	}
	if out.ExecutedBackend != "offload" || out.RoutingReason != "lock_class=heavy" {
		t.Fatalf("default backend attribution = (%q, %q), want (offload, lock_class=heavy)", out.ExecutedBackend, out.RoutingReason)
	}
	if shadow.runs.Load() != 0 {
		t.Fatalf("rejected 'default' backend ran %d times, want 0", shadow.runs.Load())
	}

	// Concurrent Register / SubmitOrRun / StopSession under -race.
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			router.Register("gpu", extra)
			if _, serr := router.SubmitOrRun(context.Background(), gate.ExecRequest{JobID: "j", Backend: "gpu"}); serr != nil {
				t.Errorf("SubmitOrRun(gpu): %v", serr)
			}
			if serr := router.StopSession(context.Background(), "s1"); serr != nil {
				t.Errorf("StopSession: %v", serr)
			}
		}()
	}
	wg.Wait()

	// Shutdown forwards to Local, Offload, and Extra and joins errors.
	if serr := router.Shutdown(context.Background()); serr == nil || !errors.Is(serr, offload.shutdownErr) {
		t.Fatalf("Shutdown err = %v, want offload shutdown error", serr)
	}
	if local.shutdownCalls.Load() != 1 || offload.shutdownCalls.Load() != 1 || extra.shutdownCalls.Load() != 1 {
		t.Fatalf("Shutdown counts local=%d offload=%d extra=%d, want 1/1/1",
			local.shutdownCalls.Load(), offload.shutdownCalls.Load(), extra.shutdownCalls.Load())
	}

	// Shared backend registered under multiple slots must only receive StopSession and Shutdown once.
	shared := &shutdownStubBackend{name: "shared"}
	dedupRouter := &gate.ExecutionRouter{}
	dedupRouter.Register("local", shared)
	dedupRouter.Register("offload", shared)
	dedupRouter.Register("alias", shared)
	if err := dedupRouter.StopSession(context.Background(), "sess-dedup"); err != nil {
		t.Fatalf("dedup StopSession: %v", err)
	}
	if shared.stops.Load() != 1 {
		t.Fatalf("shared backend StopSession count = %d, want 1", shared.stops.Load())
	}
	if err := dedupRouter.Shutdown(context.Background()); err != nil {
		t.Fatalf("dedup Shutdown: %v", err)
	}
	if shared.shutdownCalls.Load() != 1 {
		t.Fatalf("shared backend Shutdown count = %d, want 1", shared.shutdownCalls.Load())
	}
}
