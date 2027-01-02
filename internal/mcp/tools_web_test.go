package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/procutil"
)

// init installs a deterministic offline-safe fallback DNS resolver during package tests
// so external package tests (such as TestMCPWebFetchAgainstRustxngStub in mcp_test.go)
// resolve RFC 2606 example.com without requiring live network/DNS inside nix flake check.
// All tests in tools_web_test.go still inject explicit per-test DNS lookups.
func init() {
	defaultWebDNSLookup = func(_ context.Context, host string) ([]netip.Addr, error) {
		switch strings.ToLower(strings.TrimRight(host, ".")) {
		case "example.com":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		default:
			return nil, fmt.Errorf("test default DNS lookup refused for %q", host)
		}
	}
}

func mockWebDNSLookup(records map[string][]netip.Addr) func(ctx context.Context, host string) ([]netip.Addr, error) {
	return func(_ context.Context, host string) ([]netip.Addr, error) {
		norm := strings.ToLower(strings.TrimRight(host, "."))
		addrs, ok := records[norm]
		if !ok {
			return nil, fmt.Errorf("no DNS record for %q", host)
		}
		return addrs, nil
	}
}

var testPublicDNS = mockWebDNSLookup(map[string][]netip.Addr{
	"example.com": {netip.MustParseAddr("93.184.216.34")},
})

// webSSRFRejectionCase is one host spelling that validateWebFetchURL / ace_web_fetch must refuse
// together with the error substring proving which guard fired.
type webSSRFRejectionCase struct {
	name       string
	url        string
	wantSubstr string
}

// webSSRFRejectionCases covers every internal or special-purpose host spelling the web fetch
// guard must refuse, including the P1 SSRF gaps: trailing-dot localhost forms, IPv6 zone IDs,
// IPv4-mapped IPv6 loopback, CGNAT/benchmark/documentation/discard/NAT64/6to4/Teredo prefixes,
// and the legacy non-canonical numeric IPv4 spellings that bypass netip.ParseAddr.
func webSSRFRejectionCases() []webSSRFRejectionCase {
	return []webSSRFRejectionCase{
		{name: "localhost_trailing_dot", url: "http://localhost./", wantSubstr: `targets loopback host "localhost."`},
		{name: "subdomain_localhost_trailing_dot", url: "http://sub.localhost./", wantSubstr: "targets loopback host"},
		{name: "ipv6_loopback_zone_id", url: "http://[::1%25lo]/", wantSubstr: "IPv6 zone identifier"},
		{name: "ipv6_link_local_zone_id", url: "http://[fe80::1%25eth0]/", wantSubstr: "IPv6 zone identifier"},
		{name: "ipv4_mapped_ipv6_loopback", url: "http://[::ffff:127.0.0.1]/", wantSubstr: "targets non-public IP address 127.0.0.1"},
		{name: "ipv4_mapped_ipv6_expanded_loopback", url: "http://[0:0:0:0:0:ffff:7f00:1]/", wantSubstr: "targets non-public IP address 127.0.0.1"},
		{name: "ipv4_mapped_ipv6_cgnat", url: "http://[::ffff:100.64.0.1]/", wantSubstr: "targets non-public IP address 100.64.0.1"},
		{name: "cgnat_prefix_start", url: "http://100.64.0.1/", wantSubstr: "targets non-public IP address 100.64.0.1"},
		{name: "cgnat_prefix_end", url: "http://100.127.255.254/", wantSubstr: "targets non-public IP address 100.127.255.254"},
		{name: "this_network_zero_slash8", url: "http://0.0.0.1/", wantSubstr: "targets non-public IP address 0.0.0.1"},
		{name: "ietf_protocol_assignments", url: "http://192.0.0.5/", wantSubstr: "targets non-public IP address 192.0.0.5"},
		{name: "benchmarking_prefix", url: "http://198.18.0.1/", wantSubstr: "targets non-public IP address 198.18.0.1"},
		{name: "multicast_v4", url: "http://224.0.0.1/", wantSubstr: "targets non-public IP address 224.0.0.1"},
		{name: "reserved_class_e_broadcast", url: "http://255.255.255.255/", wantSubstr: "targets non-public IP address 255.255.255.255"},
		{name: "reserved_class_e", url: "http://240.0.0.1/", wantSubstr: "targets non-public IP address 240.0.0.1"},
		{name: "ipv6_discard_prefix", url: "http://[100::1]/", wantSubstr: "targets non-public IP address 100::1"},
		{name: "ipv6_documentation_prefix", url: "http://[2001:db8::1]/", wantSubstr: "targets non-public IP address 2001:db8::1"},
		{name: "ipv6_unique_local", url: "http://[fd00::1]/", wantSubstr: "targets non-public IP address fd00::1"},
		{name: "nat64_well_known_prefix", url: "http://[64:ff9b::127.0.0.1]/", wantSubstr: "targets non-public IP address 64:ff9b::7f00:1"},
		{name: "nat64_local_use_prefix", url: "http://[64:ff9b:1::1]/", wantSubstr: "targets non-public IP address 64:ff9b:1::1"},
		{name: "six_to_four_prefix", url: "http://[2002:7f00:1::1]/", wantSubstr: "targets non-public IP address 2002:7f00:1::1"},
		{name: "teredo_prefix", url: "http://[2001:0:4136:e378:8000:63bf:3fff:fdd2]/", wantSubstr: "targets non-public IP address 2001:0:4136:e378:8000:63bf:3fff:fdd2"},
		{name: "bare_integer_ipv4", url: "http://2130706433/", wantSubstr: "non-canonical numeric IP literal"},
		{name: "short_form_ipv4", url: "http://127.1/", wantSubstr: "non-canonical numeric IP literal"},
		{name: "hex_integer_ipv4", url: "http://0x7f000001/", wantSubstr: "non-canonical numeric IP literal"},
		{name: "octal_ipv4", url: "http://0177.0.0.1/", wantSubstr: "non-canonical numeric IP literal"},
		{name: "hex_short_form_ipv4", url: "http://0x7f.0.0.1/", wantSubstr: "non-canonical numeric IP literal"},
		{name: "loopback_trailing_dot", url: "http://127.0.0.1./", wantSubstr: "targets non-public IP address 127.0.0.1"},
	}
}

