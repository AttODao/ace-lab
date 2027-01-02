package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"weak"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/procutil"
)

const (
	// webMaxResponseBytes caps how many response bytes ace_web_search and ace_web_fetch read from
	// the configured backend, so a hostile or broken upstream cannot exhaust daemon memory.
	webMaxResponseBytes = 4 << 20
	// webUntrustedBanner prefixes every web tool result so the model treats payloads as data.
	webUntrustedBanner = "[untrusted external web content]"
	// webDefaultTimeoutS is the per-request backend timeout used when web_search.timeout_s is unset.
	webDefaultTimeoutS = 20
	// webDefaultMaxResults and webMaxResultsCap are the fallback ace_web_search result bounds.
	webDefaultMaxResults = 5
	webMaxResultsCap     = 20
	// webDefaultFetchChars and webMaxFetchChars are the fallback ace_web_fetch character bounds.
	webDefaultFetchChars = 8000
	webMaxFetchChars     = 24000
	// webSnippetChars caps each rendered search snippet.
	webSnippetChars = 600
	// webRawExcerptChars caps the optional raw_content excerpt per search result.
	webRawExcerptChars = 1200
	// webErrorBodyChars caps an unparsed upstream error body surfaced to the model.
	webErrorBodyChars = 400
)

// defaultWebHTTPClient is used when no client is injected through WithWebHTTPClient. Every
// request is bounded by a per-call context deadline, so the shared client carries no timeout.
// It deliberately permits connecting to loopback/LAN RustXNG backends while refusing 3xx
// redirects from the backend so a misconfigured or compromised proxy cannot redirect calls.
var defaultWebHTTPClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

var (
	webDNSLookupMu      sync.RWMutex
	webDNSLookups       = map[weak.Pointer[Server]]func(ctx context.Context, host string) ([]netip.Addr, error){}
	defaultWebDNSLookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
		return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	}
)

// WithWebDNSLookup overrides the DNS lookup function used by ace_web_fetch URL validation.
// When unset or nil, validation falls back to net.DefaultResolver.LookupNetIP.
func WithWebDNSLookup(fn func(ctx context.Context, host string) ([]netip.Addr, error)) Option {
	return func(s *Server) {
		if s == nil {
			return
		}
		wp := weak.Make(s)
		webDNSLookupMu.Lock()
		if fn == nil {
			delete(webDNSLookups, wp)
		} else {
			webDNSLookups[wp] = fn
			runtime.AddCleanup(s, func(k weak.Pointer[Server]) {
				webDNSLookupMu.Lock()
				delete(webDNSLookups, k)
				webDNSLookupMu.Unlock()
			}, wp)
		}
		webDNSLookupMu.Unlock()
	}
}

func (s *Server) webDNSLookupOrDefault() func(ctx context.Context, host string) ([]netip.Addr, error) {
	if s != nil {
		wp := weak.Make(s)
		webDNSLookupMu.RLock()
		fn := webDNSLookups[wp]
		webDNSLookupMu.RUnlock()
		if fn != nil {
			return fn
		}
	}
	return defaultWebDNSLookup
}

var webInvisibleUnicodeStripped atomic.Int64

// scrubWebText strips ANSI escapes, invisible/bidi/tag/control Unicode, and credential-shaped
// tokens from untrusted web text.
func scrubWebText(s string) string {
	s = ansiEscapeRe.ReplaceAllString(s, "")
	cleaned, rep := procutil.StripInvisibleUnicode(s)
	if rep.Count > 0 {
		webInvisibleUnicodeStripped.Add(int64(rep.Count))
		log.Printf("mcp: stripped %d invisible/control unicode rune(s) from untrusted web output (categories=%s)", rep.Count, strings.Join(rep.Categories, ","))
	}
	s = cleaned
	s = bearerTokenRe.ReplaceAllString(s, "Bearer <redacted>")
	s = skTokenRe.ReplaceAllString(s, "<redacted>")
	s = ghpTokenRe.ReplaceAllString(s, "<redacted>")
	return s
}

