package procutil

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	sentinelTokenPrefix  = "ace_sentinel_"
	sentinelRandomBytes  = 16 // 32 lowercase hex chars
	maxSentinelBodyBytes = 16 << 20
)

var blockedSentinelNonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // RFC 1122 "this network"
	netip.MustParsePrefix("100.64.0.0/10"),   // RFC 6598 CGNAT / Tailscale
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
	netip.MustParsePrefix("198.18.0.0/15"),   // Benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // Reserved / broadcast
	netip.MustParsePrefix("100::/64"),        // Discard-Only IPv6
	netip.MustParsePrefix("2001:db8::/32"),   // Documentation IPv6
	netip.MustParsePrefix("64:ff9b::/96"),    // NAT64 well-known prefix
	netip.MustParsePrefix("64:ff9b:1::/48"),  // NAT64 local-use prefix
}

// SentinelProxyOptions holds optional settings for SentinelProxy.
// Both escape flags are strictly for unit tests against local httptest servers; production callers
// must leave them false so HTTPS and public-IP-only SSRF guards remain enforced.
type SentinelProxyOptions struct {
	AllowLoopbackForTests      bool
	AllowPlaintextHTTPForTests bool
}

// CredentialMaskSpec pairs a child-visible environment variable with its allowed target hosts
// and the real daemon-side credential value.
type CredentialMaskSpec struct {
	EnvVar       string
	AllowedHosts []string
	RealValue    string
}

type allowedHostRule struct {
	host string // lowercased hostname or IP literal without brackets
	port string // empty => default port only (443 for https, 80 for http)
}

func (r allowedHostRule) matches(targetHost, targetPort, scheme string) bool {
	if r.host != targetHost {
		return false
	}
	if r.port != "" {
		return r.port == targetPort
	}
	switch scheme {
	case "https":
		return targetPort == "443"
	case "http":
		return targetPort == "80"
	default:
		return false
	}
}

type sentinelEntry struct {
	envVar       string
	sentinel     string
	realValue    string
	allowedRules []allowedHostRule
}

type sentinelScrubPair struct {
	realBytes     []byte
	sentinelBytes []byte
	realStr       string
	sentinelStr   string
}

// SentinelProxy runs an ephemeral HTTP proxy that exposes random sentinel tokens to sandboxed
// child processes and substitutes them with real credentials ONLY on outbound requests targeting
// strictly allowed hosts over HTTPS (and public IPs).
type SentinelProxy struct {
	listener   net.Listener
	server     *http.Server
	transport  *http.Transport
	baseCancel context.CancelFunc
	addr       string
	socketPath string
	opts       SentinelProxyOptions
	entries    []sentinelEntry
	allAllowed []allowedHostRule
	scrubPairs []sentinelScrubPair
	maxRealLen int
	serveWG    sync.WaitGroup
	closeOnce  sync.Once
	closed     atomic.Bool
}

func mergeSentinelProxyOptions(opts []SentinelProxyOptions) SentinelProxyOptions {
	var merged SentinelProxyOptions
	for _, o := range opts {
		if o.AllowLoopbackForTests {
			merged.AllowLoopbackForTests = true
		}
		if o.AllowPlaintextHTTPForTests {
			merged.AllowPlaintextHTTPForTests = true
		}
	}
	return merged
}

// StartSentinelProxy starts an ephemeral HTTP sentinel proxy bound to 127.0.0.1:0.
func StartSentinelProxy(specs []CredentialMaskSpec, opts ...SentinelProxyOptions) (*SentinelProxy, error) {
	entries, allAllowed, err := buildSentinelEntries(specs)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("procutil: listen sentinel proxy: %w", err)
	}
	return startSentinelServer(ln, "http://"+ln.Addr().String(), "", entries, allAllowed, mergeSentinelProxyOptions(opts)), nil
}