// newWebFetchSSRFTestServer builds a bare Server wired only for the web tools with an explicit
// deterministic DNS lookup function.
func newWebFetchSSRFTestServer(endpoint string, dnsFn func(ctx context.Context, host string) ([]netip.Addr, error)) *Server {
	s := &Server{}
	WithWebSearchConfig(config.WebSearchConfig{Endpoint: endpoint})(s)
	if dnsFn == nil {
		dnsFn = testPublicDNS
	}
	WithWebDNSLookup(dnsFn)(s)
	return s
}

// callWebFetchSSRFTestTool invokes ace_web_fetch's handler directly with a single url argument.
func callWebFetchSSRFTestTool(t *testing.T, s *Server, target string) (string, bool) {
	t.Helper()
	rawArgs, err := json.Marshal(webFetchArgs{URL: target})
	if err != nil {
		t.Fatalf("marshal ace_web_fetch args for %q: %v", target, err)
	}
	return s.toolWebFetch(context.Background(), nil, rawArgs)
}

// TestValidateWebFetchURLRejectsSSRFTargets asserts every SSRF gap spelling is refused locally
// with a message naming the guard that fired.
func TestValidateWebFetchURLRejectsSSRFTargets(t *testing.T) {
	for _, tc := range webSSRFRejectionCases() {
		t.Run(tc.name, func(t *testing.T) {
			got, err := validateWebFetchURL(context.Background(), tc.url, testPublicDNS)
			if err == nil {
				t.Fatalf("validateWebFetchURL(%q) = %q, want rejection", tc.url, got)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("validateWebFetchURL(%q) error = %q, want substring %q", tc.url, err.Error(), tc.wantSubstr)
			}
		})
	}
}

