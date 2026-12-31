package acp

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/AttODao/ace-lab/internal/procutil"
)

// EngineFailureKind classifies why an engine turn did not produce a usable result.
type EngineFailureKind string

const (
	// EngineFailureNone means the turn completed with a usable result.
	EngineFailureNone EngineFailureKind = ""
	// EngineFailureTransport covers RPC/HTTP/EOF/connection-reset/subprocess-exit failures.
	EngineFailureTransport EngineFailureKind = "transport_error"
	// EngineFailureRateLimit covers HTTP 429, quota exhaustion, and RESOURCE_EXHAUSTED.
	EngineFailureRateLimit EngineFailureKind = "rate_limit"
	// EngineFailureProviderBanner covers fatal upstream error banners that are rendered as
	// assistant text instead of surfacing as a transport error.
	EngineFailureProviderBanner EngineFailureKind = "provider_banner"
	// EngineFailureEmptyCompletion covers turns that end with no assistant output, no
	// output tokens, and no posted findings.
	EngineFailureEmptyCompletion EngineFailureKind = "empty_completion"
	// EngineFailureContextOverflow covers turns rejected because the provider context
	// window was exceeded (`ErrContextLengthExceeded` or a provider overflow signature).
	EngineFailureContextOverflow EngineFailureKind = "context_overflow"
)

const (
	// maxInlineErrorBannerBytes bounds the whole banner candidate. Real provider banners are
	// short; anything longer is a technical report that merely mentions error wording.
	maxInlineErrorBannerBytes = 512
	// maxInlineErrorBannerLines bounds a multi-line banner candidate such as an HTTP status
	// block. Reports and prose analyses are longer than this.
	maxInlineErrorBannerLines = 6
	// maxInlineErrorBannerFirstLineBytes bounds the leading error line.
	maxInlineErrorBannerFirstLineBytes = 300
	// maxEngineFailureReasonBytes bounds the structured failure reason stored on run rows.
	maxEngineFailureReasonBytes = 512
)

// EngineFailureInput carries everything the turn produced so a single classifier can decide
// whether the turn actually succeeded. ToolCalls, token counts, and board posts are context
// only: a turn that executed tool calls and then lost its provider mid-flight is still a
// failure.
type EngineFailureInput struct {
	Err           error
	ResponseText  string
	ToolCalls     int
	InputTokens   int
	OutputTokens  int
	HasBoardPosts bool
}

// EngineTurnFailure is the structured verdict for one engine turn.
type EngineTurnFailure struct {
	Failed bool
	Kind   EngineFailureKind
	Reason string
}

// Summary renders the verdict as a compact "<kind>: <reason>" tag pair wrapped in brackets,
// suitable for member error summaries. It returns "" when the turn succeeded.
func (f EngineTurnFailure) Summary() string {
	if !f.Failed {
		return ""
	}
	kind := string(f.Kind)
	if kind == "" {
		kind = "unknown"
	}
	reason := strings.TrimSpace(f.Reason)
	if reason == "" {
		return "[" + kind + "] engine turn failed"
	}
	return "[" + kind + "] " + reason
}

// ClassifyEngineTurnFailure decides whether an engine turn failed and why. The order is
// significant: an explicit turn error wins even when the member executed tool calls before
// the error surfaced, then inline fatal provider banners, then empty completions.
func ClassifyEngineTurnFailure(in EngineFailureInput) EngineTurnFailure {
	if in.Err != nil {
		raw := strings.TrimSpace(in.Err.Error())
		kind := EngineFailureTransport
		if matchesRateLimitSignature(raw) || matchesRateLimitSignature(in.ResponseText) {
			kind = EngineFailureRateLimit
		}
		if errors.Is(in.Err, ErrContextLengthExceeded) || IsContextLengthExceededMessage(raw) {
			kind = EngineFailureContextOverflow
		}
		reason := scrubEngineFailureReason(raw)
		if reason == "" {
			reason = "engine turn failed without an error message"
		}
		return EngineTurnFailure{Failed: true, Kind: kind, Reason: reason}
	}
	if banner, ok := detectInlineFatalBanner(in); ok {
		return EngineTurnFailure{
			Failed: true,
			Kind:   EngineFailureProviderBanner,
			Reason: scrubEngineFailureReason(banner),
		}
	}
	if strings.TrimSpace(in.ResponseText) == "" && !in.HasBoardPosts && in.OutputTokens == 0 {
		reason := "engine turn produced no assistant output and no findings"
		if in.ToolCalls > 0 {
			reason = fmt.Sprintf(
				"engine turn produced no assistant output and no findings after %d tool call(s)", in.ToolCalls)
		}
		return EngineTurnFailure{Failed: true, Kind: EngineFailureEmptyCompletion, Reason: reason}
	}
	return EngineTurnFailure{}
}