// StartSentinelUnixProxy starts a sentinel proxy listening on a Unix domain socket for
// network-isolated namespaces (for example bwrap --unshare-net with a bind-mounted socket).
func StartSentinelUnixProxy(socketPath string, specs []CredentialMaskSpec, opts ...SentinelProxyOptions) (*SentinelProxy, error) {
	trimmed := strings.TrimSpace(socketPath)
	if trimmed == "" || strings.ContainsAny(trimmed, "\x00\r\n") {
		return nil, errors.New("procutil: invalid sentinel unix socket path")
	}
	entries, allAllowed, err := buildSentinelEntries(specs)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("unix", trimmed)
	if err != nil {
		return nil, fmt.Errorf("procutil: listen sentinel unix proxy: %w", err)
	}
	if uln, ok := ln.(*net.UnixListener); ok {
		// Prevent UnixListener.Close from racing with os.Remove; Close() unlinks strictly after Serve exits.
		uln.SetUnlinkOnClose(false)
	}
	if err := os.Chmod(trimmed, 0o600); err != nil {
		cerr := ln.Close()
		rerr := os.Remove(trimmed)
		return nil, fmt.Errorf("procutil: chmod sentinel unix socket: %w", errors.Join(err, cerr, rerr))
	}
	return startSentinelServer(ln, "unix://"+trimmed, trimmed, entries, allAllowed, mergeSentinelProxyOptions(opts)), nil
}

func isBlockedSentinelIP(ip netip.Addr, allowLoopback bool) bool {
	if !ip.IsValid() {
		return true
	}
	ip = ip.Unmap()
	if ip.IsLoopback() {
		return !allowLoopback
	}
	if ip.IsUnspecified() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsInterfaceLocalMulticast() {
		return true
	}
	for _, pfx := range blockedSentinelNonPublicPrefixes {
		if pfx.Contains(ip) {
			return true
		}
	}
	return false
}

func startSentinelServer(
	ln net.Listener,
	proxyAddr, socketPath string,
	entries []sentinelEntry,
	allAllowed []allowedHostRule,
	opts SentinelProxyOptions,
) *SentinelProxy {
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return errors.New("procutil: sentinel proxy invalid dial address")
			}
			ip, err := netip.ParseAddr(host)
			if err != nil {
				return errors.New("procutil: sentinel proxy non-IP dial address")
			}
			if isBlockedSentinelIP(ip, opts.AllowLoopbackForTests) {
				return errors.New("procutil: sentinel proxy blocked non-public destination IP")
			}
			return nil
		},
	}
	transport := &http.Transport{
		Proxy:                 nil, // never recurse through env HTTP_PROXY
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          32,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
	}

	scrubPairs := make([]sentinelScrubPair, 0, len(entries))
	maxRealLen := 0
	for _, e := range entries {
		if len(e.realValue) > maxRealLen {
			maxRealLen = len(e.realValue)
		}
		scrubPairs = append(scrubPairs, sentinelScrubPair{
			realBytes:     []byte(e.realValue),
			sentinelBytes: []byte(e.sentinel),
			realStr:       e.realValue,
			sentinelStr:   e.sentinel,
		})
	}
	sort.Slice(scrubPairs, func(i, j int) bool {
		return len(scrubPairs[i].realStr) > len(scrubPairs[j].realStr)
	})

	baseCtx, baseCancel := context.WithCancel(context.Background())
	p := &SentinelProxy{
		listener:   ln,
		transport:  transport,
		baseCancel: baseCancel,
		addr:       proxyAddr,
		socketPath: socketPath,
		opts:       opts,
		entries:    entries,
		allAllowed: allAllowed,
		scrubPairs: scrubPairs,
		maxRealLen: maxRealLen,
	}
	p.server = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 15 * time.Second,
		BaseContext: func(net.Listener) context.Context {
			return baseCtx
		},
	}
	p.serveWG.Add(1)
	go func() {
		defer p.serveWG.Done()
		if err := p.server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return
		}
	}()
	return p
}