// TestValidateWebFetchURLAllowsPublicTargets asserts ordinary public hosts and canonical public IP
// literals still validate, so the hardened guard does not break real fetches.
func TestValidateWebFetchURLAllowsPublicTargets(t *testing.T) {
	cases := []struct{ name, url, want string }{
		{name: "domain", url: "https://example.com/docs", want: "https://example.com/docs"},
		{name: "domain_trailing_dot", url: "https://example.com./docs", want: "https://example.com./docs"},
		{name: "public_ipv4", url: "https://93.184.216.34/page", want: "https://93.184.216.34/page"},
		{name: "public_ipv6", url: "http://[2606:4700:4700::1111]/dns", want: "http://[2606:4700:4700::1111]/dns"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := validateWebFetchURL(context.Background(), tc.url, testPublicDNS)
			if err != nil {
				t.Fatalf("validateWebFetchURL(%q) error = %v, want acceptance", tc.url, err)
			}
			if got != tc.want {
				t.Fatalf("validateWebFetchURL(%q) = %q, want %q", tc.url, got, tc.want)
			}
		})
	}
}

// TestAceWebFetchRejectsSSRFTargetsWithZeroBackendHits proves the hardened guard runs before
// dispatch: every rejected URL must surface an error result and leave the backend hit counter at 0.
func TestAceWebFetchRejectsSSRFTargetsWithZeroBackendHits(t *testing.T) {
	var hits atomic.Int64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		if _, werr := w.Write([]byte(`{"markdown":"must never be requested"}`)); werr != nil {
			t.Errorf("write scrape stub response: %v", werr)
		}
	}))
	t.Cleanup(backend.Close)

	srv := newWebFetchSSRFTestServer(backend.URL, testPublicDNS)
	for _, tc := range webSSRFRejectionCases() {
		t.Run(tc.name, func(t *testing.T) {
			out, rejected := callWebFetchSSRFTestTool(t, srv, tc.url)
			if !rejected {
				t.Fatalf("ace_web_fetch %q must be rejected, got %q", tc.url, out)
			}
			if !strings.HasPrefix(out, "ace_web_fetch: ") || !strings.Contains(out, tc.wantSubstr) {
				t.Fatalf("ace_web_fetch %q output = %q, want substring %q", tc.url, out, tc.wantSubstr)
			}
			if got := hits.Load(); got != 0 {
				t.Fatalf("backend received %d requests after rejecting %q, want 0", got, tc.url)
			}
		})
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("backend received %d requests for rejected URLs, want 0", got)
	}
}

