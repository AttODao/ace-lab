package procutil

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

const outputTruncationMarker = "\n… [truncated] …\n"

var (
	// urlCredsPattern scrubs user:pass@ credentials embedded in URL authorities without crossing slashes or whitespace.
	urlCredsPattern = regexp.MustCompile(`://[^\s/:@"'` + "`" + `<>]*:[^\s/@"'` + "`" + `<>]+@`)
	// cliFlagEqPattern scrubs --flag=value CLI secrets (quoted or unquoted).
	cliFlagEqPattern = regexp.MustCompile(`(?i)(^|[^\w-])(--(?:token|password|api-key|secret))=(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s"'` + "`" + `]+)`)
	// cliFlagSpacePattern scrubs --flag value CLI secrets (horizontal whitespace only).
	cliFlagSpacePattern = regexp.MustCompile(`(?i)(^|[^\w-])(--(?:token|password|api-key|secret))[ \t]+(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s"'` + "`" + `]+)`)
	// bearerTokenPattern scrubs Bearer <token> authorization headers/snippets.
	bearerTokenPattern = regexp.MustCompile(`(?i)\bBearer[ \t]+[^\s"'` + "`" + `,;<>()\[\]{}]+`)
	// providerTokenPattern scrubs common API keys and personal access tokens.
	providerTokenPattern = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{12,}|ghp_[A-Za-z0-9]{20,}|gho_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|xox[baprs]-[A-Za-z0-9-]{10,})`)
	// ansiEscapePattern strips ANSI CSI and OSC terminal escape sequences.
	ansiEscapePattern = regexp.MustCompile("\x1b\\[[0-9:;<=>?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)")
)

// ScrubSecrets redacts common credential patterns (Bearer tokens, provider keys,
// URL credentials, and sensitive CLI flags) without corrupting valid UTF-8.
func ScrubSecrets(s string) string {
	if s == "" {
		return ""
	}
	out := urlCredsPattern.ReplaceAllString(s, "://[REDACTED]@")
	out = cliFlagEqPattern.ReplaceAllString(out, "${1}${2}=[REDACTED]")
	out = cliFlagSpacePattern.ReplaceAllString(out, "${1}${2} [REDACTED]")
	out = bearerTokenPattern.ReplaceAllString(out, "Bearer [REDACTED]")
	out = providerTokenPattern.ReplaceAllString(out, "[REDACTED]")
	return out
}

// FormatOutputExcerpt strips ANSI CSI/OSC escape sequences and, when the cleaned
// UTF-8 output exceeds maxBytes, performs rune-safe head (~25%) + tail truncation
// separated by "\n… [truncated] …\n" while guaranteeing valid UTF-8 and len <= maxBytes.
func FormatOutputExcerpt(raw string, maxBytes int) string {
	if maxBytes <= 0 || raw == "" {
		return ""
	}
	clean := ansiEscapePattern.ReplaceAllString(raw, "")
	if !utf8.ValidString(clean) {
		clean = strings.ToValidUTF8(clean, "\uFFFD")
	}
	if len(clean) <= maxBytes {
		return clean
	}
	if maxBytes <= len(outputTruncationMarker) {
		return TruncateUTF8Bytes(clean, maxBytes)
	}
	avail := maxBytes - len(outputTruncationMarker)
	headBytes := maxBytes / 4
	if headBytes > avail {
		headBytes = avail
	}
	head := TruncateUTF8Bytes(clean, headBytes)
	tailBytes := maxBytes - len(head) - len(outputTruncationMarker)
	tail := SuffixUTF8Bytes(clean[len(head):], tailBytes)
	return head + outputTruncationMarker + tail
}

// TruncateUTF8Bytes truncates s to at most maxBytes bytes without splitting a
// multi-byte UTF-8 rune.
func TruncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// SuffixUTF8Bytes returns the trailing suffix of s of at most maxBytes bytes
// without splitting a multi-byte UTF-8 rune.
func SuffixUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// TruncateUTF8Preview truncates s to at most maxBytes bytes on a UTF-8 rune
// boundary and appends "..." if truncation occurred.
func TruncateUTF8Preview(s string, maxBytes int) string {
	if maxBytes < 0 {
		maxBytes = 0
	}
	if len(s) <= maxBytes {
		return s
	}
	return TruncateUTF8Bytes(s, maxBytes) + "..."
}

// TruncateRunes truncates s to at most maxRunes Unicode runes.
func TruncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}