func buildSentinelEntries(specs []CredentialMaskSpec) ([]sentinelEntry, []allowedHostRule, error) {
	seenEnv := make(map[string]struct{}, len(specs))
	entries := make([]sentinelEntry, 0, len(specs))
	var allAllowed []allowedHostRule
	seenAll := make(map[allowedHostRule]struct{})

	for i, spec := range specs {
		envVar := strings.TrimSpace(spec.EnvVar)
		if envVar == "" || strings.ContainsAny(envVar, "=\x00\r\n") {
			return nil, nil, fmt.Errorf("procutil: credential mask[%d] has invalid env var", i)
		}
		if _, dup := seenEnv[envVar]; dup {
			return nil, nil, fmt.Errorf("procutil: duplicate credential mask env var %q", envVar)
		}
		seenEnv[envVar] = struct{}{}

		if spec.RealValue == "" {
			return nil, nil, fmt.Errorf("procutil: credential mask %q has empty real value", envVar)
		}
		if len(spec.AllowedHosts) == 0 {
			return nil, nil, fmt.Errorf("procutil: credential mask %q must specify at least one allowed host", envVar)
		}
		rules := make([]allowedHostRule, 0, len(spec.AllowedHosts))
		seenRule := make(map[allowedHostRule]struct{}, len(spec.AllowedHosts))
		for _, h := range spec.AllowedHosts {
			rule, err := parseAllowedHostRule(h)
			if err != nil {
				return nil, nil, fmt.Errorf("procutil: credential mask %q invalid allowed host %q: %w", envVar, h, err)
			}
			if _, ok := seenRule[rule]; !ok {
				seenRule[rule] = struct{}{}
				rules = append(rules, rule)
			}
			if _, ok := seenAll[rule]; !ok {
				seenAll[rule] = struct{}{}
				allAllowed = append(allAllowed, rule)
			}
		}

		token, err := generateSentinelToken()
		if err != nil {
			return nil, nil, err
		}
		entries = append(entries, sentinelEntry{
			envVar:       envVar,
			sentinel:     token,
			realValue:    spec.RealValue,
			allowedRules: rules,
		})
	}
	return entries, allAllowed, nil
}

func generateSentinelToken() (string, error) {
	var raw [sentinelRandomBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("procutil: generate sentinel token: %w", err)
	}
	return sentinelTokenPrefix + hex.EncodeToString(raw[:]), nil
}

func parseAllowedHostRule(raw string) (allowedHostRule, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n\x00/@?#\\") {
		return allowedHostRule{}, errors.New("empty or malformed host")
	}
	if host, port, err := net.SplitHostPort(trimmed); err == nil {
		h := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")))
		if h == "" {
			return allowedHostRule{}, errors.New("missing host")
		}
		portNum, perr := strconv.Atoi(port)
		if perr != nil || portNum < 1 || portNum > 65535 {
			return allowedHostRule{}, fmt.Errorf("invalid port %q", port)
		}
		return allowedHostRule{host: h, port: strconv.Itoa(portNum)}, nil
	}
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		inner := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
		ip, err := netip.ParseAddr(inner)
		if err != nil {
			return allowedHostRule{}, errors.New("invalid bracketed host")
		}
		return allowedHostRule{host: strings.ToLower(ip.String())}, nil
	}
	if strings.Contains(trimmed, ":") {
		if ip, err := netip.ParseAddr(trimmed); err == nil {
			return allowedHostRule{host: strings.ToLower(ip.String())}, nil
		}
		return allowedHostRule{}, errors.New("malformed host:port")
	}
	return allowedHostRule{host: strings.ToLower(trimmed)}, nil
}

func parseTargetHostPort(u *url.URL, scheme string) (string, string, error) {
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return "", "", errors.New("missing target host")
	}
	port := strings.TrimSpace(u.Port())
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		default:
			return "", "", fmt.Errorf("unsupported scheme %q", scheme)
		}
	} else {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", "", fmt.Errorf("invalid port %q", port)
		}
		port = strconv.Itoa(n)
	}
	return host, port, nil
}