// compactWebText collapses whitespace runs into single spaces and truncates to maxBytes.
func compactWebText(s string, maxBytes int) string {
	collapsed := strings.Join(strings.Fields(s), " ")
	if len(collapsed) <= maxBytes {
		return collapsed
	}
	return procutil.TruncateUTF8Bytes(collapsed, maxBytes) + " …[truncated]"
}

// firstNonEmpty returns the first value with non-whitespace content.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// readCappedBody reads at most maxBytes from r and reports whether the stream had more data.
func readCappedBody(r io.Reader, maxBytes int) (data []byte, truncated bool, err error) {
	data, err = io.ReadAll(io.LimitReader(r, int64(maxBytes)+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) > maxBytes {
		return data[:maxBytes], true, nil
	}
	return data, false, nil
}

// webRequestContext bounds a backend web call by web_search.timeout_s while honoring ctx.
func (s *Server) webRequestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	timeoutS := s.webSearchConfig().TimeoutS
	if timeoutS <= 0 {
		timeoutS = webDefaultTimeoutS
	}
	return context.WithTimeout(ctx, time.Duration(timeoutS)*time.Second)
}

type webSearchArgs struct {
	Query             string   `json:"query"`
	MaxResults        int      `json:"max_results"`
	Language          string   `json:"language"`
	TimeRange         string   `json:"time_range"`
	Categories        string   `json:"categories"`
	IncludeDomains    []string `json:"include_domains"`
	ExcludeDomains    []string `json:"exclude_domains"`
	IncludeRawContent bool     `json:"include_raw_content"`
}

// webSearchResult mirrors one search result row returned by the backend.
type webSearchResult struct {
	Title               string   `json:"title"`
	URL                 string   `json:"url"`
	Content             string   `json:"content"`
	Engines             []string `json:"engines"`
	Score               float64  `json:"score"`
	RawContent          string   `json:"raw_content"`
	RawContentTruncated bool     `json:"raw_content_truncated"`
}

// webSearchResponse mirrors the JSON payload of the backend /search?format=json endpoint.
type webSearchResponse struct {
	Results             []webSearchResult `json:"results"`
	UnresponsiveEngines []json.RawMessage `json:"unresponsive_engines"`
}

// resolveWebMaxResults applies the configured default and cap to a caller-supplied result count.
func resolveWebMaxResults(requested int, cfg config.WebSearchConfig) int {
	capResults := cfg.MaxResultsCap
	if capResults <= 0 {
		capResults = webMaxResultsCap
	}
	defResults := cfg.DefaultMaxResults
	if defResults <= 0 {
		defResults = webDefaultMaxResults
	}
	if defResults > capResults {
		defResults = capResults
	}
	if requested <= 0 {
		return defResults
	}
	if requested > capResults {
		return capResults
	}
	return requested
}

// joinWebDomainList trims, drops empties, and comma-joins a domain filter list.
func joinWebDomainList(in []string) string {
	out := make([]string, 0, len(in))
	for _, d := range in {
		if t := strings.TrimSpace(d); t != "" {
			out = append(out, t)
		}
	}
	return strings.Join(out, ",")
}

// formatUnresponsiveEngines renders the [[engine, error]] pairs reported by the backend.
func formatUnresponsiveEngines(raw []json.RawMessage) []string {
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		var parts []string
		if err := json.Unmarshal(item, &parts); err == nil && len(parts) > 0 {
			name := strings.TrimSpace(parts[0])
			if detail := strings.TrimSpace(strings.Join(parts[1:], ": ")); detail != "" {
				out = append(out, name+" ("+detail+")")
			} else {
				out = append(out, name)
			}
			continue
		}
		if compact := compactWebText(string(item), 120); compact != "" {
			out = append(out, compact)
		}
	}
	return out
}