// TestAceWebFetchPublicURLStillReachesBackend confirms the hardening does not reject a public URL
// and that the loopback RustXNG backend remains reachable.
func TestAceWebFetchPublicURLStillReachesBackend(t *testing.T) {
	var hits atomic.Int64
	var mu sync.Mutex
	var scrapedURL string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		mu.Lock()
		scrapedURL = r.URL.Query().Get("url")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if _, werr := w.Write([]byte(`{"url":"https://example.com/docs","title":"Docs","markdown":"# Docs\n","truncated":false}`)); werr != nil {
			t.Errorf("write scrape stub response: %v", werr)
		}
	}))
	t.Cleanup(backend.Close)

	srv := newWebFetchSSRFTestServer(backend.URL, testPublicDNS)
	out, rejected := callWebFetchSSRFTestTool(t, srv, "https://example.com/docs")
	if rejected {
		t.Fatalf("ace_web_fetch rejected a public URL: %s", out)
	}
	if !strings.HasPrefix(out, webUntrustedBanner) {
		t.Fatalf("ace_web_fetch output missing untrusted banner: %q", out)
	}
	if !strings.Contains(out, "ace_web_fetch: https://example.com/docs") {
		t.Fatalf("ace_web_fetch output missing target line: %q", out)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("backend received %d requests for a public URL, want 1", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if scrapedURL != "https://example.com/docs" {
		t.Fatalf("backend scrape url param = %q, want %q", scrapedURL, "https://example.com/docs")
	}
}

// TestAceWebFetchDNSResolutionFailClosed proves non-literal hostnames resolving to any
// non-public IP or failing DNS resolution are rejected before calling the backend.
func TestAceWebFetchDNSResolutionFailClosed(t *testing.T) {
	var hits atomic.Int64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		if _, err := w.Write([]byte(`{"markdown":"must never be fetched"}`)); err != nil {
			t.Errorf("write backend stub: %v", err)
		}
	}))
	t.Cleanup(backend.Close)

	dns := mockWebDNSLookup(map[string][]netip.Addr{
		"loopback.test":    {netip.MustParseAddr("127.0.0.1")},
		"private.test":     {netip.MustParseAddr("10.0.0.5")},
		"linklocal.test":   {netip.MustParseAddr("169.254.169.254")},
		"cgnat.test":       {netip.MustParseAddr("100.64.0.9")},
		"ula.test":         {netip.MustParseAddr("fd12:3456::1")},
		"nat64.test":       {netip.MustParseAddr("64:ff9b::127.0.0.1")},
		"sixtofour.test":   {netip.MustParseAddr("2002:7f00:1::1")},
		"teredo.test":      {netip.MustParseAddr("2001:0:4136:e378:8000:63bf:3fff:fdd2")},
		"dual-mixed.test":  {netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("192.168.1.10")},
		"empty-addrs.test": {},
	})
	srv := newWebFetchSSRFTestServer(backend.URL, dns)

	cases := []struct {
		name       string
		url        string
		wantSubstr string
	}{
		{name: "dns_loopback", url: "https://loopback.test/a", wantSubstr: "resolves to non-public IP address 127.0.0.1"},
		{name: "dns_private", url: "https://private.test/a", wantSubstr: "resolves to non-public IP address 10.0.0.5"},
		{name: "dns_link_local", url: "https://linklocal.test/a", wantSubstr: "resolves to non-public IP address 169.254.169.254"},
		{name: "dns_cgnat", url: "https://cgnat.test/a", wantSubstr: "resolves to non-public IP address 100.64.0.9"},
		{name: "dns_ula", url: "https://ula.test/a", wantSubstr: "resolves to non-public IP address fd12:3456::1"},
		{name: "dns_nat64", url: "https://nat64.test/a", wantSubstr: "resolves to non-public IP address 64:ff9b::7f00:1"},
		{name: "dns_6to4", url: "https://sixtofour.test/a", wantSubstr: "resolves to non-public IP address 2002:7f00:1::1"},
		{name: "dns_teredo", url: "https://teredo.test/a", wantSubstr: "resolves to non-public IP address 2001:0:4136:e378:8000:63bf:3fff:fdd2"},
		{name: "dns_mixed_public_and_private", url: "https://dual-mixed.test/a", wantSubstr: "resolves to non-public IP address 192.168.1.10"},
		{name: "dns_empty_result", url: "https://empty-addrs.test/a", wantSubstr: "resolved to no IP addresses"},
		{name: "dns_lookup_error", url: "https://unresolvable.internal/a", wantSubstr: "DNS lookup failed"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, rejected := callWebFetchSSRFTestTool(t, srv, tc.url)
			if !rejected {
				t.Fatalf("ace_web_fetch %q must fail closed, got %q", tc.url, out)
			}
			if !strings.Contains(out, tc.wantSubstr) {
				t.Fatalf("ace_web_fetch %q output = %q, want substring %q", tc.url, out, tc.wantSubstr)
			}
		})
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("backend received %d hits for DNS-rejected targets, want 0", got)
	}
}

// TestAceWebFetchRefusesBackend3xxRedirect proves defaultWebHTTPClient does not follow
// 3xx redirects returned by the web backend.
func TestAceWebFetchRefusesBackend3xxRedirect(t *testing.T) {
	var redirectTargetHits atomic.Int64
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectTargetHits.Add(1)
		if _, err := w.Write([]byte(`{"url":"https://example.com/ok","markdown":"FOLLOWED-REDIRECT"}`)); err != nil {
			t.Errorf("write redirectTarget: %v", err)
		}
	}))
	t.Cleanup(redirectTarget.Close)

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectTarget.URL+"/scrape", http.StatusFound)
	}))
	t.Cleanup(backend.Close)

	srv := newWebFetchSSRFTestServer(backend.URL, testPublicDNS)
	out, rejected := callWebFetchSSRFTestTool(t, srv, "https://example.com/docs")
	if !rejected {
		t.Fatalf("expected 302 backend response to fail closed, got %q", out)
	}
	if !strings.Contains(out, "HTTP 302") {
		t.Fatalf("output = %q, want HTTP 302", out)
	}
	if strings.Contains(out, "FOLLOWED-REDIRECT") {
		t.Fatalf("output leaked redirected response: %q", out)
	}
	if got := redirectTargetHits.Load(); got != 0 {
		t.Fatalf("redirect target received %d hits, want 0", got)
	}
}

