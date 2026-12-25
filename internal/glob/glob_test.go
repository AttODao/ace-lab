package glob

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestGlobstarMatchingAndApprovalsDenyCoverage(t *testing.T) {
	t.Run("valid patterns", func(t *testing.T) {
		cases := []struct {
			name    string
			pattern string
			path    string
			want    bool
		}{
			// Single-segment wildcards & rune classes
			{name: "star matches single segment", pattern: "src/*.go", path: "src/main.go", want: true},
			{name: "star does not cross slash", pattern: "src/*.go", path: "src/sub/main.go", want: false},
			{name: "question matches single utf8 rune", pattern: "file-?.txt", path: "file-充.txt", want: true},
			{name: "question rejects slash", pattern: "a?b", path: "a/b", want: false},
			{name: "question rejects two runes", pattern: "a?b", path: "axxb", want: false},
			{name: "class range match", pattern: "log-[a-z][0-9].txt", path: "log-c4.txt", want: true},
			{name: "class range reject", pattern: "log-[a-z][0-9].txt", path: "log-C4.txt", want: false},
			{name: "negated class match", pattern: "log-[!0-9].txt", path: "log-a.txt", want: true},
			{name: "negated class reject", pattern: "log-[!0-9].txt", path: "log-5.txt", want: false},
			{name: "escaped literal star", pattern: `a\*b`, path: "a*b", want: true},
			{name: "escaped literal star rejects other", pattern: `a\*b`, path: "axxxb", want: false},
			{name: "escaped bracket in class", pattern: `[a\]b]`, path: "]", want: true},
			{name: "literal dash at class end", pattern: `[a-]`, path: "-", want: true},

			// Globstar coverage matching spec & approvals.deny
			{name: "ssh globstar direct child", pattern: "/home/u/.ssh/**", path: "/home/u/.ssh/id_ed25519", want: true},
			{name: "ssh globstar nested 3 levels", pattern: "/home/u/.ssh/**", path: "/home/u/.ssh/keys/prod/id_rsa", want: true},
			{name: "ssh globstar zero segments", pattern: "/home/u/.ssh/**", path: "/home/u/.ssh", want: true},
			{name: "ssh globstar rejects sshrc prefix", pattern: "/home/u/.ssh/**", path: "/home/u/.sshrc", want: false},
			{name: "ssh globstar rejects nested other", pattern: "/home/u/.ssh/**", path: "/home/u/other/.ssh/key", want: false},
			{name: "ssh globstar rejects relative", pattern: "/home/u/.ssh/**", path: "home/u/.ssh/id_ed25519", want: false},

			{name: "age root zero leading segments", pattern: "**/*.age", path: "secrets.age", want: true},
			{name: "age nested 4 segments", pattern: "**/*.age", path: "infra/secrets/db/master.age", want: true},
			{name: "age absolute path", pattern: "**/*.age", path: "/run/keys/master.age", want: true},
			{name: "age wrong suffix", pattern: "**/*.age", path: "infra/secrets.age.bak", want: false},

			{name: "web subtree file", pattern: "web/**", path: "web/index.html", want: true},
			{name: "web subtree nested", pattern: "web/**", path: "web/static/css/app.css", want: true},
			{name: "web subtree rejects web2", pattern: "web/**", path: "web2/index.html", want: false},
			{name: "web subtree rejects internal web", pattern: "web/**", path: "internal/web/embed.go", want: false},

			{name: "interior globstar zero leading", pattern: "**/auth/**", path: "auth/jwt.go", want: true},
			{name: "interior globstar deep", pattern: "**/auth/**", path: "a/b/c/auth/d/e/jwt.go", want: true},
			{name: "interior globstar zero trailing", pattern: "**/auth/**", path: "pkg/auth", want: true},
			{name: "interior globstar rejects myauth", pattern: "**/auth/**", path: "pkg/myauth/jwt.go", want: false},

			{name: "run secrets deny", pattern: "/run/secrets/**", path: "/run/secrets/db/password", want: true},
			{name: "run secrets rejects sibling", pattern: "/run/secrets/**", path: "/run/secrets-public/x", want: false},
			{name: "keystore deep match", pattern: "**/*keystore*", path: "app/android/debug-keystore.jks", want: true},
			{name: "keystore root match", pattern: "**/*keystore*", path: "mykeystore", want: true},

			// Root-slash / absolute-vs-relative boundary checks (P0-1)
			{name: "star rejects root slash", pattern: "*", path: "/", want: false},
			{name: "triple star rejects root slash", pattern: "***", path: "/", want: false},
			{name: "relative star rejects abs single", pattern: "*/a", path: "/a", want: false},
			{name: "relative star rejects etc passwd", pattern: "*/etc/passwd", path: "/etc/passwd", want: false},
			{name: "abs star matches abs child", pattern: "/*", path: "/a", want: true},
			{name: "abs star rejects bare root", pattern: "/*", path: "/", want: false},
			{name: "abs globstar matches bare root", pattern: "/**", path: "/", want: true},
			{name: "rel globstar age matches abs path", pattern: "**/*.age", path: "/run/keys/master.age", want: true},
			{name: "abs rejects relative", pattern: "/a", path: "a", want: false},
			{name: "relative globstar matches bare root", pattern: "**", path: "/", want: true},
			{name: "relative globstar star rejects bare root", pattern: "**/*", path: "/", want: false},
			{name: "relative globstar star matches abs child", pattern: "**/*", path: "/a", want: true},
			{name: "relative question rejects root", pattern: "?", path: "/", want: false},
			{name: "relative class rejects root", pattern: "[!a]", path: "/", want: false},

			// Slash normalization and edge cases
			{name: "duplicate slashes collapsed", pattern: "a//**/b/", path: "a/x/y/b", want: true},
			{name: "root only", pattern: "/", path: "/", want: true},
			{name: "root only rejects child", pattern: "/", path: "/a", want: false},
			{name: "root globstar matches abs", pattern: "/**", path: "/a/b/c", want: true},
			{name: "root globstar rejects rel", pattern: "/**", path: "a/b/c", want: false},
			{name: "bare globstar matches empty", pattern: "**", path: "", want: true},
			{name: "bare globstar matches abs", pattern: "**", path: "/a/b", want: true},
			{name: "star rejects empty", pattern: "*", path: "", want: false},
			{name: "nul in candidate returns false", pattern: "**", path: "a\x00b", want: false},
			{name: "invalid utf8 in candidate returns false", pattern: "a*", path: "a\xffb", want: false},
			{name: "invalid utf8 in candidate under globstar returns false", pattern: "**", path: "\xb0", want: false},
			{name: "trailing lone bracket literal", pattern: "a]", path: "a]", want: true},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if err := ValidateGlob(tc.pattern); err != nil {
					t.Fatalf("ValidateGlob(%q) unexpected error: %v", tc.pattern, err)
				}
				got, err := MatchGlobstar(tc.pattern, tc.path)
				if err != nil {
					t.Fatalf("MatchGlobstar(%q, %q) unexpected error: %v", tc.pattern, tc.path, err)
				}
				if got != tc.want {
					t.Fatalf("MatchGlobstar(%q, %q) = %v, want %v", tc.pattern, tc.path, got, tc.want)
				}
			})
		}
	})

	t.Run("malformed patterns return false and ErrInvalidGlob", func(t *testing.T) {
		badPatterns := []struct {
			name    string
			pattern string
		}{
			{name: "empty", pattern: ""},
			{name: "nul byte", pattern: "a\x00b"},
			{name: "unclosed class", pattern: "src/[abc"},
			{name: "unclosed negated class", pattern: "src/[!"},
			{name: "empty class", pattern: "src/[]"},
			{name: "empty negated class", pattern: "src/[!]"},
			{name: "reversed range", pattern: "src/[z-a]"},
			{name: "trailing escape", pattern: `src/foo\`},
			{name: "trailing escape in class", pattern: `src/[a\`},
			{name: "slash splits class", pattern: "[a/b]"},
			{name: "invalid utf8", pattern: "src/\xff"},
		}
		for _, tc := range badPatterns {
			t.Run(tc.name, func(t *testing.T) {
				err := ValidateGlob(tc.pattern)
				if !errors.Is(err, ErrInvalidGlob) {
					t.Fatalf("ValidateGlob(%q) err = %v, want ErrInvalidGlob", tc.pattern, err)
				}
				matched, merr := MatchGlobstar(tc.pattern, "src/a")
				if matched {
					t.Fatalf("MatchGlobstar(%q, %q) matched = true, want false", tc.pattern, "src/a")
				}
				if !errors.Is(merr, ErrInvalidGlob) {
					t.Fatalf("MatchGlobstar(%q, %q) err = %v, want ErrInvalidGlob", tc.pattern, "src/a", merr)
				}
			})
		}
	})

	t.Run("pathological globstar stays bounded", func(t *testing.T) {
		pattern := strings.Repeat("**/", 40) + strings.Repeat("a*", 20) + "target"
		cand := strings.Repeat("x/", 40) + strings.Repeat("ab", 40) + "nomatch"
		start := time.Now()
		got, err := MatchGlobstar(pattern, cand)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("MatchGlobstar error: %v", err)
		}
		if got {
			t.Fatalf("expected non-match on pathological input")
		}
		if elapsed > 200*time.Millisecond {
			t.Fatalf("MatchGlobstar took %v on pathological input (expected <200ms)", elapsed)
		}
	})
}
