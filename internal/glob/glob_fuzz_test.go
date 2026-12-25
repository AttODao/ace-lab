package glob

import (
	"errors"
	"path"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// FuzzGlobstarMatch implements independent oracle F1 (test-plan.md §1.3).
// It never calls MatchGlobstar inside the reference matcher, verifies bounded runtime
// against pathological globstar repetition, checks exact boolean equivalence with an
// independent abs/rel-aware oracle, and cross-checks stdlib path.Match where semantics match.
func FuzzGlobstarMatch(f *testing.F) {
	seeds := []struct{ pat, cand string }{
		{"/home/u/.ssh/**", "/home/u/.ssh/keys/prod/id_rsa"},
		{"**/*.age", "secrets.age"},
		{"**/*.age", "a/b/c/secrets.age"},
		{"**/*.age", "/run/keys/master.age"},
		{"**/auth/**", "internal/auth/v2/jwt.go"},
		{"web/**", "web2/index.html"},
		{"[a-z]?[!0-9]*", "a充xfoo"},
		{`a\*b/\[c\]`, "a*b/[c]"},
		{"**/**/**/**/**/target", strings.Repeat("d/", 24) + "miss"},
		{"src/[unclosed", "src/a"},
		{"trailing\\", "trailing"},
		{"", ""},
		{"**", "a/b/c"},
		{"**", "/"},
		{"**/*", "/"},
		{"/**", "/a/b"},
		{"/**", "/"},
		{"/*", "/a"},
		{"/*", "/"},
		{"*", "/"},
		{"***", "/"},
		{"*/a", "/a"},
		{"*/etc/passwd", "/etc/passwd"},
		{"/a", "a"},
		{"a//b/", "a/b"},
	}
	for _, s := range seeds {
		f.Add(s.pat, s.cand)
	}

	f.Fuzz(func(t *testing.T, pat, cand string) {
		if len(pat) > 256 || len(cand) > 256 {
			return
		}
		start := time.Now()
		got, err := MatchGlobstar(pat, cand)
		if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
			t.Fatalf("MatchGlobstar(%q, %q) exceeded bounded runtime: %v", pat, cand, elapsed)
		}

		refOK, refValid := oracleMatchGlobstar(pat, cand)
		if !refValid {
			if got {
				t.Fatalf("invalid pattern %q matched %q", pat, cand)
			}
			if !errors.Is(err, ErrInvalidGlob) {
				t.Fatalf("invalid pattern %q returned err=%v, want ErrInvalidGlob", pat, err)
			}
			return
		}
		if err != nil {
			t.Fatalf("valid pattern %q returned unexpected err=%v", pat, err)
		}
		if got != refOK {
			t.Fatalf("MatchGlobstar(%q, %q) = %v, oracle = %v", pat, cand, got, refOK)
		}

		// Secondary cross-check against stdlib path.Match for non-globstar patterns
		// within the subset where slash normalization, escape handling, negation syntax
		// (path.Match uses [^...] instead of POSIX [!...] ), and empty-segment semantics coincide
		// (path.Match allows "/*" to match "/", "*" to match "", and "*/a" to match "/a").
		if shouldCrossCheckPathMatch(pat, cand) {
			stdOK, stdErr := path.Match(pat, cand)
			if stdErr == nil && got != stdOK {
				t.Fatalf("MatchGlobstar(%q, %q) = %v disagrees with path.Match = %v", pat, cand, got, stdOK)
			}
		}
	})
}

func shouldCrossCheckPathMatch(pat, cand string) bool {
	if cand == "" || cand == "/" || strings.ContainsRune(pat, 0) || strings.ContainsRune(cand, 0) {
		return false
	}
	if !utf8.ValidString(pat) || !utf8.ValidString(cand) {
		return false
	}
	// Go stdlib path.Match steps '*' byte-by-byte across multi-byte UTF-8 runes,
	// so only cross-check ASCII patterns/candidates against path.Match.
	for i := 0; i < len(pat); i++ {
		if pat[i] >= 0x80 {
			return false
		}
	}
	for i := 0; i < len(cand); i++ {
		if cand[i] >= 0x80 {
			return false
		}
	}
	if strings.Contains(pat, "\\") || strings.Contains(cand, "\\") {
		return false
	}
	if strings.Contains(pat, "[!") || strings.Contains(pat, "[^") {
		return false
	}
	if strings.HasPrefix(cand, "/") && !strings.HasPrefix(pat, "/") {
		return false
	}
	if strings.Contains(pat, "//") || strings.Contains(cand, "//") {
		return false
	}
	if (pat != "/" && strings.HasSuffix(pat, "/")) || strings.HasSuffix(cand, "/") {
		return false
	}
	for _, seg := range strings.Split(pat, "/") {
		if seg == "**" {
			return false
		}
	}
	return true
}

// oracleMatchGlobstar is a completely independent memoized recursive segment/rune matcher.
// It explicitly tracks patAbs vs candAbs without using an empty-string root sentinel.
func oracleMatchGlobstar(pattern, candidate string) (matched bool, valid bool) {
	if pattern == "" || strings.ContainsRune(pattern, 0) {
		return false, false
	}
	patAbs, pSegs := oracleSplitNonEmpty(pattern)
	for _, seg := range pSegs {
		if seg == "**" {
			continue
		}
		if !oracleValidateSeg(seg) {
			return false, false
		}
	}
	if strings.ContainsRune(candidate, 0) || !utf8.ValidString(candidate) {
		return false, true
	}
	candAbs, cSegs := oracleSplitNonEmpty(candidate)

	if patAbs && !candAbs {
		return false, true
	}
	if candAbs && !patAbs {
		// Relative patterns may match an absolute path only when leading with "**".
		if len(pSegs) == 0 || pSegs[0] != "**" {
			return false, true
		}
	}
	return oracleMatchSegSlices(pSegs, cSegs), true
}