// webBackendMessage extracts a human-readable message from a backend error payload, falling back
// to the compacted raw body when the payload carries no structured message.
func webBackendMessage(body []byte) string {
	var probe struct {
		Error   string `json:"error"`
		Message string `json:"message"`
		Detail  string `json:"detail"`
	}
	if err := json.Unmarshal(body, &probe); err == nil {
		if msg := firstNonEmpty(probe.Error, probe.Message, probe.Detail); msg != "" {
			return msg
		}
	}
	return compactWebText(string(body), webErrorBodyChars)
}

// toolWebSearch implements the read-only ace_web_search tool against the configured backend's
// /search?format=json endpoint. It caps the response read at 4 MiB, honors ctx and
// web_search.timeout_s, scrubs credential-shaped tokens, and banners the payload as untrusted.
func (s *Server) toolWebSearch(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	cfg := s.webSearchConfig()
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		return "ace_web_search: web search is not configured", true
	}
	var args webSearchArgs
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return err.Error(), true
	}
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return "ace_web_search: query is required", true
	}
	if args.MaxResults < 0 {
		return fmt.Sprintf("ace_web_search: max_results must not be negative (got %d)", args.MaxResults), true
	}
	timeRange := strings.ToLower(strings.TrimSpace(args.TimeRange))
	switch timeRange {
	case "", "day", "week", "month", "year":
	default:
		return fmt.Sprintf("ace_web_search: time_range must be one of day, week, month, year (got %q)", args.TimeRange), true
	}
	maxResults := resolveWebMaxResults(args.MaxResults, cfg)
	language := firstNonEmpty(args.Language, cfg.DefaultLanguage)

	q := url.Values{}
	q.Set("format", "json")
	q.Set("q", query)
	q.Set("max_results", strconv.Itoa(maxResults))
	if language != "" {
		q.Set("language", language)
	}
	if timeRange != "" {
		q.Set("time_range", timeRange)
	}
	if cats := strings.TrimSpace(args.Categories); cats != "" {
		q.Set("categories", cats)
	}
	if inc := joinWebDomainList(args.IncludeDomains); inc != "" {
		q.Set("include_domains", inc)
	}
	if exc := joinWebDomainList(args.ExcludeDomains); exc != "" {
		q.Set("exclude_domains", exc)
	}
	if args.IncludeRawContent {
		q.Set("include_raw_content", "1")
	}

	reqCtx, cancel := s.webRequestContext(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint+"/search?"+q.Encode(), nil)
	if err != nil {
		return fmt.Sprintf("ace_web_search: build request: %v", scrubWebText(err.Error())), true
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.webHTTPClientOrDefault().Do(req)
	if err != nil {
		return fmt.Sprintf("ace_web_search: request failed: %v", scrubWebText(err.Error())), true
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			log.Printf("mcp: close ace_web_search response body: %v", cerr)
		}
	}()
	body, bodyTruncated, rerr := readCappedBody(resp.Body, webMaxResponseBytes)
	if rerr != nil {
		return fmt.Sprintf("ace_web_search: read response: %v", scrubWebText(rerr.Error())), true
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Sprintf("ace_web_search: backend returned HTTP %d: %s", resp.StatusCode, compactWebText(scrubWebText(webBackendMessage(body)), webErrorBodyChars)), true
	}
	var parsed webSearchResponse
	if jerr := json.Unmarshal(body, &parsed); jerr != nil {
		return fmt.Sprintf("ace_web_search: backend returned invalid JSON (%v): %s", jerr, compactWebText(scrubWebText(string(body)), webErrorBodyChars)), true
	}
	unresponsive := formatUnresponsiveEngines(parsed.UnresponsiveEngines)

	var b strings.Builder
	b.WriteString(webUntrustedBanner)
	b.WriteByte('\n')
	fmt.Fprintf(&b, "ace_web_search: %q — %d result(s), max_results=%d, language=%s", query, len(parsed.Results), maxResults, firstNonEmpty(language, "(default)"))
	if timeRange != "" {
		fmt.Fprintf(&b, ", time_range=%s", timeRange)
	}
	if bodyTruncated {
		b.WriteString(", backend_response_truncated=true")
	}
	b.WriteByte('\n')
	if len(parsed.Results) == 0 {
		b.WriteString("No results were returned.")
		if len(unresponsive) > 0 {
			fmt.Fprintf(&b, " Unresponsive engines: %s", strings.Join(unresponsive, "; "))
		}
		b.WriteByte('\n')
		return b.String(), false
	}
	for i, res := range parsed.Results {
		title := compactWebText(scrubWebText(firstNonEmpty(res.Title, res.URL, "(untitled)")), 200)
		fmt.Fprintf(&b, "\n%d. %s\n", i+1, title)
		if link := strings.TrimSpace(scrubWebText(res.URL)); link != "" {
			fmt.Fprintf(&b, "   URL: %s\n", link)
		}
		if len(res.Engines) > 0 {
			fmt.Fprintf(&b, "   Engines: %s\n", strings.Join(res.Engines, ", "))
		}
		if snippet := compactWebText(scrubWebText(res.Content), webSnippetChars); snippet != "" {
			fmt.Fprintf(&b, "   %s\n", snippet)
		}
		if args.IncludeRawContent {
			raw := compactWebText(scrubWebText(res.RawContent), webRawExcerptChars)
			if raw == "" {
				raw = "(no extracted text)"
			}
			suffix := ""
			if res.RawContentTruncated {
				suffix = " [upstream raw_content_truncated=true]"
			}
			fmt.Fprintf(&b, "   Raw: %s%s\n", raw, suffix)
		}
	}
	if len(unresponsive) > 0 {
		fmt.Fprintf(&b, "\nUnresponsive engines: %s\n", strings.Join(unresponsive, "; "))
	}
	return b.String(), false
}

