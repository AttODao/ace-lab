package glob

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// FuzzGlobstarMatch implements independent oracle F1 (test-plan.md §1.3).
// It never calls MatchGlobstar inside the reference matcher, verifies bounded runtime
// against pathological globstar repetition, and checks exact boolean equivalence.
func FuzzGlobstarMatch(f *testing.F) {
	seeds := []struct{ pat, cand string }{
		{"/home/u/.ssh/**", "/home/u/.ssh/keys/prod/id_rsa"},
		{"**/*.age", "secrets.age"},
		{"**/*.age", "a/b/c/secrets.age"},
		{"**/auth/**", "internal/auth/v2/jwt.go"},
		{"web/**", "web2/index.html"},
		{"[a-z]?[!0-9]*", "a充xfoo"},
		{`a\*b/\[c\]`, "a*b/[c]"},
		{"**/**/**/**/**/target", strings.Repeat("d/", 24) + "miss"},
		{"src/[unclosed", "src/a"},
		{"trailing\\", "trailing"},
		{"", ""},
		{"**", "a/b/c"},
		{"/**", "/a/b"},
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
	})
}

// oracleMatchGlobstar is a completely independent memoized recursive segment/rune matcher.
func oracleMatchGlobstar(pattern, candidate string) (matched bool, valid bool) {
	if pattern == "" || strings.ContainsRune(pattern, 0) {
		return false, false
	}
	pSegs := oracleSplitPath(pattern)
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
	cSegs := oracleSplitPath(candidate)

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
	return rec(0, 0), true
}

func oracleSplitPath(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	if s[0] == '/' {
		out = append(out, "")
	}
	for _, part := range strings.Split(s, "/") {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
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