func oracleMatchSegSlices(pSegs, cSegs []string) bool {
	type key struct{ pi, ci int }
	memo := make(map[key]bool)
	var rec func(pi, ci int) bool
	rec = func(pi, ci int) bool {
		if pi == len(pSegs) {
			return ci == len(cSegs)
		}
		k := key{pi, ci}
		if v, ok := memo[k]; ok {
			return v
		}
		var res bool
		if pSegs[pi] == "**" {
			res = rec(pi+1, ci) || (ci < len(cSegs) && rec(pi, ci+1))
		} else if ci < len(cSegs) && oracleMatchSeg(pSegs[pi], cSegs[ci]) {
			res = rec(pi+1, ci+1)
		}
		memo[k] = res
		return res
	}
	return rec(0, 0)
}

func oracleSplitNonEmpty(s string) (abs bool, segs []string) {
	abs = strings.HasPrefix(s, "/")
	for _, part := range strings.Split(s, "/") {
		if part != "" {
			segs = append(segs, part)
		}
	}
	return abs, segs
}

func oracleValidateSeg(seg string) bool {
	i := 0
	for i < len(seg) {
		r, w := utf8.DecodeRuneInString(seg[i:])
		if r == utf8.RuneError && w == 1 {
			return false
		}
		i += w
		switch r {
		case '\\':
			if i >= len(seg) {
				return false
			}
			er, ew := utf8.DecodeRuneInString(seg[i:])
			if er == utf8.RuneError && ew == 1 {
				return false
			}
			i += ew
		case '[':
			if i < len(seg) && seg[i] == '!' {
				i++
			}
			if i >= len(seg) || seg[i] == ']' {
				return false
			}
			closed := false
			for i < len(seg) {
				if seg[i] == ']' {
					i++
					closed = true
					break
				}
				lo, n, ok := oracleReadClassChar(seg, i)
				if !ok {
					return false
				}
				i = n
				if i < len(seg) && seg[i] == '-' && i+1 < len(seg) && seg[i+1] != ']' {
					i++
					hi, n2, ok2 := oracleReadClassChar(seg, i)
					if !ok2 || hi < lo {
						return false
					}
					i = n2
				}
			}
			if !closed {
				return false
			}
		}
	}
	return true
}

func oracleReadClassChar(seg string, i int) (rune, int, bool) {
	if i >= len(seg) {
		return 0, i, false
	}
	r, w := utf8.DecodeRuneInString(seg[i:])
	if r == utf8.RuneError && w == 1 {
		return 0, i, false
	}
	i += w
	if r == '\\' {
		if i >= len(seg) {
			return 0, i, false
		}
		er, ew := utf8.DecodeRuneInString(seg[i:])
		if er == utf8.RuneError && ew == 1 {
			return 0, i, false
		}
		return er, i + ew, true
	}
	return r, i, true
}

func oracleMatchSeg(pat, text string) bool {
	type key struct{ pi, ti int }
	memo := make(map[key]bool)

	var rec func(pi, ti int) bool
	rec = func(pi, ti int) bool {
		if pi == len(pat) {
			return ti == len(text)
		}
		k := key{pi, ti}
		if v, ok := memo[k]; ok {
			return v
		}
		pr, pw := utf8.DecodeRuneInString(pat[pi:])
		var res bool
		switch pr {
		case '*':
			res = rec(pi+pw, ti)
			if !res && ti < len(text) {
				_, tw := utf8.DecodeRuneInString(text[ti:])
				res = rec(pi, ti+tw)
			}
		case '?':
			if ti < len(text) {
				_, tw := utf8.DecodeRuneInString(text[ti:])
				res = rec(pi+pw, ti+tw)
			}
		case '\\':
			er, ew := utf8.DecodeRuneInString(pat[pi+pw:])
			if ti < len(text) {
				tr, tw := utf8.DecodeRuneInString(text[ti:])
				if er == tr {
					res = rec(pi+pw+ew, ti+tw)
				}
			}
		case '[':
			if ti < len(text) {
				tr, tw := utf8.DecodeRuneInString(text[ti:])
				matched, nextPi := oracleEvalClass(pat, pi+pw, tr)
				if matched {
					res = rec(nextPi, ti+tw)
				}
			}
		default:
			if ti < len(text) {
				tr, tw := utf8.DecodeRuneInString(text[ti:])
				if pr == tr {
					res = rec(pi+pw, ti+tw)
				}
			}
		}
		memo[k] = res
		return res
	}
	return rec(0, 0)
}

func oracleEvalClass(pat string, i int, target rune) (bool, int) {
	neg := false
	if pat[i] == '!' {
		neg = true
		i++
	}
	hit := false
	for pat[i] != ']' {
		lo, n, _ := oracleReadClassChar(pat, i)
		i = n
		hi := lo
		if i < len(pat) && pat[i] == '-' && i+1 < len(pat) && pat[i+1] != ']' {
			i++
			hi, n, _ = oracleReadClassChar(pat, i)
			i = n
		}
		if target >= lo && target <= hi {
			hit = true
		}
	}
	if neg {
		return !hit, i + 1
	}
	return hit, i + 1
}