type webFetchArgs struct {
	URL            string   `json:"url"`
	Formats        []string `json:"formats"`
	MaxChars       int      `json:"max_chars"`
	AcceptLanguage string   `json:"accept_language"`
}

// webScrapeResponse mirrors the JSON payload of the backend /scrape endpoint.
type webScrapeResponse struct {
	URL       string            `json:"url"`
	FinalURL  string            `json:"final_url"`
	Title     string            `json:"title"`
	Markdown  string            `json:"markdown"`
	Raw       string            `json:"raw"`
	Links     []json.RawMessage `json:"links"`
	Records   []json.RawMessage `json:"records"`
	Truncated bool              `json:"truncated"`
	Error     string            `json:"error"`
	Message   string            `json:"message"`
}

// webBlockedAddrPrefixes lists special-purpose IPv4/IPv6 ranges that the netip predicate helpers
// do not already classify as loopback/private/link-local/multicast/unspecified but that must never
// be reachable through ace_web_fetch. Addresses are unmapped (::ffff:a.b.c.d -> a.b.c.d) first.
var webBlockedAddrPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),  // RFC 6598 carrier-grade NAT shared address space
	netip.MustParsePrefix("0.0.0.0/8"),      // RFC 1122 "this network"
	netip.MustParsePrefix("192.0.0.0/24"),   // RFC 6890 IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"),  // RFC 2544 benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),    // RFC 1112 reserved, includes 255.255.255.255/32
	netip.MustParsePrefix("100::/64"),       // RFC 6666 discard-only prefix
	netip.MustParsePrefix("2001:db8::/32"),  // RFC 3849 documentation prefix
	netip.MustParsePrefix("64:ff9b::/96"),   // RFC 6052 NAT64 well-known prefix
	netip.MustParsePrefix("64:ff9b:1::/48"), // RFC 8215 NAT64 local-use prefix
	netip.MustParsePrefix("2002::/16"),      // RFC 3056 6to4
	netip.MustParsePrefix("2001::/32"),      // RFC 4380 Teredo
}

// webAddrIsNonPublic reports whether addr is a loopback, private, link-local, multicast,
// unspecified, or otherwise special-purpose address that ace_web_fetch must never target.
// IPv4-mapped IPv6 addresses are unmapped so ::ffff:127.0.0.1 is treated as 127.0.0.1.
func webAddrIsNonPublic(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return true
	}
	for _, prefix := range webBlockedAddrPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// webHostIsNumericLiteral reports whether every dot-separated label of host is numeric in the
