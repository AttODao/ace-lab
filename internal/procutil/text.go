package procutil

import "unicode/utf8"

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
