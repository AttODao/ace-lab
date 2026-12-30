package acp

import (
	"encoding/json"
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