// legacy inet_aton sense (decimal, 0x-prefixed hex, or 0-prefixed octal). Hosts shaped like this
// that do not parse as canonical IP literals (127.1, 2130706433, 0x7f000001, 0177.0.0.1,
// 0x7f.0.0.1) are alternative IPv4 spellings some resolvers still accept, so they are rejected.
func webHostIsNumericLiteral(host string) bool {
	if host == "" {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !webLabelIsNumeric(label) {
			return false
		}
	}
	return true
}

// webLabelIsNumeric reports whether a single already-lowercased host label is decimal, 0x hex,
// or octal digits. label must be non-empty for the answer to be true.
func webLabelIsNumeric(label string) bool {
	if label == "" {
		return false
	}
	if strings.HasPrefix(label, "0x") {
		if len(label) == 2 {
			return false
		}
		for _, r := range label[2:] {
			if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
				return false
			}
		}
		return true
	}
	for _, r := range label {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// validateWebFetchURL rejects non-http(s) URLs, userinfo, IPv6 zone identifiers, trailing-dot
// loopback forms, non-canonical numeric IPv4 spellings, loopback/private/link-local/CGNAT/
// special-purpose literals, and hostnames whose DNS resolution fails or returns any non-public
// IP address before the request ever reaches the backend. This is defense in depth on top of
// the backend's own SSRF and redirect guards, not a replacement for them.
func validateWebFetchURL(ctx context.Context, raw string, dnsLookup func(ctx context.Context, host string) ([]netip.Addr, error)) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("url is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("url %q is not a valid URL: %v", trimmed, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return "", fmt.Errorf("url %q must use the http or https scheme", trimmed)
	}
	if u.User != nil {
		return "", fmt.Errorf("url %q must not contain userinfo", trimmed)
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return "", fmt.Errorf("url %q must include a host", trimmed)
	}
	if strings.Contains(host, "%") {
		return "", fmt.Errorf("url %q host %q carries an IPv6 zone identifier, which is not allowed", trimmed, host)
	}
	// Strip trailing dots so "localhost." and "example.com.." normalize like their dotless forms
	// and cannot dodge the loopback and numeric-literal checks below.
	norm := strings.TrimRight(host, ".")
	if norm == "" {
		return "", fmt.Errorf("url %q must include a host", trimmed)
	}
	if norm == "localhost" || strings.HasSuffix(norm, ".localhost") {
		return "", fmt.Errorf("url %q targets loopback host %q, which is not allowed", trimmed, host)
	}
	if addr, aerr := netip.ParseAddr(norm); aerr == nil {
		if webAddrIsNonPublic(addr) {
			return "", fmt.Errorf("url %q targets non-public IP address %s", trimmed, addr.Unmap().String())
		}
		return u.String(), nil
	}
	if webHostIsNumericLiteral(norm) {
		return "", fmt.Errorf("url %q host %q is a non-canonical numeric IP literal, which is not allowed", trimmed, host)
	}
	lookup := dnsLookup
	if lookup == nil {
		lookup = defaultWebDNSLookup
	}
	if ctx == nil {
		ctx = context.Background()
	}
	addrs, derr := lookup(ctx, norm)
	if derr != nil {
		return "", fmt.Errorf("url %q host %q DNS lookup failed: %v", trimmed, host, derr)
	}
	if len(addrs) == 0 {
		return "", fmt.Errorf("url %q host %q resolved to no IP addresses", trimmed, host)
	}
	for _, addr := range addrs {
		if webAddrIsNonPublic(addr) {
			return "", fmt.Errorf("url %q host %q resolves to non-public IP address %s", trimmed, host, addr.Unmap().String())
		}
	}
	return u.String(), nil
}