// emojiBannerPrefixes are the inline warning markers emitted by upstream ACP engines. The
// U+26A0 U+FE0F variants must be tested before the bare U+26A0 form.
var emojiBannerPrefixes = []string{
	"\u26a0\ufe0f ",
	"\u26a0\ufe0f",
	"\u26a0 ",
	"\u26a0",
}

// trimEmojiBannerPrefix strips a leading inline warning marker and reports whether one was
// present.
func trimEmojiBannerPrefix(trimmed string) (string, bool) {
	for _, p := range emojiBannerPrefixes {
		if strings.HasPrefix(trimmed, p) {
			return strings.TrimSpace(trimmed[len(p):]), true
		}
	}
	return "", false
}

// engineRateLimitNeedles identify quota/rate-limit failures in error text or banners.
var engineRateLimitNeedles = []string{
	"429",
	"rate limit",
	"rate_limit",
	"ratelimit",
	"too many requests",
	"resource_exhausted",
	"quota exceeded",
	"quota_exhausted",
	"quota exhausted",
	"insufficient_quota",
}

func matchesRateLimitSignature(s string) bool {
	if s == "" {
		return false
	}
	low := strings.ToLower(s)
	for _, needle := range engineRateLimitNeedles {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

// engineContextOverflowNeedles are standard provider context-window overflow error
// signatures. They are multi-word or underscored so ordinary prose that merely mentions
// "context" or "token" never matches.
var engineContextOverflowNeedles = []string{
	"context_length_exceeded",
	"maximum context length",
	"context window exceeded",
	"prompt is too long",
	"input is too long",
	"exceeds the maximum number of tokens",
	"token limit exceeded",
	"too many tokens for model",
	"request exceeds the maximum size",
}

// IsContextLengthExceededMessage reports whether raw carries a standard provider
// context-overflow error signature.
func IsContextLengthExceededMessage(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return false
	}
	low := strings.ToLower(raw)
	for _, needle := range engineContextOverflowNeedles {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

// engineStatusCodes are canonical upstream status code words that appear at the very start
// of a provider error envelope (gRPC style, upper-case).
var engineStatusCodes = []string{
	"ABORTED",
	"ALREADY_EXISTS",
	"CANCELLED",
	"DATA_LOSS",
	"DEADLINE_EXCEEDED",
	"FAILED_PRECONDITION",
	"INTERNAL",
	"INVALID_ARGUMENT",
	"NOT_FOUND",
	"OUT_OF_RANGE",
	"PERMISSION_DENIED",
	"RESOURCE_EXHAUSTED",
	"UNAUTHENTICATED",
	"UNAVAILABLE",
	"UNIMPLEMENTED",
	"UNKNOWN",
	"API_ERROR",
	"AUTHENTICATION_ERROR",
	"INVALID_REQUEST_ERROR",
	"OVERLOADED_ERROR",
	"RATE_LIMIT_ERROR",
	"INTERNAL_SERVER_ERROR",
	"SERVICE_UNAVAILABLE",
	"SERVER_ERROR",
}

// engineHTTPEnvelopeRE matches numeric HTTP envelopes such as "error 503: ...",
// "HTTP 502 Bad Gateway", or "status: 429".
var engineHTTPEnvelopeRE = regexp.MustCompile(`^(?:error|err|http|status|code)\s*[:=]?\s*(?:4\d\d|5\d\d)\b`)

// engineStatusPhraseRE matches "<code> <reason phrase>" envelopes such as
// "503 service unavailable" without accepting arbitrary sentences that start with a number.
var engineStatusPhraseRE = regexp.MustCompile(
	`^(?:4\d\d|5\d\d)\s+(?:bad request|unauthorized|forbidden|not found|too many requests|` +
		`internal server error|bad gateway|service unavailable|gateway timeout|overloaded)\b`)

// engineErrorBannerPrefixes are leading error envelopes that upstream engines render as
// assistant text when a request dies mid-turn.
var engineErrorBannerPrefixes = []string{
	"error:",
	"failed:",
	"failure:",
	"api error",
	"api_error",
	"upstream api error",
	"provider error",
	"rpc error",
	"request failed",
	"stream disconnected",
	"stream closed",
	"stream error",
	"stream interrupted",
	"unexpected eof",
	"eof:",
	"connection reset",
	"connection refused",
	"connection closed",
	"connection aborted",
	"broken pipe",
	"transport error",
	"internal server error",
	"service unavailable",
	"bad gateway",
	"gateway timeout",
	"overloaded_error",
	"overloaded:",
	"rate limit",
	"rate_limit",
	"quota exceeded",
	"quota_exhausted",
	"quota exhausted",
	"invalid api key",
	"authentication failed",
	"unauthorized",
	"process exited",
	"subprocess exited",
	"worker crashed",
	"engine crashed",
	// agy-acp renders mid-turn executor failures as assistant text instead of surfacing
	// them as a transport error.
	"agent execution terminated due to error",
	"agent stopped with an error",
}

// detectInlineFatalBanner reports whether the assistant text is purely a fatal provider
// error banner. It never fires when the member already posted board findings, and it never
// fires on substantive multi-line analysis that merely quotes error wording.
func detectInlineFatalBanner(in EngineFailureInput) (string, bool) {
	trimmed := strings.TrimSpace(in.ResponseText)
	if trimmed == "" || in.HasBoardPosts {
		return "", false
	}
	if body, ok := trimEmojiBannerPrefix(trimmed); ok {
		if looksLikeEngineErrorBanner(body) {
			return trimmed, true
		}
		// Legacy compatibility: a bare emoji warning produced with zero tool calls and zero
		// token accounting is an engine banner even when its wording carries no known
		// provider signature. Nonzero activity must match a real signature instead.
		if in.ToolCalls == 0 && in.InputTokens == 0 && in.OutputTokens == 0 {
			return trimmed, true
		}
		return "", false
	}
	if !isTightErrorEnvelope(trimmed) {
		return "", false
	}
	if _, ok := DetectInlineAPIError(trimmed); ok {
		return trimmed, true
	}
	if looksLikeEngineErrorBanner(trimmed) {
		return trimmed, true
	}
	return "", false
}

// looksLikeEngineErrorBanner reports whether text begins with a fatal provider/transport
// error envelope. Matching is anchored on the first line so prose that mentions error
// strings later in the text is never classified as a banner.
func looksLikeEngineErrorBanner(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	if isJSONErrorEnvelope(trimmed) {
		return true
	}
	first := trimmed
	if idx := strings.IndexByte(trimmed, '\n'); idx >= 0 {
		first = trimmed[:idx]
	}
	first = strings.TrimSpace(first)
	if first == "" || len(first) > maxInlineErrorBannerFirstLineBytes {
		return false
	}
	if hasEngineStatusCodePrefix(strings.ToUpper(first)) {
		return true
	}
	lower := strings.ToLower(first)
	if engineHTTPEnvelopeRE.MatchString(lower) || engineStatusPhraseRE.MatchString(lower) {
		return true
	}
	for _, p := range engineErrorBannerPrefixes {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}
	return false
}

// hasEngineStatusCodePrefix reports whether an upper-cased first line starts with a
// canonical upstream status code word followed by an envelope delimiter.
func hasEngineStatusCodePrefix(firstUpper string) bool {
	for _, code := range engineStatusCodes {
		if !strings.HasPrefix(firstUpper, code) {
			continue
		}
		rest := strings.TrimSpace(firstUpper[len(code):])
		if rest == "" || strings.HasPrefix(rest, "(") || strings.HasPrefix(rest, ":") {
			return true
		}
	}
	return false
}

// recoverablePostToolErrorPrefixes are the provider/transport/executor prefixes that mark a
// standalone transient error banner emitted as assistant text after a tool loop. The
// generic "error:"/"failed:"/"failure:" wording is deliberately absent: a concise valid
// post-tool answer such as "Failed: 2 unit tests failed in package config." or
// "Error: port 8080 is already bound by nginx." must never be mistaken for a banner.
var recoverablePostToolErrorPrefixes = []string{
	"agent execution terminated due to error",
	"agent stopped with an error",
	"transport error",
	"api error",
	"api_error",
	"upstream api error",
	"provider error",
	"rpc error",
	"stream disconnected",
	"stream closed",
	"stream error",
	"stream interrupted",
	"unexpected eof",
	"eof:",
	"connection reset",
	"connection refused",
	"connection closed",
	"connection aborted",
	"broken pipe",
	"internal server error",
	"service unavailable",
	"bad gateway",
	"gateway timeout",
	"overloaded_error",
	"overloaded:",
	"process exited",
	"subprocess exited",
	"worker crashed",
	"engine crashed",
}

// postToolHTTPEnvelopeRE matches an HTTP status envelope on the first line, including
// versioned envelopes such as "HTTP/1.1 503 Service Unavailable" or "HTTP/2 502".
var postToolHTTPEnvelopeRE = regexp.MustCompile(
	`^(?:error|err|http(?:/\d+(?:\.\d+)?)?|status|code)\s*[:=]?\s*(?:4\d\d|5\d\d)\b`)

// looksLikeRecoverablePostToolErrorBanner reports whether text is a standalone transient
// provider/transport/executor error banner that an in-place post-tool continuation may
// recover from. Unlike looksLikeEngineErrorBanner it never accepts the generic
// "error:"/"failed:"/"failure:" prefixes directly; a leading "error:" is only honoured when
// the remainder is itself a strict banner, so "Error: transport error (NotFound, HTTP 404)"
// and "Error: HTTP/1.1 503 Service Unavailable" match while
// "Error: port 8080 is already bound by nginx." does not.
func looksLikeRecoverablePostToolErrorBanner(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	if isJSONErrorEnvelope(trimmed) {
		return true
	}
	first := trimmed
	if idx := strings.IndexByte(trimmed, '\n'); idx >= 0 {
		first = trimmed[:idx]
	}
	first = strings.TrimSpace(first)
	if first == "" || len(first) > maxInlineErrorBannerFirstLineBytes {
		return false
	}
	if hasEngineStatusCodePrefix(strings.ToUpper(first)) {
		return true
	}
	lower := strings.ToLower(first)
	if postToolHTTPEnvelopeRE.MatchString(lower) || engineStatusPhraseRE.MatchString(lower) {
		return true
	}
	for _, p := range recoverablePostToolErrorPrefixes {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}
	if strings.HasPrefix(lower, "error:") {
		rest := strings.TrimSpace(first[len("error:"):])
		if rest != "" && looksLikeRecoverablePostToolErrorBanner(rest) {
			return true
		}
	}
	return false
}

// isJSONErrorEnvelope reports whether trimmed is a JSON error envelope object.
func isJSONErrorEnvelope(trimmed string) bool {
	if !strings.HasPrefix(trimmed, "{") || !strings.HasSuffix(trimmed, "}") {
		return false
	}
	if !json.Valid([]byte(trimmed)) {
		return false
	}
	low := strings.ToLower(trimmed)
	if strings.Contains(low, `"error"`) || strings.Contains(low, `"api_error"`) {
		return true
	}
	_, ok := matchInlineAPIErrorToken(low)
	return ok
}

// isTightErrorEnvelope reports whether trimmed is a single contiguous, formatting-free block
// short enough to be an inline provider banner. Multi-paragraph reports, markdown structure,
// headings, and code fences are rejected.
func isTightErrorEnvelope(trimmed string) bool {
	if len(trimmed) > maxInlineErrorBannerBytes {
		return false
	}
	if strings.Contains(trimmed, "```") || strings.Contains(trimmed, "`") {
		return false
	}
	norm := strings.ReplaceAll(trimmed, "\r\n", "\n")
	rawLines := strings.Split(norm, "\n")
	nonEmpty := make([]string, 0, len(rawLines))
	for _, ln := range rawLines {
		t := strings.TrimSpace(ln)
		if t == "" {
			// A blank line means separate paragraphs, never a single inline banner.
			return false
		}
		if isMarkdownHeadingLine(t) {
			return false
		}
		nonEmpty = append(nonEmpty, t)
	}
	if len(nonEmpty) == 0 || len(nonEmpty) > maxInlineErrorBannerLines {
		return false
	}
	return !hasMarkdownFormatting(nonEmpty)
}

// scrubEngineFailureReason collapses whitespace, scrubs secrets, and bounds the length of a
// failure reason before it is stored or displayed.
func scrubEngineFailureReason(raw string) string {
	scrubbed := procutil.ScrubSecrets(strings.TrimSpace(raw))
	scrubbed = strings.Join(strings.Fields(scrubbed), " ")
	return procutil.TruncateUTF8Bytes(scrubbed, maxEngineFailureReasonBytes)
}

// engineNonRecoverableBannerNeedles identify permanent failure signatures (quota/credits,
// authentication, permission, client error) that must never be auto-continued. Transient
// mid-flight failures (HTTP 404/NOT_FOUND, UNAVAILABLE, INTERNAL, ABORTED, UNKNOWN,
// DEADLINE_EXCEEDED, DATA_LOSS, 5xx, transport errors, stream disconnects) are deliberately
// absent: those are the cases an in-place continuation is meant to recover from.
var engineNonRecoverableBannerNeedles = []string{
	"ai credits",
	"credits balance",
	"unauthenticated",
	"permission_denied",
	"permission denied",
	"invalid_argument",
	"authentication_error",
	"invalid_request_error",
	"invalid api key",
	"authentication failed",
	"unauthorized",
	"not logged in",
	"forbidden",
	"bad request",
	"failed_precondition",
	"unimplemented",
	"out_of_range",
	"already_exists",
}

// engineNonRecoverableRateNeedles identify explicit rate-limit/quota wording in an inline
// banner. A bare "429" substring is deliberately absent: it false-positives on trace ids
// ("0x4291abc") and durations ("4291ms").
var engineNonRecoverableRateNeedles = []string{
	"rate limit",
	"rate_limit",
	"ratelimit",
	"too many requests",
	"resource_exhausted",
	"quota exceeded",
	"quota_exhausted",
	"quota exhausted",
	"insufficient_quota",
}

// enginePermanentStatusCodeWords are the canonical gRPC/provider status code words that
// describe a permanent failure and must never be auto-continued.
var enginePermanentStatusCodeWords = []string{
	"CANCELLED",
	"CANCELED",
	"FAILED_PRECONDITION",
	"UNIMPLEMENTED",
	"OUT_OF_RANGE",
	"ALREADY_EXISTS",
	"INVALID_ARGUMENT",
	"PERMISSION_DENIED",
	"UNAUTHENTICATED",
	"RESOURCE_EXHAUSTED",
	"AUTHENTICATION_ERROR",
	"INVALID_REQUEST_ERROR",
	"RATE_LIMIT_ERROR",
}

// enginePermanentJSONStatusRE matches a JSON status field carrying a permanent status word,
// for example {"status": "PERMISSION_DENIED"}, {"status_code": "CANCELLED"}, or
// {"code": "INVALID_ARGUMENT"}.
var enginePermanentJSONStatusRE = regexp.MustCompile(
	`(?i)"(?:status|status_code|code|error_code|error_type|type)"\s*:\s*"(?:cancelled|canceled|` +
		`failed_precondition|unimplemented|out_of_range|already_exists|invalid_argument|` +
		`permission_denied|unauthenticated|resource_exhausted|authentication_error|` +
		`invalid_request_error|rate_limit_error)"`)

// engineNonRecoverableCodeRE matches a leading or inline HTTP/status envelope carrying a
// permanent client error code (400/401/403/429), including versioned envelopes
// ("HTTP/1.1 403 Forbidden") and JSON fields (`"code": 429`). 404 and 5xx codes are
// excluded on purpose, and a bare 429 inside a trace id or duration never matches because
// the code must be both keyword-prefixed and word-boundary terminated.
var engineNonRecoverableCodeRE = regexp.MustCompile(
	`(?i)(?:^|[\s({\["'_])(?:http(?:/\d+(?:\.\d+)?)?|error|err|status|code)"?\s*[:=]?\s*"?\s*(?:400|401|403|429)\b`)

// engineNonRecoverableParenCodeRE matches a parenthesised permanent client error code such
// as "(400)", "(401)", "error (403)", or "(429)".
var engineNonRecoverableParenCodeRE = regexp.MustCompile(
	`(?i)\(\s*(?:400|401|403|429)\s*\)`)

// engineNonRecoverablePhraseRE matches "<code> <reason phrase>" word-boundary phrases for
// the same permanent client error codes.
var engineNonRecoverablePhraseRE = regexp.MustCompile(
	`(?i)\b(?:400\s+bad\s+request|401\s+unauthorized|403\s+forbidden|429\s+too\s+many\s+requests)\b`)

// hasPermanentStatusCodePrefix reports whether an upper-cased first line starts with a
// permanent gRPC/provider status code word followed by an envelope delimiter.
func hasPermanentStatusCodePrefix(firstUpper string) bool {
	for _, code := range enginePermanentStatusCodeWords {
		if !strings.HasPrefix(firstUpper, code) {
			continue
		}
		rest := strings.TrimSpace(firstUpper[len(code):])
		if rest == "" || strings.HasPrefix(rest, "(") || strings.HasPrefix(rest, ":") {
			return true
		}
	}
	return false
}

// permanentStatusCodeWrapperPrefixes are the leading wrapper envelopes that may wrap a
// permanent status code word, for example "Error: CANCELLED: request canceled" or
// "API Error: FAILED_PRECONDITION: ...". They are stripped recursively before the
// permanent-status-code-prefix check so a wrapped permanent banner is still detected.
var permanentStatusCodeWrapperPrefixes = []string{
	"upstream api error:",
	"provider error:",
	"api error:",
	"rpc error:",
	"error:",
}

// stripPermanentStatusCodeWrappers recursively strips leading wrapper prefixes such as
// "error:" or "api error:" from an already lower-cased banner first line.
func stripPermanentStatusCodeWrappers(firstLower string) string {
	for {
		stripped := false
		for _, p := range permanentStatusCodeWrapperPrefixes {
			if strings.HasPrefix(firstLower, p) {
				firstLower = strings.TrimSpace(firstLower[len(p):])
				stripped = true
				break
			}
		}
		if !stripped {
			return firstLower
		}
	}
}

// isNonRecoverableInlineBanner reports whether an inline banner body describes a permanent
// failure (rate limit, quota/credits, authentication, permission, or a 400/401/403/429
// client error) that must never be auto-continued.
func isNonRecoverableInlineBanner(body string) bool {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return false
	}
	low := strings.ToLower(trimmed)
	for _, needle := range engineNonRecoverableRateNeedles {
		if strings.Contains(low, needle) {
			return true
		}
	}
	for _, needle := range engineNonRecoverableBannerNeedles {
		if strings.Contains(low, needle) {
			return true
		}
	}
	first := low
	if idx := strings.IndexByte(low, '\n'); idx >= 0 {
		first = strings.TrimSpace(low[:idx])
	}
	if hasPermanentStatusCodePrefix(strings.ToUpper(stripPermanentStatusCodeWrappers(first))) {
		return true
	}
	if enginePermanentJSONStatusRE.MatchString(low) {
		return true
	}
	if engineNonRecoverableCodeRE.MatchString(trimmed) {
		return true
	}
	if engineNonRecoverableParenCodeRE.MatchString(trimmed) {
		return true
	}
	return engineNonRecoverablePhraseRE.MatchString(low)
}

// isRecoverableInlinePostToolBanner reports whether text is a standalone transient inline
// engine/provider error banner emitted as assistant text (for example agy-acp rendering
// "⚠ NOT_FOUND (code 404): Requested entity was not found." or "Agent execution terminated
// due to error." after a tool loop) that an in-place continuation may recover from. It
// returns the scrubbed banner reason when it matches. Substantive prose, multi-paragraph
// reports, and permanent/quota/auth banners are always rejected.
func isRecoverableInlinePostToolBanner(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return "", false
	}
	body := trimmed
	if inner, ok := trimEmojiBannerPrefix(trimmed); ok {
		// An emoji warning marker is not enough on its own: the body must still be a tight
		// error envelope carrying a known transient engine/provider error signature, so prose
		// such as "⚠ Warning: confirmed token comparison defect" is never treated as a banner.
		if inner == "" || !isTightErrorEnvelope(inner) || !looksLikeRecoverablePostToolErrorBanner(inner) {
			return "", false
		}
		body = inner
	} else {
		if !isTightErrorEnvelope(trimmed) {
			return "", false
		}
		// The strict helper (never looksLikeEngineErrorBanner) keeps generic "error:"/"failed:"
		// prefixes out of the decision: a concise valid post-tool answer such as
		// "Failed: 2 unit tests failed in package config." is not a banner.
		if _, poison := DetectInlineAPIError(trimmed); !poison && !looksLikeRecoverablePostToolErrorBanner(trimmed) {
			return "", false
		}
	}
	if isNonRecoverableInlineBanner(body) {
		return "", false
	}
	return scrubEngineFailureReason(trimmed), true
}

// looksLikePermanentPostToolErrorBanner reports whether trimmed (or its emoji-stripped
// inner body) carries any recognized error banner signature: a transient post-tool banner, a
// generic engine error banner, or an inline API error token.
func looksLikePermanentPostToolErrorBanner(trimmed string) bool {
	if looksLikeRecoverablePostToolErrorBanner(trimmed) || looksLikeEngineErrorBanner(trimmed) {
		return true
	}
	_, poison := DetectInlineAPIError(trimmed)
	return poison
}

// isPermanentInlinePostToolBanner reports whether text is a standalone permanent inline
// error banner (quota/credits, authentication, permission, or a 400/401/403/429/CANCELLED/
// FAILED_PRECONDITION client error) rendered as assistant text. The tight-envelope and
// recognized-banner-signature gates mirror isRecoverableInlinePostToolBanner, so prose that
// merely mentions an error never matches, while the permanent verdict comes from
// isNonRecoverableInlineBanner. An explicit error stop reason must never auto-continue one
// of these banners.
func isPermanentInlinePostToolBanner(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	body := trimmed
	if inner, ok := trimEmojiBannerPrefix(trimmed); ok {
		if inner == "" || !isTightErrorEnvelope(inner) || !looksLikePermanentPostToolErrorBanner(inner) {
			return false
		}
		body = inner
	} else {
		if !isTightErrorEnvelope(trimmed) || !looksLikePermanentPostToolErrorBanner(trimmed) {
			return false
		}
	}
	return isNonRecoverableInlineBanner(body)
}