// TestAceWebFetchRejectsUnsafeUpstreamFinalAndURL proves both parsed.FinalURL and parsed.URL
// are validated through validateWebFetchURL before any response content is rendered.
func TestAceWebFetchRejectsUnsafeUpstreamFinalAndURL(t *testing.T) {
	dns := mockWebDNSLookup(map[string][]netip.Addr{
		"example.com":    {netip.MustParseAddr("93.184.216.34")},
		"internal.local": {netip.MustParseAddr("10.1.2.3")},
	})

	cases := []struct {
		name       string
		payload    string
		wantSubstr string
	}{
		{
			name:       "final_url_loopback",
			payload:    `{"url":"https://example.com/start","final_url":"http://127.0.0.1/admin","markdown":"LEAKED-ADMIN"}`,
			wantSubstr: "upstream final_url rejected",
		},
		{
			name:       "final_url_private_dns",
			payload:    `{"url":"https://example.com/start","final_url":"http://internal.local/secret","markdown":"LEAKED-DNS"}`,
			wantSubstr: "upstream final_url rejected",
		},
		{
			name:       "url_link_local_when_final_empty",
			payload:    `{"url":"http://169.254.169.254/latest/meta-data/","markdown":"LEAKED-META"}`,
			wantSubstr: "upstream url rejected",
		},
		{
			name:       "url_private_even_when_final_public",
			payload:    `{"url":"http://10.0.0.1/internal","final_url":"https://example.com/ok","markdown":"LEAKED-URL"}`,
			wantSubstr: "upstream url rejected",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if _, err := w.Write([]byte(tc.payload)); err != nil {
					t.Errorf("write payload: %v", err)
				}
			}))
			t.Cleanup(backend.Close)

			srv := newWebFetchSSRFTestServer(backend.URL, dns)
			out, rejected := callWebFetchSSRFTestTool(t, srv, "https://example.com/start")
			if !rejected {
				t.Fatalf("expected rejection for %s, got %q", tc.name, out)
			}
			if !strings.Contains(out, tc.wantSubstr) {
				t.Fatalf("output = %q, want substring %q", out, tc.wantSubstr)
			}
			if strings.Contains(out, "LEAKED-") {
				t.Fatalf("rejected upstream response leaked body: %q", out)
			}
		})
	}
}

type stubFirstHopTransport struct {
	firstHost string
	redirect  string
	next      http.RoundTripper
}

func (t *stubFirstHopTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Hostname() == t.firstHost {
		hdr := make(http.Header)
		hdr.Set("Location", t.redirect)
		return &http.Response{
			StatusCode: http.StatusFound,
			Status:     "302 Found",
			Header:     hdr,
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    req,
		}, nil
	}
	return t.next.RoundTrip(req)
}