// NewSSRFGuardedHTTPClient returns an HTTP client for direct outbound fetches that refuses
// connections to any non-public IP address at both DNS-resolution and socket-connect
// (net.Dialer.Control) layers, and validates every HTTP redirect hop against the same
// SSRF policy. Do NOT use this client to connect to a loopback/LAN RustXNG backend.
func NewSSRFGuardedHTTPClient(timeout time.Duration, dnsFn ...func(context.Context, string) ([]netip.Addr, error)) *http.Client {
	lookup := defaultWebDNSLookup
	if len(dnsFn) > 0 && dnsFn[0] != nil {
		lookup = dnsFn[0]
	}
	dialTimeout := timeout
	if dialTimeout <= 0 {
		dialTimeout = 30 * time.Second
	}
	dialer := &net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return fmt.Errorf("ssrf guard: invalid dial address %q: %w", address, err)
			}
			addr, err := netip.ParseAddr(host)
			if err != nil {
				return fmt.Errorf("ssrf guard: non-IP dial address %q: %w", address, err)
			}
			if webAddrIsNonPublic(addr) {
				return fmt.Errorf("ssrf guard: connection to non-public IP %s blocked", addr.Unmap().String())
			}
			return nil
		},
	}
	transport := &http.Transport{
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          10,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, fmt.Errorf("ssrf guard: invalid dial target %q: %w", address, err)
			}
			lower := strings.ToLower(strings.TrimSpace(host))
			if lower == "" || strings.Contains(lower, "%") {
				return nil, fmt.Errorf("ssrf guard: invalid host %q", host)
			}
			norm := strings.TrimRight(lower, ".")
			if norm == "" || norm == "localhost" || strings.HasSuffix(norm, ".localhost") {
				return nil, fmt.Errorf("ssrf guard: loopback host %q blocked", host)
			}
			if addr, aerr := netip.ParseAddr(norm); aerr == nil {
				if webAddrIsNonPublic(addr) {
					return nil, fmt.Errorf("ssrf guard: non-public IP %s blocked", addr.Unmap().String())
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(addr.Unmap().String(), port))
			}
			if webHostIsNumericLiteral(norm) {
				return nil, fmt.Errorf("ssrf guard: non-canonical numeric host %q blocked", host)
			}
			addrs, derr := lookup(ctx, norm)
			if derr != nil {
				return nil, fmt.Errorf("ssrf guard: DNS lookup for %q failed: %w", host, derr)
			}
			if len(addrs) == 0 {
				return nil, fmt.Errorf("ssrf guard: DNS lookup for %q returned no addresses", host)
			}
			for _, addr := range addrs {
				if webAddrIsNonPublic(addr) {
					return nil, fmt.Errorf("ssrf guard: host %q resolved to non-public IP %s", host, addr.Unmap().String())
				}
			}
			var lastErr error
			for _, addr := range addrs {
				conn, cerr := dialer.DialContext(ctx, network, net.JoinHostPort(addr.Unmap().String(), port))
				if cerr == nil {
					return conn, nil
				}
				lastErr = cerr
			}
			return nil, lastErr
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("ssrf guard: stopped after 10 redirects")
			}
			if req == nil || req.URL == nil {
				return errors.New("ssrf guard: redirect missing URL")
			}
			if _, err := validateWebFetchURL(req.Context(), req.URL.String(), lookup); err != nil {
				return fmt.Errorf("ssrf guard: redirect target rejected: %w", err)
			}
			return nil
		},
	}
}

