package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/AttODao/ace-lab/internal/config"
)

// webSSRFRejectionCase is one host spelling that validateWebFetchURL / ace_web_fetch must refuse
// together with the error substring proving which guard fired.
type webSSRFRejectionCase struct {
	name       string
	url        string
	wantSubstr string
}

// webSSRFRejectionCases covers every internal or special-purpose host spelling the web fetch
// guard must refuse, including the P1 SSRF gaps: trailing-dot localhost forms, IPv6 zone IDs,
// IPv4-mapped IPv6 loopback, CGNAT/benchmark/documentation/discard prefixes, and the legacy
// non-canonical numeric IPv4 spellings that bypass netip.ParseAddr.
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
		{name: "bare_integer_ipv4", url: "http://2130706433/", wantSubstr: "non-canonical numeric IP literal"},
		{name: "short_form_ipv4", url: "http://127.1/", wantSubstr: "non-canonical numeric IP literal"},
		{name: "hex_integer_ipv4", url: "http://0x7f000001/", wantSubstr: "non-canonical numeric IP literal"},
		{name: "octal_ipv4", url: "http://0177.0.0.1/", wantSubstr: "non-canonical numeric IP literal"},
		{name: "hex_short_form_ipv4", url: "http://0x7f.0.0.1/", wantSubstr: "non-canonical numeric IP literal"},
		{name: "loopback_trailing_dot", url: "http://127.0.0.1./", wantSubstr: "targets non-public IP address 127.0.0.1"},
	}
}

// newWebFetchSSRFTestServer builds a bare Server wired only for the web tools. validateWebFetchURL
// and toolWebFetch touch nothing else, so SSRF tests need no DB, blob store, or policy broker.
func newWebFetchSSRFTestServer(endpoint string) *Server {
	s := &Server{}
	WithWebSearchConfig(config.WebSearchConfig{Endpoint: endpoint})(s)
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

// TestValidateWebFetchURLRejectsSSRFTargets asserts every P1 gap spelling is refused locally with
// a message naming the guard that fired.
func TestValidateWebFetchURLRejectsSSRFTargets(t *testing.T) {
	for _, tc := range webSSRFRejectionCases() {
		t.Run(tc.name, func(t *testing.T) {
			got, err := validateWebFetchURL(tc.url)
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
			got, err := validateWebFetchURL(tc.url)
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

	srv := newWebFetchSSRFTestServer(backend.URL)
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
// and that the validated target is forwarded to the backend /scrape endpoint.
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

	srv := newWebFetchSSRFTestServer(backend.URL)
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