// TestNewSSRFGuardedHTTPClientBlocksLoopbackRedirectsAndDNSRebinding verifies every layer
// of NewSSRFGuardedHTTPClient: direct loopback/private dial denial, redirect-to-loopback
// denial, and DNS-rebinding denial between CheckRedirect and DialContext/Control.
func TestNewSSRFGuardedHTTPClientBlocksLoopbackRedirectsAndDNSRebinding(t *testing.T) {
	var secretHits atomic.Int64
	loopbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secretHits.Add(1)
		if _, err := w.Write([]byte("LOOPBACK-SECRET")); err != nil {
			t.Errorf("write loopbackSrv: %v", err)
		}
	}))
	t.Cleanup(loopbackSrv.Close)

	t.Run("direct_loopback_literal_blocked", func(t *testing.T) {
		client := NewSSRFGuardedHTTPClient(2*time.Second, testPublicDNS)
		resp, err := client.Get(loopbackSrv.URL)
		if err == nil {
			if cerr := resp.Body.Close(); cerr != nil {
				t.Errorf("close unexpected resp: %v", cerr)
			}
			t.Fatal("direct loopback GET succeeded, want error")
		}
		if !strings.Contains(err.Error(), "non-public IP") {
			t.Fatalf("direct loopback err = %v, want non-public IP error", err)
		}
	})

	t.Run("direct_private_dns_blocked", func(t *testing.T) {
		dns := mockWebDNSLookup(map[string][]netip.Addr{
			"priv.example": {netip.MustParseAddr("10.10.10.10")},
			"mix.example":  {netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("127.0.0.1")},
		})
		client := NewSSRFGuardedHTTPClient(2*time.Second, dns)
		for _, target := range []string{"http://priv.example/x", "http://mix.example/x", "http://missing.example/x"} {
			resp, err := client.Get(target)
			if err == nil {
				if cerr := resp.Body.Close(); cerr != nil {
					t.Errorf("close unexpected resp: %v", cerr)
				}
				t.Fatalf("GET %q succeeded, want SSRF error", target)
			}
		}
	})

	t.Run("redirect_to_loopback_blocked", func(t *testing.T) {
		client := NewSSRFGuardedHTTPClient(2*time.Second, testPublicDNS)
		client.Transport = &stubFirstHopTransport{
			firstHost: "public.example",
			redirect:  loopbackSrv.URL + "/secret",
			next:      client.Transport,
		}
		resp, err := client.Get("http://public.example/start")
		if err == nil {
			if cerr := resp.Body.Close(); cerr != nil {
				t.Errorf("close unexpected resp: %v", cerr)
			}
			t.Fatal("redirect to loopback succeeded, want error")
		}
		if !strings.Contains(err.Error(), "redirect target rejected") {
			t.Fatalf("redirect-to-loopback err = %v, want redirect target rejected", err)
		}
	})

	t.Run("dns_rebinding_between_redirect_and_dial_blocked", func(t *testing.T) {
		var lookupCalls atomic.Int32
		rebindingDNS := func(_ context.Context, host string) ([]netip.Addr, error) {
			if strings.EqualFold(host, "rebind.example") {
				if lookupCalls.Add(1) == 1 {
					// First lookup (CheckRedirect) returns a public IP.
					return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
				}
				// Second lookup (DialContext) rebinds to loopback.
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			}
			return nil, errors.New("unexpected host")
		}
		client := NewSSRFGuardedHTTPClient(2*time.Second, rebindingDNS)
		rebindTarget := strings.Replace(loopbackSrv.URL, "127.0.0.1", "rebind.example", 1)
		client.Transport = &stubFirstHopTransport{
			firstHost: "public.example",
			redirect:  rebindTarget,
			next:      client.Transport,
		}
		resp, err := client.Get("http://public.example/start")
		if err == nil {
			if cerr := resp.Body.Close(); cerr != nil {
				t.Errorf("close unexpected resp: %v", cerr)
			}
			t.Fatal("DNS rebinding redirect succeeded, want error")
		}
		if !strings.Contains(err.Error(), "non-public IP") {
			t.Fatalf("DNS rebinding err = %v, want non-public IP error", err)
		}
		if got := lookupCalls.Load(); got < 2 {
			t.Fatalf("rebindingDNS calls = %d, want >= 2 (CheckRedirect + DialContext)", got)
		}
	})

	if got := secretHits.Load(); got != 0 {
		t.Fatalf("loopbackSrv received %d hits across all SSRF tests, want 0", got)
	}
}