// normalizeWebFetchFormats validates, deduplicates, and default-orders the requested formats.
func normalizeWebFetchFormats(in []string) ([]string, error) {
	if len(in) == 0 {
		return []string{"markdown"}, nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, f := range in {
		v := strings.ToLower(strings.TrimSpace(f))
		if v == "" {
			continue
		}
		switch v {
		case "markdown", "links", "records", "raw":
		default:
			return nil, fmt.Errorf("formats entry %q is invalid (want markdown, links, records, or raw)", f)
		}
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	if len(out) == 0 {
		return []string{"markdown"}, nil
	}
	return out, nil
}

// resolveWebMaxChars applies the configured default and cap to a caller-supplied character bound.
func resolveWebMaxChars(requested int, cfg config.WebSearchConfig) int {
	capChars := cfg.MaxFetchChars
	if capChars <= 0 {
		capChars = webMaxFetchChars
	}
	defChars := cfg.DefaultFetchChars
	if defChars <= 0 {
		defChars = webDefaultFetchChars
	}
	if defChars > capChars {
		defChars = capChars
	}
	if requested <= 0 {
		return defChars
	}
	if requested > capChars {
		return capChars
	}
	return requested
}

// webLinkLines renders backend link entries, accepting plain URL strings as well as objects
// carrying url/href and text/title fields.
func webLinkLines(items []json.RawMessage) []string {
	lines := make([]string, 0, len(items))
	for _, item := range items {
		var s string
		if err := json.Unmarshal(item, &s); err == nil {
			if t := strings.TrimSpace(scrubWebText(s)); t != "" {
				lines = append(lines, "- "+t)
			}
			continue
		}
		var obj struct {
			URL   string `json:"url"`
			Href  string `json:"href"`
			Text  string `json:"text"`
			Title string `json:"title"`
		}
		rendered := false
		if err := json.Unmarshal(item, &obj); err == nil {
			link := strings.TrimSpace(scrubWebText(firstNonEmpty(obj.URL, obj.Href)))
			label := compactWebText(scrubWebText(firstNonEmpty(obj.Text, obj.Title)), 120)
			switch {
			case link != "" && label != "":
				lines = append(lines, fmt.Sprintf("- %s <%s>", label, link))
				rendered = true
			case link != "":
				lines = append(lines, "- "+link)
				rendered = true
			case label != "":
				lines = append(lines, "- "+label)
				rendered = true
			}
		}
		if !rendered {
			if compact := compactWebText(scrubWebText(string(item)), 200); compact != "" {
				lines = append(lines, "- "+compact)
			}
		}
	}
	return lines
}

// webRecordLines renders structured backend records as compacted JSON lines.
func webRecordLines(items []json.RawMessage) []string {
	lines := make([]string, 0, len(items))
	for i, item := range items {
		var buf bytes.Buffer
		raw := string(item)
		if cerr := json.Compact(&buf, item); cerr == nil {
			raw = buf.String()
		}
		lines = append(lines, fmt.Sprintf("- record %d: %s", i+1, compactWebText(scrubWebText(raw), 400)))
	}
	return lines
}

// toolWebFetch implements the read-only ace_web_fetch tool against the configured backend's
// /scrape endpoint. The URL is validated locally before dispatch, the response read is capped at
// 4 MiB, non-2xx bodies surface the backend's error message, and the payload is banner-marked as
// untrusted external content.
func (s *Server) toolWebFetch(ctx context.Context, state *SessionState, rawArgs json.RawMessage) (string, bool) {
	cfg := s.webSearchConfig()
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		return "ace_web_fetch: web search is not configured", true
	}
	var args webFetchArgs
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return err.Error(), true
	}
	reqCtx, cancel := s.webRequestContext(ctx)
	defer cancel()
	dnsLookup := s.webDNSLookupOrDefault()
	target, verr := validateWebFetchURL(reqCtx, args.URL, dnsLookup)
	if verr != nil {
		return "ace_web_fetch: " + verr.Error(), true
	}
	if args.MaxChars < 0 {
		return fmt.Sprintf("ace_web_fetch: max_chars must not be negative (got %d)", args.MaxChars), true
	}
	formats, ferr := normalizeWebFetchFormats(args.Formats)
	if ferr != nil {
		return "ace_web_fetch: " + ferr.Error(), true
	}
	maxChars := resolveWebMaxChars(args.MaxChars, cfg)

	q := url.Values{}
	q.Set("url", target)
	q.Set("formats", strings.Join(formats, ","))
	q.Set("max_chars", strconv.Itoa(maxChars))
	if al := strings.TrimSpace(args.AcceptLanguage); al != "" {
		q.Set("accept_language", al)
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint+"/scrape?"+q.Encode(), nil)
	if err != nil {
		return fmt.Sprintf("ace_web_fetch: build request: %v", scrubWebText(err.Error())), true
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.webHTTPClientOrDefault().Do(req)
	if err != nil {
		return fmt.Sprintf("ace_web_fetch: request failed: %v", scrubWebText(err.Error())), true
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			log.Printf("mcp: close ace_web_fetch response body: %v", cerr)
		}
	}()
	body, bodyTruncated, rerr := readCappedBody(resp.Body, webMaxResponseBytes)
	if rerr != nil {
		return fmt.Sprintf("ace_web_fetch: read response: %v", scrubWebText(rerr.Error())), true
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Sprintf("ace_web_fetch: backend returned HTTP %d: %s", resp.StatusCode, compactWebText(scrubWebText(webBackendMessage(body)), webErrorBodyChars)), true
	}
	var parsed webScrapeResponse
	if jerr := json.Unmarshal(body, &parsed); jerr != nil {
		return fmt.Sprintf("ace_web_fetch: backend returned invalid JSON (%v): %s", jerr, compactWebText(scrubWebText(string(body)), webErrorBodyChars)), true
	}
	if msg := firstNonEmpty(parsed.Error, parsed.Message); msg != "" {
		return fmt.Sprintf("ace_web_fetch: backend reported an error: %s", compactWebText(scrubWebText(msg), webErrorBodyChars)), true
	}
	// Validate both upstream FinalURL and URL (matching firstNonEmpty(parsed.FinalURL, parsed.URL))
	// before rendering any response content so a redirect to an internal target fails closed.
	if rawFinal := strings.TrimSpace(parsed.FinalURL); rawFinal != "" {
		if _, ferr := validateWebFetchURL(reqCtx, rawFinal, dnsLookup); ferr != nil {
			return "ace_web_fetch: upstream final_url rejected: " + ferr.Error(), true
		}
	}
	if rawURL := strings.TrimSpace(parsed.URL); rawURL != "" {
		if _, uerr := validateWebFetchURL(reqCtx, rawURL, dnsLookup); uerr != nil {
			return "ace_web_fetch: upstream url rejected: " + uerr.Error(), true
		}
	}

	var b strings.Builder
	b.WriteString(webUntrustedBanner)
	b.WriteByte('\n')
	fmt.Fprintf(&b, "ace_web_fetch: %s\ntitle: %s\n", target, compactWebText(scrubWebText(firstNonEmpty(parsed.Title, "(no title)")), 300))
	finalURL := strings.TrimSpace(scrubWebText(firstNonEmpty(parsed.FinalURL, parsed.URL)))
	if finalURL != "" && finalURL != target {
		fmt.Fprintf(&b, "final_url: %s\n", finalURL)
	}
	fmt.Fprintf(&b, "formats: %s | max_chars: %d | truncated: %t", strings.Join(formats, ", "), maxChars, parsed.Truncated)
	if bodyTruncated {
		b.WriteString(" | backend_response_truncated=true")
	}
	b.WriteByte('\n')
	for _, f := range formats {
		fmt.Fprintf(&b, "\n--- %s ---\n", f)
		switch f {
		case "markdown", "raw":
			text := scrubWebText(parsed.Markdown)
			if f == "raw" {
				text = scrubWebText(parsed.Raw)
			}
			if strings.TrimSpace(text) == "" {
				b.WriteString("(empty)\n")
				continue
			}
			b.WriteString(text)
			if !strings.HasSuffix(text, "\n") {
				b.WriteByte('\n')
			}
		case "links":
			lines := webLinkLines(parsed.Links)
			if len(lines) == 0 {
				b.WriteString("(no links)\n")
				continue
			}
			b.WriteString(strings.Join(lines, "\n"))
			b.WriteByte('\n')
		case "records":
			lines := webRecordLines(parsed.Records)
			if len(lines) == 0 {
				b.WriteString("(no records)\n")
				continue
			}
			b.WriteString(strings.Join(lines, "\n"))
			b.WriteByte('\n')
		}
	}
	return b.String(), false
}