func matchesAnyAllowedRule(rules []allowedHostRule, targetHost, targetPort, scheme string) bool {
	for _, r := range rules {
		if r.matches(targetHost, targetPort, scheme) {
			return true
		}
	}
	return false
}

// Addr returns the proxy URL (e.g. "http://127.0.0.1:<port>" or "unix://<socketPath>").
func (p *SentinelProxy) Addr() string {
	if p == nil {
		return ""
	}
	return p.addr
}

// ChildEnv returns environment variable assignments for sandboxed child processes:
// HTTP_PROXY, HTTPS_PROXY, http_proxy, https_proxy, and one EnvVar=sentinel per mask.
func (p *SentinelProxy) ChildEnv() []string {
	if p == nil {
		return nil
	}
	env := make([]string, 0, 4+len(p.entries))
	env = append(env,
		"HTTP_PROXY="+p.addr,
		"HTTPS_PROXY="+p.addr,
		"http_proxy="+p.addr,
		"https_proxy="+p.addr,
	)
	for _, e := range p.entries {
		env = append(env, e.envVar+"="+e.sentinel)
	}
	return env
}

// ChildEnvMap returns ChildEnv as a key-value map suitable for ExecRequest.Env.
func (p *SentinelProxy) ChildEnvMap() map[string]string {
	if p == nil {
		return nil
	}
	out := make(map[string]string, 4+len(p.entries))
	out["HTTP_PROXY"] = p.addr
	out["HTTPS_PROXY"] = p.addr
	out["http_proxy"] = p.addr
	out["https_proxy"] = p.addr
	for _, e := range p.entries {
		out[e.envVar] = e.sentinel
	}
	return out
}

// Close shuts down the proxy server, waits for the Serve goroutine to exit, closes idle upstream
// connections, and then removes any Unix socket path so listener close cannot race with unlink.
func (p *SentinelProxy) Close() error {
	if p == nil {
		return nil
	}
	var retErr error
	p.closeOnce.Do(func() {
		p.closed.Store(true)
		if p.baseCancel != nil {
			p.baseCancel()
		}
		if p.server != nil {
			if err := p.server.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				retErr = errors.Join(retErr, err)
			}
		}
		p.serveWG.Wait()
		if p.transport != nil {
			p.transport.CloseIdleConnections()
		}
		if p.socketPath != "" {
			if err := os.Remove(p.socketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				retErr = errors.Join(retErr, err)
			}
		}
	})
	return retErr
}