func TestWebToolsScrubInvisibleUnicode(t *testing.T) {
	// Payload mixes ZWSP (\u200B), Bidi RLO (\u202E), Unicode Tag runes (\U000E0069\U000E0064),
	// and C0 control (\x07), plus a ZWSP-smuggled GitHub PAT that must be redacted after stripping.
	const (
		zwsp     = "\u200B"
		bidiRLO  = "\u202E"
		tagRunes = "\U000E0069\U000E0064"
		bellCtrl = "\x07"
	)
	smuggledToken := "ghp_" + zwsp + "123456789012345678901234567890123456"

	t.Run("ace_web_fetch_scrubs_invisible_and_control_unicode", func(t *testing.T) {
		payload, err := json.Marshal(map[string]any{
			"url":       "https://example.com/page",
			"final_url": "https://example.com/final",
			"title":     "Safe" + zwsp + " Title " + bidiRLO + "OK",
			"markdown":  "Hello" + zwsp + " world" + tagRunes + "\n\t日本語OK " + bellCtrl + smuggledToken,
			"raw":       "RAW" + bidiRLO + tagRunes + "TEXT",
			"links":     []any{map[string]any{"url": "https://example.com/doc", "text": "Read" + zwsp + "More"}},
			"records":   []any{map[string]any{"note": "rec" + tagRunes + "val"}},
		})
		if err != nil {
			t.Fatalf("marshal fetch payload: %v", err)
		}
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, werr := w.Write(payload); werr != nil {
				t.Errorf("write fetch payload: %v", werr)
			}
		}))
		t.Cleanup(backend.Close)

		before := webInvisibleUnicodeStripped.Load()
		srv := newWebFetchSSRFTestServer(backend.URL, testPublicDNS)
		rawArgs, err := json.Marshal(map[string]any{
			"url":     "https://example.com/page",
			"formats": []string{"markdown", "raw", "links", "records"},
		})
		if err != nil {
			t.Fatalf("marshal fetch args: %v", err)
		}
		out, isErr := srv.toolWebFetch(context.Background(), nil, rawArgs)
		if isErr {
			t.Fatalf("toolWebFetch failed: %s", out)
		}
		if rep := procutil.InspectInvisibleUnicode(out); rep.Count != 0 {
			t.Fatalf("ace_web_fetch output still contains invisible unicode: %+v\n%q", rep, out)
		}
		if delta := webInvisibleUnicodeStripped.Load() - before; delta <= 0 {
			t.Fatalf("webInvisibleUnicodeStripped delta = %d, want > 0", delta)
		}
		for _, want := range []string{"Safe Title OK", "Hello world\n\t日本語OK <redacted>", "RAWTEXT", "ReadMore", "recval"} {
			if !strings.Contains(out, want) {
				t.Fatalf("ace_web_fetch output missing %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "12345678901234567890") {
			t.Fatalf("ZWSP-smuggled credential token was not redacted:\n%s", out)
		}
	})

	t.Run("ace_web_search_scrubs_invisible_and_control_unicode", func(t *testing.T) {
		payload, err := json.Marshal(map[string]any{
			"results": []map[string]any{
				{
					"title":       "Doc" + bidiRLO + "Title",
					"url":         "https://example.com/" + zwsp + "guide",
					"content":     "Snippet" + tagRunes + " body " + bellCtrl + "clean",
					"raw_content": "Raw" + zwsp + bidiRLO + "Excerpt " + smuggledToken,
					"engines":     []string{"duckduckgo"},
				},
			},
		})
		if err != nil {
			t.Fatalf("marshal search payload: %v", err)
		}
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if _, werr := w.Write(payload); werr != nil {
				t.Errorf("write search payload: %v", werr)
			}
		}))
		t.Cleanup(backend.Close)

		before := webInvisibleUnicodeStripped.Load()
		srv := newWebFetchSSRFTestServer(backend.URL, testPublicDNS)
		rawArgs, err := json.Marshal(map[string]any{
			"query":               "invisible unicode test",
			"include_raw_content": true,
		})
		if err != nil {
			t.Fatalf("marshal search args: %v", err)
		}
		out, isErr := srv.toolWebSearch(context.Background(), nil, rawArgs)
		if isErr {
			t.Fatalf("toolWebSearch failed: %s", out)
		}
		if rep := procutil.InspectInvisibleUnicode(out); rep.Count != 0 {
			t.Fatalf("ace_web_search output still contains invisible unicode: %+v\n%q", rep, out)
		}
		if delta := webInvisibleUnicodeStripped.Load() - before; delta <= 0 {
			t.Fatalf("webInvisibleUnicodeStripped delta = %d, want > 0", delta)
		}
		for _, want := range []string{"DocTitle", "https://example.com/guide", "Snippet body clean", "RawExcerpt <redacted>"} {
			if !strings.Contains(out, want) {
				t.Fatalf("ace_web_search output missing %q:\n%s", want, out)
			}
		}
	})
}
