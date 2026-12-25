// Package glob provides a pure-Go, non-backtracking O(P*S) globstar matcher.
package glob

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// ErrInvalidGlob indicates a malformed glob pattern.
var ErrInvalidGlob = errors.New("invalid glob pattern")

type segTokenKind uint8

const (
	tokLiteral segTokenKind = iota
	tokAnyOne
	tokAnyStar
	tokClass
)

type runeRange struct {
	lo rune
	hi rune
}

type segToken struct {
	kind   segTokenKind
	r      rune
	negate bool
	ranges []runeRange
}

// ValidateGlob normalizes slashes and validates pattern syntax.
// It rejects empty patterns, NUL bytes, unclosed character classes, empty classes,
// reversed ranges, and trailing escape backslashes.
func ValidateGlob(pattern string) error {
	_, err := compilePattern(pattern)
	return err
}

// MatchGlobstar matches candidate against pattern using non-backtracking O(P*S) DP.
// A segment equal to "**" matches zero or more path segments.
// Within a segment, "*" matches zero or more non-'/' runes, "?" matches one non-'/' rune,
// and "[...]" matches rune classes (with leading '!' for negation and '\\' for escaping).
// Malformed patterns return (false, ErrInvalidGlob) without panicking.
func MatchGlobstar(pattern, candidate string) (bool, error) {
	compiled, err := compilePattern(pattern)
	if err != nil {
		return false, err
	}
	if strings.ContainsRune(candidate, 0) || !utf8.ValidString(candidate) {
		return false, nil
	}
	candSegs := splitNormalized(candidate)

	pLen := len(compiled)
	cLen := len(candSegs)
	if pLen == 0 {
		return cLen == 0, nil
	}

	prev := make([]bool, cLen+1)
	curr := make([]bool, cLen+1)
	prev[0] = true

	for _, ps := range compiled {
		clear(curr)
		if ps.globstar {
			// "**" matches zero segments (prev[j]) or consumes one more segment (curr[j-1]),
			// including a candidate's leading root marker.
			curr[0] = prev[0]
			for j := 1; j <= cLen; j++ {
				curr[j] = prev[j] || curr[j-1]
			}
		} else if ps.root {
			// Root marker matches ONLY a candidate's leading root marker.
			for j := 1; j <= cLen; j++ {
				if prev[j-1] && candSegs[j-1].root {
					curr[j] = true
				}
			}
		} else {
			// Ordinary segments NEVER match a candidate's leading root marker.
			for j := 1; j <= cLen; j++ {
				if prev[j-1] && !candSegs[j-1].root && matchSegment(ps.tokens, candSegs[j-1].text) {
					curr[j] = true
				}
			}
		}
		prev, curr = curr, prev
	}
	return prev[cLen], nil
}

type pathSegment struct {
	root bool
	text string
}

type compiledSegment struct {
	root     bool
	globstar bool
	tokens   []segToken
}

func compilePattern(pattern string) ([]compiledSegment, error) {
	if pattern == "" {
		return nil, fmt.Errorf("%w: empty pattern", ErrInvalidGlob)
	}
	if strings.ContainsRune(pattern, 0) {
		return nil, fmt.Errorf("%w: NUL byte in pattern", ErrInvalidGlob)
	}
	rawSegs := splitNormalized(pattern)
	out := make([]compiledSegment, 0, len(rawSegs))
	for _, seg := range rawSegs {
		if seg.root {
			out = append(out, compiledSegment{root: true})
			continue
		}
		if seg.text == "**" {
			// Collapse adjacent "**" segments; mathematically identical and faster.
			if len(out) > 0 && out[len(out)-1].globstar {
				continue
			}
			out = append(out, compiledSegment{globstar: true})
			continue
		}
		toks, err := compileSegment(seg.text)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidGlob, err)
		}
		out = append(out, compiledSegment{tokens: toks})
	}
	return out, nil
}

// splitNormalized converts OS path separators to '/', collapses duplicate '/',
// and strips a trailing '/'. A leading '/' is represented as a dedicated root marker
// (pathSegment{root: true}) so ordinary wildcards (*, ?, [...]) can never match it.
func splitNormalized(s string) []pathSegment {
	s = filepath.ToSlash(s)
	if s == "" {
		return nil
	}
	isAbs := strings.HasPrefix(s, "/")
	parts := strings.Split(s, "/")
	segs := make([]pathSegment, 0, len(parts))
	if isAbs {
		segs = append(segs, pathSegment{root: true})
	}
	for _, p := range parts {
		if p == "" {
			continue
		}
		segs = append(segs, pathSegment{text: p})
	}
	return segs
}