// ServeHTTP enforces a strict host/port allowlist and HTTPS scheme on ALL proxied requests
// (including requests without sentinels), substitutes sentinel tokens with real credentials
// strictly when the target matches that credential's AllowedHosts, and scrubs any echoed real
// credential values back to sentinels in upstream response headers and body.
func (p *SentinelProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		http.Error(w, "sentinel proxy: CONNECT tunneling not permitted", http.StatusMethodNotAllowed)
		return
	}

	targetURL, err := resolveProxyTargetURL(r)
	if err != nil {
		http.Error(w, "sentinel proxy: invalid target url", http.StatusBadRequest)
		return
	}
	scheme := strings.ToLower(strings.TrimSpace(targetURL.Scheme))
	switch scheme {
	case "https":
		// Permitted by default.
	case "http":
		if !p.opts.AllowPlaintextHTTPForTests {
			http.Error(w, "sentinel proxy: https scheme required", http.StatusForbidden)
			return
		}
	default:
		http.Error(w, "sentinel proxy: unsupported scheme", http.StatusForbidden)
		return
	}

	targetHost, targetPort, err := parseTargetHostPort(targetURL, scheme)
	if err != nil {
		http.Error(w, "sentinel proxy: missing or invalid target host", http.StatusBadRequest)
		return
	}

	// Enforce strict union allowlist on ALL requests (even those without any sentinel token)
	// so SentinelProxy can never act as an open SSRF tunnel from a network-isolated child.
	if !matchesAnyAllowedRule(p.allAllowed, targetHost, targetPort, scheme) {
		http.Error(w, "sentinel proxy: destination host not allowed", http.StatusForbidden)
		return
	}

	var bodyBytes []byte
	if r.Body != nil {
		limited := io.LimitReader(r.Body, maxSentinelBodyBytes+1)
		rawBody, rerr := io.ReadAll(limited)
		cerr := r.Body.Close()
		if rerr != nil || cerr != nil {
			http.Error(w, "sentinel proxy: failed to read request body", http.StatusBadRequest)
			return
		}
		if int64(len(rawBody)) > maxSentinelBodyBytes {
			http.Error(w, "sentinel proxy: request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		bodyBytes = rawBody
	}

	outHeaders := cloneNonHopHeaders(r.Header)
	// Strip client Accept-Encoding so http.Transport transparently decompresses upstream
	// responses and response body secret scrubbing always inspects plaintext bytes.
	outHeaders.Del("Accept-Encoding")
	outURL := *targetURL
	if targetURL.User != nil {
		u := *targetURL.User
		outURL.User = &u
	}

	for _, entry := range p.entries {
		present := requestContainsSentinel(outHeaders, &outURL, bodyBytes, entry.sentinel)
		if !present {
			continue
		}
		if !matchesAnyAllowedRule(entry.allowedRules, targetHost, targetPort, scheme) {
			http.Error(w, "sentinel proxy: credential not allowed for target host", http.StatusForbidden)
			return
		}
		substituteSentinelInHeaders(outHeaders, entry.sentinel, entry.realValue)
		substituteSentinelInURL(&outURL, entry.sentinel, entry.realValue)
		if len(bodyBytes) > 0 {
			bodyBytes = bytes.ReplaceAll(bodyBytes, []byte(entry.sentinel), []byte(entry.realValue))
		}
	}

	var bodyReader io.Reader
	if len(bodyBytes) > 0 {
		bodyReader = bytes.NewReader(bodyBytes)
	}
	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, outURL.String(), bodyReader)
	if err != nil {
		http.Error(w, "sentinel proxy: failed to construct upstream request", http.StatusBadGateway)
		return
	}
	outReq.Header = outHeaders
	outReq.Host = outURL.Host
	if len(bodyBytes) > 0 {
		outReq.ContentLength = int64(len(bodyBytes))
	} else {
		outReq.ContentLength = 0
	}

	resp, err := p.transport.RoundTrip(outReq)
	if err != nil {
		// Static message ensures neither RealValue nor sentinel can ever leak via url.Error.
		http.Error(w, "sentinel proxy: upstream request failed", http.StatusBadGateway)
		return
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			return
		}
	}()

	dstHeader := w.Header()
	for k, vals := range resp.Header {
		if isHopByHopHeader(k) || strings.EqualFold(k, "Content-Length") {
			continue
		}
		scrubbedKey := scrubSentinelString(k, p.scrubPairs)
		for _, v := range vals {
			dstHeader.Add(scrubbedKey, scrubSentinelString(v, p.scrubPairs))
		}
	}
	w.WriteHeader(resp.StatusCode)
	sw := &sentinelScrubWriter{
		dst:    w,
		pairs:  p.scrubPairs,
		maxLen: p.maxRealLen,
	}
	if _, err := io.Copy(sw, resp.Body); err != nil {
		return
	}
	if err := sw.Flush(); err != nil {
		return
	}
}

func scrubSentinelString(s string, pairs []sentinelScrubPair) string {
	for _, pair := range pairs {
		if strings.Contains(s, pair.realStr) {
			s = strings.ReplaceAll(s, pair.realStr, pair.sentinelStr)
		}
	}
	return s
}

func scrubSentinelBytes(b []byte, pairs []sentinelScrubPair) []byte {
	for _, pair := range pairs {
		if bytes.Contains(b, pair.realBytes) {
			b = bytes.ReplaceAll(b, pair.realBytes, pair.sentinelBytes)
		}
	}
	return b
}

type sentinelScrubWriter struct {
	dst    io.Writer
	pairs  []sentinelScrubPair
	maxLen int
	buf    []byte
}

