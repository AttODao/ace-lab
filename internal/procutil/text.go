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
	bearerTokenPattern = regexp.MustCompile(`(?i)\bBearer[ \t]+([^\s"'` + "`" + `,;<>()\[\]{}]+)`)
	// urlCredsCapturePattern captures the password segment in URL authority credentials.
	urlCredsCapturePattern = regexp.MustCompile(`://[^\s/:@"'` + "`" + `<>]*:([^\s/@"'` + "`" + `<>]+)@`)
	// cliFlagEqCapturePattern captures the value in --flag=value CLI secrets.
	cliFlagEqCapturePattern = regexp.MustCompile(`(?i)(?:^|[^\w-])--(?:token|password|api-key|secret)=("[^"\r\n]*"|'[^'\r\n]*'|[^\s"'` + "`" + `]+)`)
	// cliFlagSpaceCapturePattern captures the value in --flag value CLI secrets.
	cliFlagSpaceCapturePattern = regexp.MustCompile(`(?i)(?:^|[^\w-])--(?:token|password|api-key|secret)[ \t]+("[^"\r\n]*"|'[^'\r\n]*'|[^\s"'` + "`" + `]+)`)
	// providerTokenPattern scrubs common API keys and personal access tokens.
	providerTokenPattern = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{12,}|ghp_[A-Za-z0-9]{20,}|gho_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|xox[baprs]-[A-Za-z0-9-]{10,})`)
	// ansiEscapePattern strips ANSI CSI and OSC terminal escape sequences.
	ansiEscapePattern = regexp.MustCompile("\x1b\\[[0-9:;<=>?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)")
	// envVarPlaceholderRE matches documented shell env-var placeholders ($TOKEN, ${API_KEY}, $token)
	// while rejecting real $-prefixed secrets like bcrypt hashes ($2b$12$...) or leetspeak ($uper_s3cr3t_99).
	envVarPlaceholderRE = regexp.MustCompile(`^\$(?:[A-Z_][A-Z0-9_]*|[a-z_][a-z_]*|\{(?:[A-Z_][A-Z0-9_]*|[a-z_][a-z_]*)\})$`)
)

var proseNonSecretWords = map[string]struct{}{
	"or": {}, "and": {}, "the": {}, "a": {}, "an": {}, "to": {}, "in": {}, "of": {}, "on": {},
	"for": {}, "via": {}, "with": {}, "from": {}, "is": {}, "are": {}, "was": {}, "be": {},
	"by": {}, "as": {}, "at": {}, "auth": {}, "authentication": {}, "authorization": {},
	"token": {}, "tokens": {}, "header": {}, "headers": {}, "scheme": {}, "mode": {},
	"format": {}, "cookie": {}, "based": {}, "only": {}, "prefix": {}, "value": {}, "values": {},
	"string": {}, "key": {}, "secret": {}, "credential": {}, "credentials": {},
	"pass": {}, "password": {}, "pat": {}, "placeholder": {}, "example": {}, "changeme": {},
	"redacted": {}, "[redacted]": {}, "file": {}, "path": {}, "flag": {}, "flags": {},
}

func cleanProseToken(raw string) (tok string, quoted bool) {
	tok = strings.TrimSpace(raw)
	if len(tok) >= 2 && ((tok[0] == '"' && tok[len(tok)-1] == '"') || (tok[0] == '\'' && tok[len(tok)-1] == '\'')) {
		quoted = true
		tok = strings.TrimSpace(tok[1 : len(tok)-1])
	}
	if !quoted {
		for len(tok) > 0 {
			last := tok[len(tok)-1]
			switch last {
			case '.', ',', ';', ':', '!', '?':
				tok = tok[:len(tok)-1]
			case ')':
				if strings.HasPrefix(tok, "(") {
					return tok, false
				}
				tok = tok[:len(tok)-1]
			case ']':
				if strings.HasPrefix(tok, "[") {
					return tok, false
				}
				tok = tok[:len(tok)-1]
			default:
				return tok, false
			}
		}
	}
	return tok, quoted
}

func isPlainLowerProseWord(tok string) bool {
	if len(tok) == 0 || len(tok) > 24 {
		return false
	}
	hasNonHex := false
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if c < 'a' || c > 'z' {
			return false
		}
		if c > 'f' {
			hasNonHex = true
		}
	}
	return hasNonHex
}

func isProsePlaceholderClean(tok string) bool {
	if tok == "" {
		return true
	}
	if envVarPlaceholderRE.MatchString(tok) {
		return true
	}
	if strings.HasPrefix(tok, "<") && strings.HasSuffix(tok, ">") {
		return true
	}
	lower := strings.ToLower(tok)
	if _, ok := proseNonSecretWords[lower]; ok {
		return true
	}
	// Pure masking/placeholder runs like "***", "xxxx", "...".
	allMask := true
	for _, r := range lower {
		if r != '*' && r != 'x' && r != '.' && r != '-' && r != '_' {
			allMask = false
			break
		}
	}
	return allMask
}

func looksLikeBearerSecretValue(raw string) bool {
	tok, _ := cleanProseToken(raw)
	if isProsePlaceholderClean(tok) {
		return false
	}
	if isPlainLowerProseWord(tok) {
		return false
	}
	if len(tok) >= 8 {
		return true
	}
	for _, r := range tok {
		if r >= utf8.RuneSelf || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' || r == '/' || r == '+' || r == '=' {
			return true
		}
	}
	return false
}

// ContainsProseSecret reports whether documentation or knowledge prose contains a likely
// credential while ignoring benign Markdown prose and placeholder examples (such as
// "Bearer or", "Bearer token", "Bearer $TOKEN", or "Bearer ***").
func ContainsProseSecret(s string) bool {
	if s == "" {
		return false
	}
	if providerTokenPattern.MatchString(s) {
		return true
	}
	for _, m := range urlCredsCapturePattern.FindAllStringSubmatch(s, -1) {
		if len(m) >= 2 && !isProsePlaceholderClean(strings.TrimSpace(m[1])) {
			return true
		}
	}
	for _, m := range cliFlagEqCapturePattern.FindAllStringSubmatch(s, -1) {
		if len(m) >= 2 {
			tok, _ := cleanProseToken(m[1])
			if !isProsePlaceholderClean(tok) {
				return true
			}
		}
	}
	for _, m := range cliFlagSpaceCapturePattern.FindAllStringSubmatch(s, -1) {
		if len(m) >= 2 {
			tok, quoted := cleanProseToken(m[1])
			if isProsePlaceholderClean(tok) {
				continue
			}
			if !quoted && len(tok) <= 16 && isPlainLowerProseWord(tok) {
				continue
			}
			return true
		}
	}
	for _, m := range bearerTokenPattern.FindAllStringSubmatch(s, -1) {
		if len(m) >= 2 && looksLikeBearerSecretValue(m[1]) {
			return true
		}
	}
	return false
}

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