func compileSegment(seg string) ([]segToken, error) {
	var tokens []segToken
	i := 0
	for i < len(seg) {
		r, w := utf8.DecodeRuneInString(seg[i:])
		if r == utf8.RuneError && w == 1 {
			return nil, fmt.Errorf("invalid UTF-8 byte at offset %d", i)
		}
		i += w
		switch r {
		case '\\':
			if i >= len(seg) {
				return nil, errors.New("trailing escape backslash")
			}
			er, ew := utf8.DecodeRuneInString(seg[i:])
			if er == utf8.RuneError && ew == 1 {
				return nil, fmt.Errorf("invalid UTF-8 byte after escape at offset %d", i)
			}
			i += ew
			tokens = append(tokens, segToken{kind: tokLiteral, r: er})
		case '*':
			// Collapse consecutive '*'.
			if len(tokens) > 0 && tokens[len(tokens)-1].kind == tokAnyStar {
				continue
			}
			tokens = append(tokens, segToken{kind: tokAnyStar})
		case '?':
			tokens = append(tokens, segToken{kind: tokAnyOne})
		case '[':
			tok, nextIdx, err := parseClass(seg, i)
			if err != nil {
				return nil, err
			}
			i = nextIdx
			tokens = append(tokens, tok)
		default:
			tokens = append(tokens, segToken{kind: tokLiteral, r: r})
		}
	}
	return tokens, nil
}

func parseClass(seg string, i int) (segToken, int, error) {
	tok := segToken{kind: tokClass}
	if i >= len(seg) {
		return tok, i, errors.New("unclosed character class")
	}
	if seg[i] == '!' {
		tok.negate = true
		i++
	}
	if i >= len(seg) {
		return tok, i, errors.New("unclosed character class")
	}
	if seg[i] == ']' {
		return tok, i, errors.New("empty character class")
	}

	hasAny := false
	for i < len(seg) {
		if seg[i] == ']' {
			if !hasAny {
				return tok, i, errors.New("empty character class")
			}
			return tok, i + 1, nil
		}
		lo, next, err := readClassRune(seg, i)
		if err != nil {
			return tok, next, err
		}
		i = next
		hasAny = true

		// Range lo-hi if '-' is followed by a rune other than ']'.
		if i < len(seg) && seg[i] == '-' && i+1 < len(seg) && seg[i+1] != ']' {
			i++
			hi, nextHi, err := readClassRune(seg, i)
			if err != nil {
				return tok, nextHi, err
			}
			i = nextHi
			if hi < lo {
				return tok, i, fmt.Errorf("reversed character range %q-%q", lo, hi)
			}
			tok.ranges = append(tok.ranges, runeRange{lo: lo, hi: hi})
		} else {
			tok.ranges = append(tok.ranges, runeRange{lo: lo, hi: lo})
		}
	}
	return tok, i, errors.New("unclosed character class")
}

func readClassRune(seg string, i int) (rune, int, error) {
	if i >= len(seg) {
		return 0, i, errors.New("unclosed character class")
	}
	r, w := utf8.DecodeRuneInString(seg[i:])
	if r == utf8.RuneError && w == 1 {
		return 0, i, fmt.Errorf("invalid UTF-8 byte in character class at offset %d", i)
	}
	i += w
	if r == '\\' {
		if i >= len(seg) {
			return 0, i, errors.New("trailing escape backslash in character class")
		}
		er, ew := utf8.DecodeRuneInString(seg[i:])
		if er == utf8.RuneError && ew == 1 {
			return 0, i, fmt.Errorf("invalid UTF-8 byte after escape in character class at offset %d", i)
		}
		return er, i + ew, nil
	}
	return r, i, nil
}

func matchSegment(tokens []segToken, text string) bool {
	if !utf8.ValidString(text) {
		return false
	}
	runes := []rune(text)
	rLen := len(runes)
	prev := make([]bool, rLen+1)
	curr := make([]bool, rLen+1)
	prev[0] = true

	for _, tok := range tokens {
		clear(curr)
		if tok.kind == tokAnyStar {
			curr[0] = prev[0]
			for j := 1; j <= rLen; j++ {
				curr[j] = prev[j] || curr[j-1]
			}
		} else {
			for j := 1; j <= rLen; j++ {
				if prev[j-1] && tokenMatchesRune(tok, runes[j-1]) {
					curr[j] = true
				}
			}
		}
		prev, curr = curr, prev
	}
	return prev[rLen]
}

func tokenMatchesRune(tok segToken, r rune) bool {
	switch tok.kind {
	case tokLiteral:
		return tok.r == r
	case tokAnyOne:
		return true
	case tokClass:
		matched := false
		for _, rr := range tok.ranges {
			if r >= rr.lo && r <= rr.hi {
				matched = true
				break
			}
		}
		if tok.negate {
			return !matched
		}
		return matched
	default:
		return false
	}
}