func (sw *sentinelScrubWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(sw.pairs) == 0 {
		return sw.dst.Write(p)
	}
	sw.buf = append(sw.buf, p...)
	sw.buf = scrubSentinelBytes(sw.buf, sw.pairs)
	keep := sw.maxLen - 1
	if keep < 0 {
		keep = 0
	}
	if len(sw.buf) <= keep {
		return len(p), nil
	}
	flushN := len(sw.buf) - keep
	if _, err := sw.dst.Write(sw.buf[:flushN]); err != nil {
		return 0, err
	}
	sw.buf = append(sw.buf[:0], sw.buf[flushN:]...)
	return len(p), nil
}

func (sw *sentinelScrubWriter) Flush() error {
	if len(sw.buf) == 0 {
		return nil
	}
	sw.buf = scrubSentinelBytes(sw.buf, sw.pairs)
	if _, err := sw.dst.Write(sw.buf); err != nil {
		return err
	}
	sw.buf = sw.buf[:0]
	return nil
}

func resolveProxyTargetURL(r *http.Request) (*url.URL, error) {
	if r.URL != nil && r.URL.IsAbs() && r.URL.Host != "" {
		return r.URL, nil
	}
	if strings.TrimSpace(r.Host) == "" {
		return nil, errors.New("missing host")
	}
	raw := "http://" + r.Host
	if r.URL != nil {
		raw += r.URL.RequestURI()
	}
	return url.Parse(raw)
}

func requestContainsSentinel(headers http.Header, u *url.URL, body []byte, sentinel string) bool {
	for k, vals := range headers {
		if strings.Contains(k, sentinel) {
			return true
		}
		for _, v := range vals {
			if strings.Contains(v, sentinel) {
				return true
			}
		}
	}
	if strings.Contains(u.String(), sentinel) {
		return true
	}
	if len(body) > 0 && bytes.Contains(body, []byte(sentinel)) {
		return true
	}
	return false
}

func substituteSentinelInHeaders(headers http.Header, sentinel, realValue string) {
	for k, vals := range headers {
		for i, v := range vals {
			if strings.Contains(v, sentinel) {
				vals[i] = strings.ReplaceAll(v, sentinel, realValue)
			}
		}
		headers[k] = vals
	}
}

func substituteSentinelInURL(u *url.URL, sentinel, realValue string) {
	if strings.Contains(u.Path, sentinel) {
		u.Path = strings.ReplaceAll(u.Path, sentinel, realValue)
	}
	if strings.Contains(u.RawPath, sentinel) {
		u.RawPath = strings.ReplaceAll(u.RawPath, sentinel, realValue)
	}
	if strings.Contains(u.RawQuery, sentinel) {
		u.RawQuery = strings.ReplaceAll(u.RawQuery, sentinel, realValue)
	}
	if strings.Contains(u.Fragment, sentinel) {
		u.Fragment = strings.ReplaceAll(u.Fragment, sentinel, realValue)
	}
	if u.User != nil {
		user := u.User.Username()
		pass, hasPass := u.User.Password()
		changed := false
		if strings.Contains(user, sentinel) {
			user = strings.ReplaceAll(user, sentinel, realValue)
			changed = true
		}
		if hasPass && strings.Contains(pass, sentinel) {
			pass = strings.ReplaceAll(pass, sentinel, realValue)
			changed = true
		}
		if changed {
			if hasPass {
				u.User = url.UserPassword(user, pass)
			} else {
				u.User = url.User(user)
			}
		}
	}
}

func cloneNonHopHeaders(src http.Header) http.Header {
	dst := make(http.Header, len(src))
	for k, vals := range src {
		if isHopByHopHeader(k) {
			continue
		}
		cp := make([]string, len(vals))
		copy(cp, vals)
		dst[k] = cp
	}
	return dst
}

func isHopByHopHeader(name string) bool {
	switch strings.ToLower(name) {
	case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
		"proxy-connection", "te", "trailers", "transfer-encoding", "upgrade":
		return true
	default:
		return false
	}
}
