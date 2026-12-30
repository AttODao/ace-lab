package edit_test

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/AttODao/ace-lab/internal/edit"
)

var hashlinePrefixRE = regexp.MustCompile(`^[1-9][0-9]*:[0-9a-f]{4}\| `)

func assertNoTmpFiles(t *testing.T, dir string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() && strings.Contains(d.Name(), ".tmp") {
			t.Errorf("leftover temp file found: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
}

func TestHashlineHash4FormatExactApplyAndStaleHashRejection(t *testing.T) {
	var lines []string
	for i := 1; i <= 20; i++ {
		lines = append(lines, fmt.Sprintf("line-%02d value = %d", i, i*10))
	}
	orig := strings.Join(lines, "\n") + "\n"

	formatted := edit.FormatHashlines(orig)
	fmtLines := strings.Split(strings.TrimSuffix(formatted, "\n"), "\n")
	if len(fmtLines) != 20 {
		t.Fatalf("formatted line count = %d, want 20", len(fmtLines))
	}
	for i, fl := range fmtLines {
		if !hashlinePrefixRE.MatchString(fl) {
			t.Fatalf("line %d formatted %q does not match hash4 pattern", i+1, fl)
		}
		wantPrefix := fmt.Sprintf("%d:%s| %s", i+1, edit.Hash4(lines[i]), lines[i])
		if fl != wantPrefix {
			t.Fatalf("line %d formatted = %q, want %q", i+1, fl, wantPrefix)
		}
	}

	// Reject malformed refs and invalid ranges.
	badRefs := []struct {
		name  string
		start string
		end   string
	}{
		{"2-digit hash", "11:a3", "11:" + edit.Hash4(lines[10])},
		{"uppercase hash", "11:" + strings.ToUpper(edit.Hash4(lines[10])), "11:" + edit.Hash4(lines[10])},
		{"zero line", "0:0000", "1:" + edit.Hash4(lines[0])},
		{"end before start", "12:" + edit.Hash4(lines[11]), "11:" + edit.Hash4(lines[10])},
		{"end out of range", "1:" + edit.Hash4(lines[0]), "21:abcd"},
	}
	for _, tc := range badRefs {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			if _, err := edit.ApplyHashline(orig, tc.start, tc.end, "x", 50); !errors.Is(err, edit.ErrInvalidEdit) {
				t.Fatalf("got err=%v, want ErrInvalidEdit", err)
			}
		})
	}

	// Exact multi-line apply on lines 11..19.
	dir := t.TempDir()
	target := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(target, []byte(orig), 0o644); err != nil {
		t.Fatalf("write sample: %v", err)
	}
	startRef := fmt.Sprintf("11:%s", edit.Hash4(lines[10]))
	endRef := fmt.Sprintf("19:%s", edit.Hash4(lines[18]))
	updated, err := edit.ApplyHashlineFile(target, startRef, endRef, "replaced-A\nreplaced-B\n", 50, nil)
	if err != nil {
		t.Fatalf("ApplyHashlineFile failed: %v", err)
	}
	want := strings.Join(append(append([]string(nil), lines[:10]...), "replaced-A", "replaced-B", lines[19]), "\n") + "\n"
	if updated != want {
		t.Fatalf("updated mismatch:\ngot:\n%s\nwant:\n%s", updated, want)
	}
	disk, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read sample: %v", err)
	}
	if string(disk) != want {
		t.Fatalf("disk content mismatch")
	}

	// Insert 1 line at line 2 and retry stale refs: must fail with ErrStaleHashline,
	// leave disk untouched, and include refreshed +/-8 context lines.
	shiftedLines := append([]string{lines[0], "inserted-at-2"}, lines[1:]...)
	shifted := strings.Join(shiftedLines, "\n") + "\n"
	if err := os.WriteFile(target, []byte(shifted), 0o644); err != nil {
		t.Fatalf("write shifted: %v", err)
	}
	_, err = edit.ApplyHashlineFile(target, startRef, endRef, "should-not-apply", 50, nil)
	if !errors.Is(err, edit.ErrStaleHashline) {
		t.Fatalf("got err=%v, want ErrStaleHashline", err)
	}
	var staleErr *edit.StaleHashlineError
	if !errors.As(err, &staleErr) {
		t.Fatalf("expected *StaleHashlineError, got %T", err)
	}
	// Context must include exactly +/-8 around 11..19 => lines 3..21 of the 21-line shifted doc.
	var ctxLines []string
	for ln := 3; ln <= 21; ln++ {
		ctxLines = append(ctxLines, fmt.Sprintf("%d:%s| %s", ln, edit.Hash4(shiftedLines[ln-1]), shiftedLines[ln-1]))
	}
	wantContext := strings.Join(ctxLines, "\n")
	if staleErr.Context != wantContext {
		t.Fatalf("stale context mismatch:\ngot:\n%s\nwant:\n%s", staleErr.Context, wantContext)
	}
	// The refreshed window must never leak lines outside +/-8.
	if strings.HasPrefix(staleErr.Context, "2:") || strings.Contains(staleErr.Context, "\n2:") {
		t.Fatalf("stale context leaked line 2 outside the +/-8 window:\n%s", staleErr.Context)
	}
	if strings.Contains(staleErr.Context, "\n22:") {
		t.Fatalf("stale context leaked line 22 outside the +/-8 window:\n%s", staleErr.Context)
	}
	diskAfter, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read after stale: %v", err)
	}
	if string(diskAfter) != shifted {
		t.Fatalf("stale apply mutated file on disk")
	}
	assertNoTmpFiles(t, dir)
}

func TestFuzzy4StageAllStagesSuccessAmbiguityAndRejections(t *testing.T) {
	// Stage 1: Exact.
	s1Doc := "alpha\nbeta\ngamma\n"
	out, stage, err := edit.ApplyFuzzy4Stage(s1Doc, "beta", "BETA", 50)
	if err != nil || stage != 1 || out != "alpha\nBETA\ngamma\n" {
		t.Fatalf("stage 1 got (%q, %d, %v)", out, stage, err)
	}

	// Stage 2: Line-trimmed.
	s2Doc := "func f() {\n    return 1\n}\n"
	out, stage, err = edit.ApplyFuzzy4Stage(s2Doc, "  return 1  ", "  return 2", 50)
	if err != nil || stage != 2 || out != "func f() {\n    return 2\n}\n" {
		t.Fatalf("stage 2 got (%q, %d, %v)", out, stage, err)
	}

	// Stage 3: Relative-IndentNormalized (2-space -> 8-space).
	s3Doc := "func f() {\n        if ok {\n          call()\n        }\n}\n"
	s3Old := "if ok {\n  call()\n}"
	s3New := "if ok {\n  callV2()\n  log()\n}"
	out, stage, err = edit.ApplyFuzzy4Stage(s3Doc, s3Old, s3New, 50)
	wantS3 := "func f() {\n        if ok {\n          callV2()\n          log()\n        }\n}\n"
	if err != nil || stage != 3 || out != wantS3 {
		t.Fatalf("stage 3 got (%q, %d, %v), want %q", out, stage, err, wantS3)
	}

	// Stage 4: Block-Anchor + rune Levenshtein >= 0.85.
	s4Doc := "func run() {\n    veryLongIdentifierAlpha := computeValue(1)\n    return veryLongIdentifierAlpha\n}\n"
	s4Old := "func run() {\n    veryLongIdentifierAlphb := computeValue(1)\n    return veryLongIdentifierAlpha\n}"
	s4New := "func run() {\n    return computeValue(2)\n}"
	out, stage, err = edit.ApplyFuzzy4Stage(s4Doc, s4Old, s4New, 50)
	wantS4 := "func run() {\n    return computeValue(2)\n}\n"
	if err != nil || stage != 4 || out != wantS4 {
		t.Fatalf("stage 4 got (%q, %d, %v), want %q", out, stage, err, wantS4)
	}

	// All-4-stage ambiguity guard: 2 candidates at EVERY stage must return ErrAmbiguousMatch and leave disk untouched.
	dir := t.TempDir()
	ambCases := []struct {
		name      string
		doc       string
		oldText   string
		wantStage int
	}{
		{
			name:      "stage1_exact_dup",
			doc:       "a\ntarget\nb\ntarget\nc\n",
			oldText:   "target",
			wantStage: 1,
		},
		{
			name:      "stage2_trimmed_dup",
			doc:       "  lineA\nx\n    lineA\ny\n",
			oldText:   "lineA",
			wantStage: 2,
		},
		{
			name:      "stage3_relative_indent_dup",
			doc:       "  if x {\n    a()\n  }\nsep\n      if x {\n        a()\n      }\n",
			oldText:   "if x {\n  a()\n}",
			wantStage: 3,
		},
		{
			name:      "stage4_anchor_dup",
			doc:       "start {\n  veryLongIdentifierAlpha := compute(1)\n}\nmid\nstart {\n  veryLongIdentifierAlphx := compute(1)\n}\n",
			oldText:   "start {\n  veryLongIdentifierAlphz := compute(1)\n}",
			wantStage: 4,
		},
	}
	for _, tc := range ambCases {
		t.Run("ambiguity/"+tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name+".txt")
			if err := os.WriteFile(p, []byte(tc.doc), 0o644); err != nil {
				t.Fatalf("write: %v", err)
			}
			_, st, err := edit.ApplyFuzzy4StageFile(p, tc.oldText, "replacement", 50, nil)
			if !errors.Is(err, edit.ErrAmbiguousMatch) {
				t.Fatalf("got (stage=%d, err=%v), want ErrAmbiguousMatch", st, err)
			}
			if st != tc.wantStage {
				t.Fatalf("got stage=%d, want %d", st, tc.wantStage)
			}
			after, rerr := os.ReadFile(p)
			if rerr != nil {
				t.Fatalf("read after: %v", rerr)
			}
			if string(after) != tc.doc {
				t.Fatalf("ambiguous edit mutated file on disk")
			}
		})
	}

	// Reject empty oldText, 1-line Stage 4 miss, and Stage 4 similarity < 0.85.
	if _, _, err := edit.ApplyFuzzy4Stage(s1Doc, "", "x", 50); !errors.Is(err, edit.ErrInvalidEdit) {
		t.Fatalf("empty oldText err=%v, want ErrInvalidEdit", err)
	}
	if _, _, err := edit.ApplyFuzzy4Stage("abcdefg1234567890\n", "abcdefg1234567891", "x", 50); !errors.Is(err, edit.ErrNoFuzzyMatch) {
		t.Fatalf("1-line fuzzy err=%v, want ErrNoFuzzyMatch", err)
	}
	lowSimDoc := "start\ncompletely different line here\nend\n"
	lowSimOld := "start\nxxxxxxxxxx yyyyyyyyy zzzz\nend"
	if _, _, err := edit.ApplyFuzzy4Stage(lowSimDoc, lowSimOld, "start\nnew\nend", 50); !errors.Is(err, edit.ErrNoFuzzyMatch) {
		t.Fatalf("low similarity err=%v, want ErrNoFuzzyMatch", err)
	}
	assertNoTmpFiles(t, dir)
}

func makeCanonicalWorktreeAuth(t *testing.T, wt string, deniedErr error) edit.PathAuthorizer {
	t.Helper()
	canonWT, err := filepath.EvalSymlinks(wt)
	if err != nil {
		t.Fatalf("eval worktree %s: %v", wt, err)
	}
	resolve := func(raw string) (string, error) {
		if raw == "" || strings.ContainsRune(raw, 0) {
			return "", deniedErr
		}
		start := raw
		if !filepath.IsAbs(start) {
			start = canonWT + string(filepath.Separator) + start
		}
		pending := strings.Split(filepath.ToSlash(start), "/")
		cur := string(filepath.Separator)
		hops := 0
		for len(pending) > 0 {
			seg := pending[0]
			pending = pending[1:]
			if seg == "" || seg == "." {
				continue
			}
			if seg == ".." {
				cur = filepath.Dir(cur)
				continue
			}
			next := filepath.Join(cur, seg)
			eval, eerr := filepath.EvalSymlinks(next)
			if eerr == nil {
				cur = eval
				continue
			}
			if !os.IsNotExist(eerr) {
				return "", deniedErr
			}
			info, lerr := os.Lstat(next)
			if os.IsNotExist(lerr) {
				cur = next
				continue
			}
			if lerr != nil {
				return "", deniedErr
			}
			if info.Mode()&os.ModeSymlink != 0 {
				hops++
				if hops > 40 {
					return "", deniedErr
				}
				target, rerr := os.Readlink(next)
				if rerr != nil {
					return "", deniedErr
				}
				if filepath.IsAbs(target) {
					cur = string(filepath.Separator)
				}
				tSegs := strings.Split(filepath.ToSlash(target), "/")
				pending = append(append(make([]string, 0, len(tSegs)+len(pending)), tSegs...), pending...)
				continue
			}
			cur = next
		}
		return filepath.Clean(cur), nil
	}
	return func(p string) error {
		resolved, rerr := resolve(p)
		if rerr != nil {
			return rerr
		}
		rel, err := filepath.Rel(canonWT, resolved)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return deniedErr
		}
		slash := filepath.ToSlash(rel)
		if slash == ".git/config" || slash == ".git/hooks" || strings.HasPrefix(slash, ".git/hooks/") {
			return deniedErr
		}
		return nil
	}
}

func TestV4APatchMultiFileAtomicityAndPathEscape(t *testing.T) {
	dir := t.TempDir()
	wt := filepath.Join(dir, "wt")
	secretDir := filepath.Join(dir, "secret")
	if err := os.MkdirAll(filepath.Join(wt, "pkg"), 0o755); err != nil {
		t.Fatalf("mkdir pkg: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(wt, ".git", "hooks"), 0o755); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	if err := os.MkdirAll(secretDir, 0o700); err != nil {
		t.Fatalf("mkdir secret: %v", err)
	}
	if err := os.WriteFile(filepath.Join(secretDir, "key"), []byte("SECRET"), 0o600); err != nil {
		t.Fatalf("write secret: %v", err)
	}
	if err := os.Symlink(secretDir, filepath.Join(wt, "symlink_to_secret")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	existingPath := filepath.Join(wt, "pkg", "existing.go")
	obsoletePath := filepath.Join(wt, "pkg", "obsolete.go")
	addedPath := filepath.Join(wt, "pkg", "added.go")
	if err := os.WriteFile(existingPath, []byte("package pkg\n\nfunc Old() int { return 1 }\n"), 0o644); err != nil {
		t.Fatalf("write existing: %v", err)
	}
	if err := os.WriteFile(obsoletePath, []byte("package pkg\n"), 0o644); err != nil {
		t.Fatalf("write obsolete: %v", err)
	}

	patch := strings.Join([]string{
		"*** Begin Patch",
		"*** Add File: pkg/added.go",
		"+package pkg",
		"+",
		"+func Added() int { return 2 }",
		"*** Update File: pkg/existing.go",
		"@@",
		" package pkg",
		" ",
		"-func Old() int { return 1 }",
		"+func New() int { return 3 }",
		"*** Delete File: pkg/obsolete.go",
		"*** End Patch",
	}, "\n") + "\n"

	touched, err := edit.ApplyV4APatch(wt, patch, 50, nil)
	if err != nil {
		t.Fatalf("ApplyV4APatch failed: %v", err)
	}
	if len(touched) != 3 {
		t.Fatalf("touched=%v, want 3 entries", touched)
	}
	if got, rerr := os.ReadFile(addedPath); rerr != nil || string(got) != "package pkg\n\nfunc Added() int { return 2 }\n" {
		t.Fatalf("added.go got (%q, %v)", got, rerr)
	}
	if got, rerr := os.ReadFile(existingPath); rerr != nil || string(got) != "package pkg\n\nfunc New() int { return 3 }\n" {
		t.Fatalf("existing.go got (%q, %v)", got, rerr)
	}
	if _, serr := os.Stat(obsoletePath); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("obsolete.go should be deleted, stat err=%v", serr)
	}

	// Overlapping hunks rejected.
	overlapPatch := strings.Join([]string{
		"*** Begin Patch",
		"*** Update File: pkg/existing.go",
		"@@",
		" package pkg",
		" ",
		"-func New() int { return 3 }",
		"+func A() int { return 4 }",
		"@@",
		" ",
		"-func New() int { return 3 }",
		"+func B() int { return 5 }",
		"*** End Patch",
	}, "\n")
	if _, err := edit.ApplyV4APatch(wt, overlapPatch, 50, nil); !errors.Is(err, edit.ErrInvalidEdit) {
		t.Fatalf("overlapping hunk err=%v, want ErrInvalidEdit", err)
	}

	// Atomic multi-file rollback: File 1 update + File 2 add valid, File 3 fails context.
	origExisting, err := os.ReadFile(existingPath)
	if err != nil {
		t.Fatalf("read origExisting: %v", err)
	}
	rollbackPatch := strings.Join([]string{
		"*** Begin Patch",
		"*** Update File: pkg/existing.go",
		"@@",
		"-func New() int { return 3 }",
		"+func ShouldRollback() int { return 9 }",
		"*** Add File: pkg/should_not_exist.go",
		"+package pkg",
		"*** Update File: pkg/added.go",
		"@@",
		"-does not match context",
		"+never",
		"*** End Patch",
	}, "\n")
	if _, err := edit.ApplyV4APatch(wt, rollbackPatch, 50, nil); err == nil {
		t.Fatal("expected rollbackPatch to fail")
	}
	afterExisting, err := os.ReadFile(existingPath)
	if err != nil {
		t.Fatalf("read afterExisting: %v", err)
	}
	if !bytes.Equal(origExisting, afterExisting) {
		t.Fatalf("rollback failed: existing.go mutated")
	}
	if _, serr := os.Stat(filepath.Join(wt, "pkg", "should_not_exist.go")); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("rollback failed: should_not_exist.go exists")
	}
	assertNoTmpFiles(t, wt)

	// Path traversal, absolute path, symlink escape, and .git/hooks denial via real canonicalizing PathAuthorizer.
	authErr := errors.New("denied by authorizer")
	auth := makeCanonicalWorktreeAuth(t, wt, authErr)
	escapePatches := []string{
		"*** Begin Patch\n*** Update File: ../../escape.txt\n@@\n-a\n+b\n*** End Patch",
		"*** Begin Patch\n*** Add File: /tmp/pwn\n+x\n*** End Patch",
		"*** Begin Patch\n*** Update File: symlink_to_secret/key\n@@\n-SECRET\n+PWN\n*** End Patch",
		"*** Begin Patch\n*** Add File: .git/hooks/pre-commit\n+#!/bin/sh\n*** End Patch",
	}
	for i, ep := range escapePatches {
		if _, err := edit.ApplyV4APatch(wt, ep, 50, auth); !errors.Is(err, authErr) {
			t.Fatalf("escape[%d] err=%v, want authErr", i, err)
		}
	}
	// Even with auth == nil, resolveWorktreeTarget must reject symlink_to_secret/key.
	if _, err := edit.ApplyV4APatch(wt, escapePatches[2], 50, nil); !errors.Is(err, edit.ErrInvalidEdit) {
		t.Fatalf("nil auth symlink escape err=%v, want ErrInvalidEdit", err)
	}
	if got, err := os.ReadFile(filepath.Join(secretDir, "key")); err != nil || string(got) != "SECRET" {
		t.Fatalf("secret file mutated: (%q, %v)", got, err)
	}
	if _, err := os.Stat(filepath.Join(wt, ".git", "hooks", "pre-commit")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf(".git/hooks/pre-commit should not exist")
	}

	// P2-2: conflicting file-vs-directory ancestor path prefixes rejected before Phase 2.
	conflictPatches := []string{
		"*** Begin Patch\n*** Add File: conflict\n+a\n*** Add File: conflict/child.txt\n+b\n*** End Patch",
		"*** Begin Patch\n*** Add File: conflict/child.txt\n+b\n*** Add File: conflict\n+a\n*** End Patch",
	}
	for i, cp := range conflictPatches {
		if _, err := edit.ApplyV4APatch(wt, cp, 50, nil); !errors.Is(err, edit.ErrInvalidEdit) {
			t.Fatalf("conflict[%d] err=%v, want ErrInvalidEdit", i, err)
		}
	}
	if _, err := os.Stat(filepath.Join(wt, "conflict")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("conflict path created on rejected patch")
	}

	// P2-3: ParseV4APatch trims blank lines around Begin/End Patch and accepts empty "" context lines in @@ hunks.
	blankTarget := filepath.Join(wt, "pkg", "blank.txt")
	if err := os.WriteFile(blankTarget, []byte("top\n\nold\n"), 0o644); err != nil {
		t.Fatalf("write blank.txt: %v", err)
	}
	blankCtxPatch := "\n\n*** Begin Patch\n*** Update File: pkg/blank.txt\n@@\n top\n\n-old\n+new\n*** End Patch\n\n"
	if _, err := edit.ApplyV4APatch(wt, blankCtxPatch, 50, nil); err != nil {
		t.Fatalf("blankCtxPatch failed: %v", err)
	}
	if got, err := os.ReadFile(blankTarget); err != nil || string(got) != "top\n\nnew\n" {
		t.Fatalf("blank.txt got (%q, %v), want %q", got, err, "top\n\nnew\n")
	}
	assertNoTmpFiles(t, wt)
}

func TestEditLineEndingsTrailingNewlineUnicodeAndPermissions(t *testing.T) {
	strategies := []string{edit.ModeHashline, edit.ModeFuzzy4Stage, edit.ModeV4AApplyPatch}

	applyVia := func(t *testing.T, mode, dir, rel, oldLine, newLine string, lineNo int, orig string) string {
		t.Helper()
		abs := filepath.Join(dir, rel)
		switch mode {
		case edit.ModeHashline:
			ref := fmt.Sprintf("%d:%s", lineNo, edit.Hash4(oldLine))
			res, err := edit.ApplyHashlineFile(abs, ref, ref, newLine, 50, nil)
			if err != nil {
				t.Fatalf("%s failed: %v", mode, err)
			}
			return res
		case edit.ModeFuzzy4Stage:
			res, _, err := edit.ApplyFuzzy4StageFile(abs, oldLine, newLine, 50, nil)
			if err != nil {
				t.Fatalf("%s failed: %v", mode, err)
			}
			return res
		case edit.ModeV4AApplyPatch:
			patch := fmt.Sprintf("*** Begin Patch\n*** Update File: %s\n@@\n-%s\n+%s\n*** End Patch", rel, oldLine, newLine)
			if _, err := edit.ApplyV4APatch(dir, patch, 50, nil); err != nil {
				t.Fatalf("%s failed: %v", mode, err)
			}
			data, err := os.ReadFile(abs)
			if err != nil {
				t.Fatalf("read after %s: %v", mode, err)
			}
			return string(data)
		default:
			t.Fatalf("unknown mode %s", mode)
			return ""
		}
	}

	for _, mode := range strategies {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()

			// 1. CRLF preservation.
			crlfOrig := "line1\r\nline2\r\nline3\r\n"
			crlfPath := filepath.Join(dir, "crlf.txt")
			if err := os.WriteFile(crlfPath, []byte(crlfOrig), 0o644); err != nil {
				t.Fatalf("write crlf: %v", err)
			}
			gotCRLF := applyVia(t, mode, dir, "crlf.txt", "line2", "LINE2", 2, crlfOrig)
			if gotCRLF != "line1\r\nLINE2\r\nline3\r\n" {
				t.Fatalf("CRLF not preserved: %q", gotCRLF)
			}

			// 2. Trailing newline fidelity (absent vs present).
			noNLOrig := "alpha\nbeta"
			noNLPath := filepath.Join(dir, "nonl.txt")
			if err := os.WriteFile(noNLPath, []byte(noNLOrig), 0o644); err != nil {
				t.Fatalf("write nonl: %v", err)
			}
			gotNoNL := applyVia(t, mode, dir, "nonl.txt", "beta", "BETA", 2, noNLOrig)
			if gotNoNL != "alpha\nBETA" {
				t.Fatalf("no-trailing-newline not preserved: %q", gotNoNL)
			}

			// 3. Executable 0755 permission preservation.
			execOrig := "#!/bin/sh\necho old\n"
			execPath := filepath.Join(dir, "run.sh")
			if err := os.WriteFile(execPath, []byte(execOrig), 0o755); err != nil {
				t.Fatalf("write exec: %v", err)
			}
			if err := os.Chmod(execPath, 0o755); err != nil {
				t.Fatalf("chmod exec: %v", err)
			}
			gotExec := applyVia(t, mode, dir, "run.sh", "echo old", "echo new", 2, execOrig)
			if gotExec != "#!/bin/sh\necho new\n" {
				t.Fatalf("exec edit got %q, want %q", gotExec, "#!/bin/sh\necho new\n")
			}
			info, err := os.Stat(execPath)
			if err != nil {
				t.Fatalf("stat exec: %v", err)
			}
			if info.Mode().Perm() != 0o755 {
				t.Fatalf("mode = %04o, want 0755", info.Mode().Perm())
			}

			// 4. 1-line boundary edit.
			oneOrig := "only"
			onePath := filepath.Join(dir, "one.txt")
			if err := os.WriteFile(onePath, []byte(oneOrig), 0o644); err != nil {
				t.Fatalf("write one: %v", err)
			}
			gotOne := applyVia(t, mode, dir, "one.txt", "only", "UPDATED", 1, oneOrig)
			if gotOne != "UPDATED" {
				t.Fatalf("1-line edit got %q, want %q", gotOne, "UPDATED")
			}

			assertNoTmpFiles(t, dir)
		})
	}

	// Japanese UTF-8 & Emoji rune-level Levenshtein (Stage 4 interior 1-rune typo).
	jpDoc := "header\n設定項目: 充電上限スライダを80%に制限する 🔧\nfooter\n"
	jpOld := "header\n設定項目: 充電上限スライダーを80%に制限する 🔧\nfooter"
	jpNew := "header\n設定項目: 充電上限スライダを90%に制限する 🔧\nfooter"
	gotJP, stage, err := edit.ApplyFuzzy4Stage(jpDoc, jpOld, jpNew, 50)
	if err != nil || stage != 4 {
		t.Fatalf("Japanese Stage 4 failed: stage=%d err=%v", stage, err)
	}
	wantJP := "header\n設定項目: 充電上限スライダを90%に制限する 🔧\nfooter\n"
	if gotJP != wantJP {
		t.Fatalf("gotJP=%q, want %q", gotJP, wantJP)
	}

	// Empty (0-byte) file boundary via V4A Add File.
	emptyDir := t.TempDir()
	emptyPath := filepath.Join(emptyDir, "empty.txt")
	if err := os.WriteFile(emptyPath, nil, 0o644); err != nil {
		t.Fatalf("write empty: %v", err)
	}
	if _, err := edit.ApplyHashline("", "1:e3b0", "1:e3b0", "x", 50); !errors.Is(err, edit.ErrInvalidEdit) {
		t.Fatalf("hashline on empty file err=%v, want ErrInvalidEdit", err)
	}
	if _, _, err := edit.ApplyFuzzy4Stage("", "x", "y", 50); !errors.Is(err, edit.ErrNoFuzzyMatch) {
		t.Fatalf("fuzzy on empty file err=%v, want ErrNoFuzzyMatch", err)
	}
	if _, err := edit.ApplyV4APatch(emptyDir, "*** Begin Patch\n*** Delete File: empty.txt\n*** End Patch", 50, nil); err != nil {
		t.Fatalf("delete empty file via v4a failed: %v", err)
	}

	// Trailing-blank-line fidelity on non-trailing-newline vs trailing-newline files.
	noNL := "alpha\nbeta"
	betaRef := "2:" + edit.Hash4("beta")
	for _, repl := range []string{"\n", "BETA\n\n"} {
		if _, err := edit.ApplyHashline(noNL, betaRef, betaRef, repl, 50); !errors.Is(err, edit.ErrInvalidEdit) {
			t.Fatalf("hashline no-NL final blank repl=%q err=%v, want ErrInvalidEdit", repl, err)
		}
		if _, _, err := edit.ApplyFuzzy4Stage(noNL, "beta", repl, 50); !errors.Is(err, edit.ErrInvalidEdit) {
			t.Fatalf("fuzzy no-NL final blank repl=%q err=%v, want ErrInvalidEdit", repl, err)
		}
	}
	alphaRef := "1:" + edit.Hash4("alpha")
	gotMidBlank, err := edit.ApplyHashline(noNL, alphaRef, alphaRef, "\n", 50)
	if err != nil || gotMidBlank != "\nbeta" {
		t.Fatalf("hashline no-NL non-final blank got (%q, %v), want %q", gotMidBlank, err, "\nbeta")
	}
	withNL := "alpha\nbeta\n"
	gotTrailBlank, err := edit.ApplyHashline(withNL, betaRef, betaRef, "BETA\n\n", 50)
	if err != nil || gotTrailBlank != "alpha\nBETA\n\n" {
		t.Fatalf("hashline with-NL final blank got (%q, %v), want %q", gotTrailBlank, err, "alpha\nBETA\n\n")
	}
}

func TestReadOnlyAndMaxSingleEditLinesInsertionAndDeletionEnforcement(t *testing.T) {
	if err := edit.ApplyReadOnly(); !errors.Is(err, edit.ErrReadOnlyEditRejected) {
		t.Fatalf("ApplyReadOnly err=%v, want ErrReadOnlyEditRejected", err)
	}

	makeLines := func(n int) []string {
		out := make([]string, n)
		for i := range n {
			out[i] = fmt.Sprintf("L%03d", i+1)
		}
		return out
	}

	ins50 := strings.Join(makeLines(50), "\n")
	ins51 := strings.Join(makeLines(51), "\n")
	del50Doc := strings.Join(makeLines(50), "\n") + "\n"
	del51Doc := strings.Join(makeLines(51), "\n") + "\n"

	// Hashline insertion & deletion bounds.
	if _, err := edit.ApplyHashline("L001\n", "1:"+edit.Hash4("L001"), "1:"+edit.Hash4("L001"), ins50, 50); err != nil {
		t.Fatalf("hashline 1->50 failed: %v", err)
	}
	if _, err := edit.ApplyHashline("L001\n", "1:"+edit.Hash4("L001"), "1:"+edit.Hash4("L001"), ins51, 50); !errors.Is(err, edit.ErrEditExceedsLineLimit) {
		t.Fatalf("hashline 1->51 err=%v, want ErrEditExceedsLineLimit", err)
	}
	if _, err := edit.ApplyHashline(del50Doc, "1:"+edit.Hash4("L001"), "50:"+edit.Hash4("L050"), "one", 50); err != nil {
		t.Fatalf("hashline 50->1 failed: %v", err)
	}
	if _, err := edit.ApplyHashline(del51Doc, "1:"+edit.Hash4("L001"), "51:"+edit.Hash4("L051"), "one", 50); !errors.Is(err, edit.ErrEditExceedsLineLimit) {
		t.Fatalf("hashline 51->1 err=%v, want ErrEditExceedsLineLimit", err)
	}

	// Fuzzy4Stage insertion & deletion bounds.
	if _, _, err := edit.ApplyFuzzy4Stage("L001\n", "L001", ins50, 50); err != nil {
		t.Fatalf("fuzzy 1->50 failed: %v", err)
	}
	if _, _, err := edit.ApplyFuzzy4Stage("L001\n", "L001", ins51, 50); !errors.Is(err, edit.ErrEditExceedsLineLimit) {
		t.Fatalf("fuzzy 1->51 err=%v, want ErrEditExceedsLineLimit", err)
	}
	if _, _, err := edit.ApplyFuzzy4Stage(del50Doc, strings.TrimSuffix(del50Doc, "\n"), "one", 50); err != nil {
		t.Fatalf("fuzzy 50->1 failed: %v", err)
	}
	if _, _, err := edit.ApplyFuzzy4Stage(del51Doc, strings.TrimSuffix(del51Doc, "\n"), "one", 50); !errors.Is(err, edit.ErrEditExceedsLineLimit) {
		t.Fatalf("fuzzy 51->1 err=%v, want ErrEditExceedsLineLimit", err)
	}

	// V4A insertion & deletion bounds (disk untouched on rejection).
	dir := t.TempDir()
	f1 := filepath.Join(dir, "f1.txt")
	f50 := filepath.Join(dir, "f50.txt")
	f51 := filepath.Join(dir, "f51.txt")
	if err := os.WriteFile(f1, []byte("L001\n"), 0o644); err != nil {
		t.Fatalf("write f1: %v", err)
	}
	if err := os.WriteFile(f50, []byte(del50Doc), 0o644); err != nil {
		t.Fatalf("write f50: %v", err)
	}
	if err := os.WriteFile(f51, []byte(del51Doc), 0o644); err != nil {
		t.Fatalf("write f51: %v", err)
	}
	prefix := func(lines []string, p string) string {
		out := make([]string, len(lines))
		for i, l := range lines {
			out[i] = p + l
		}
		return strings.Join(out, "\n")
	}

	pIns50 := "*** Begin Patch\n*** Update File: f1.txt\n@@\n-L001\n" + prefix(makeLines(50), "+") + "\n*** End Patch"
	if _, err := edit.ApplyV4APatch(dir, pIns50, 50, nil); err != nil {
		t.Fatalf("v4a 1->50 failed: %v", err)
	}
	pIns51 := "*** Begin Patch\n*** Update File: f1.txt\n@@\n-L001\n" + prefix(makeLines(51), "+") + "\n*** End Patch"
	if _, err := edit.ApplyV4APatch(dir, pIns51, 50, nil); !errors.Is(err, edit.ErrEditExceedsLineLimit) {
		t.Fatalf("v4a 1->51 err=%v, want ErrEditExceedsLineLimit", err)
	}
	pDel50 := "*** Begin Patch\n*** Update File: f50.txt\n@@\n" + prefix(makeLines(50), "-") + "\n+one\n*** End Patch"
	if _, err := edit.ApplyV4APatch(dir, pDel50, 50, nil); err != nil {
		t.Fatalf("v4a 50->1 failed: %v", err)
	}
	pDel51 := "*** Begin Patch\n*** Update File: f51.txt\n@@\n" + prefix(makeLines(51), "-") + "\n+one\n*** End Patch"
	if _, err := edit.ApplyV4APatch(dir, pDel51, 50, nil); !errors.Is(err, edit.ErrEditExceedsLineLimit) {
		t.Fatalf("v4a 51->1 err=%v, want ErrEditExceedsLineLimit", err)
	}
	got51, err := os.ReadFile(f51)
	if err != nil {
		t.Fatalf("read f51: %v", err)
	}
	if string(got51) != del51Doc {
		t.Fatalf("f51 mutated after ErrEditExceedsLineLimit")
	}
	assertNoTmpFiles(t, dir)
}

func TestCreateFileAndDeleteFile(t *testing.T) {
	dir := t.TempDir()
	nested := filepath.Join(dir, "a", "b", "new.txt")
	if err := edit.CreateFile(nested, "hello\nworld\n", nil); err != nil {
		t.Fatalf("CreateFile: %v", err)
	}
	got, err := os.ReadFile(nested)
	if err != nil {
		t.Fatalf("read created file: %v", err)
	}
	if string(got) != "hello\nworld\n" {
		t.Fatalf("created content=%q", got)
	}
	info, err := os.Lstat(nested)
	if err != nil {
		t.Fatalf("lstat created file: %v", err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("created perm=%o, want 644", info.Mode().Perm())
	}
	assertNoTmpFiles(t, dir)

	// Existing target must be rejected without touching the file.
	if err := edit.CreateFile(nested, "clobber", nil); !errors.Is(err, edit.ErrInvalidEdit) {
		t.Fatalf("CreateFile over existing err=%v, want ErrInvalidEdit", err)
	}
	if got, err := os.ReadFile(nested); err != nil || string(got) != "hello\nworld\n" {
		t.Fatalf("existing file clobbered: (%q, %v)", got, err)
	}

	// Invalid UTF-8 content is rejected before any filesystem mutation.
	badPath := filepath.Join(dir, "bad.txt")
	if err := edit.CreateFile(badPath, "\xff\xfe", nil); !errors.Is(err, edit.ErrInvalidEdit) {
		t.Fatalf("invalid UTF-8 err=%v, want ErrInvalidEdit", err)
	}
	if _, err := os.Lstat(badPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid UTF-8 create still wrote file: %v", err)
	}

	// Authorizer denial propagates unchanged.
	denied := errors.New("denied by policy")
	deniedPath := filepath.Join(dir, "denied.txt")
	if err := edit.CreateFile(deniedPath, "x", func(string) error { return denied }); !errors.Is(err, denied) {
		t.Fatalf("CreateFile auth err=%v, want denied", err)
	}
	if _, err := os.Lstat(deniedPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("denied create still wrote file: %v", err)
	}

	// Parent path that is a regular file fails without leaving artifacts.
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	if err := edit.CreateFile(filepath.Join(blocker, "child.txt"), "x", nil); err == nil {
		t.Fatal("CreateFile under regular file unexpectedly succeeded")
	}
	assertNoTmpFiles(t, dir)

	// DeleteFile removes an existing regular file.
	if err := edit.DeleteFile(nested, nil); err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}
	if _, err := os.Lstat(nested); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted file still present: %v", err)
	}
	// Deleting a missing path surfaces the underlying error.
	if err := edit.DeleteFile(nested, nil); err == nil {
		t.Fatal("DeleteFile on missing path unexpectedly succeeded")
	}
	// Directories are never deleted.
	if err := edit.DeleteFile(filepath.Join(dir, "a"), nil); !errors.Is(err, edit.ErrInvalidEdit) {
		t.Fatalf("DeleteFile on directory err=%v, want ErrInvalidEdit", err)
	}
	if info, err := os.Lstat(filepath.Join(dir, "a")); err != nil || !info.IsDir() {
		t.Fatalf("directory removed by DeleteFile: (%v, %v)", info, err)
	}
	// DeleteFile honors the authorizer.
	if err := edit.DeleteFile(blocker, func(string) error { return denied }); !errors.Is(err, denied) {
		t.Fatalf("DeleteFile auth err=%v, want denied", err)
	}
	if _, err := os.Lstat(blocker); err != nil {
		t.Fatalf("denied delete removed file: %v", err)
	}
}

// hunkRef renders a "<line>:<hash4>" reference for the given 1-based line text.
func hunkRef(line int, text string) string {
	return fmt.Sprintf("%d:%s", line, edit.Hash4(text))
}

// wrongHash4 returns a hash4 that is guaranteed not to match text.
func wrongHash4(text string) string {
	if edit.Hash4(text) == "0000" {
		return "ffff"
	}
	return "0000"
}

// splitReplLines mirrors the package contract for turning a replacement into lines.
func splitReplLines(s string) []string {
	if s == "" {
		return nil
	}
	norm := strings.ReplaceAll(s, "\r\n", "\n")
	norm = strings.TrimSuffix(norm, "\n")
	return strings.Split(norm, "\n")
}

func TestHashlineMultiHunkBottomUpOrderAndSequentialEquivalence(t *testing.T) {
	lines := []string{
		"L01 alpha", "L02 beta", "L03 gamma", "L04 delta", "L05 epsilon",
		"L06 zeta", "L07 eta", "L08 theta", "L09 iota", "L10 kappa",
	}
	orig := strings.Join(lines, "\n") + "\n"

	// Deliberately out of order: 9..9, 2..3, 6..7.
	hunks := []edit.HashlineHunk{
		{StartRef: hunkRef(9, lines[8]), EndRef: hunkRef(9, lines[8]), Replacement: "NINE-1\nNINE-2"},
		{StartRef: hunkRef(2, lines[1]), EndRef: hunkRef(3, lines[2]), Replacement: "TWO-THREE"},
		{StartRef: hunkRef(6, lines[5]), EndRef: hunkRef(7, lines[6]), Replacement: ""},
	}
	got, err := edit.ApplyHashlineMultiHunk(orig, hunks, 50, 0)
	if err != nil {
		t.Fatalf("ApplyHashlineMultiHunk failed: %v", err)
	}
	wantLines := []string{"L01 alpha", "TWO-THREE", "L04 delta", "L05 epsilon", "L08 theta", "NINE-1", "NINE-2", "L10 kappa"}
	want := strings.Join(wantLines, "\n") + "\n"
	if got != want {
		t.Fatalf("multi-hunk output mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	// Ascending input order must yield the identical result (order independence).
	asc := []edit.HashlineHunk{hunks[1], hunks[2], hunks[0]}
	gotAsc, err := edit.ApplyHashlineMultiHunk(orig, asc, 50, 0)
	if err != nil {
		t.Fatalf("ApplyHashlineMultiHunk ascending failed: %v", err)
	}
	if gotAsc != want {
		t.Fatalf("ascending-order output mismatch:\ngot:\n%s\nwant:\n%s", gotAsc, want)
	}

	// Sequential top-to-bottom edits with running offset must match the bottom-up result.
	cur := append([]string(nil), lines...)
	seq := orig
	off := 0
	for _, h := range asc {
		sLine, _, perr := edit.ParseHashRef(h.StartRef)
		if perr != nil {
			t.Fatalf("parse start ref: %v", perr)
		}
		eLine, _, perr := edit.ParseHashRef(h.EndRef)
		if perr != nil {
			t.Fatalf("parse end ref: %v", perr)
		}
		cs := sLine + off
		ce := eLine + off
		next, aerr := edit.ApplyHashline(seq, hunkRef(cs, cur[cs-1]), hunkRef(ce, cur[ce-1]), h.Replacement, 50)
		if aerr != nil {
			t.Fatalf("sequential ApplyHashline %d..%d failed: %v", cs, ce, aerr)
		}
		seq = next
		repl := splitReplLines(h.Replacement)
		updated := make([]string, 0, len(cur)-(ce-cs+1)+len(repl))
		updated = append(updated, cur[:cs-1]...)
		updated = append(updated, repl...)
		updated = append(updated, cur[ce:]...)
		cur = updated
		off += len(repl) - (eLine - sLine + 1)
	}
	if seq != got {
		t.Fatalf("sequential offset-adjusted result diverged:\nseq:\n%s\nmulti:\n%s", seq, got)
	}
}

func TestHashlineMultiHunkOverlapAndStaleRollbackZeroDiskWrites(t *testing.T) {
	lines := []string{"a1", "b2", "c3", "d4", "e5", "f6", "g7", "h8"}
	orig := strings.Join(lines, "\n") + "\n"
	dir := t.TempDir()
	target := filepath.Join(dir, "multi.txt")
	if err := os.WriteFile(target, []byte(orig), 0o600); err != nil {
		t.Fatalf("write multi: %v", err)
	}
	// Pin a distinctive mode so permission preservation is observable under any umask.
	if err := os.Chmod(target, 0o640); err != nil {
		t.Fatalf("chmod multi: %v", err)
	}
	hunk := func(s, e int, repl string) edit.HashlineHunk {
		return edit.HashlineHunk{
			StartRef:    hunkRef(s, lines[s-1]),
			EndRef:      hunkRef(e, lines[e-1]),
			Replacement: repl,
		}
	}

	// An empty hunk list is rejected.
	if _, err := edit.ApplyHashlineMultiHunk(orig, nil, 50, 0); !errors.Is(err, edit.ErrInvalidEdit) {
		t.Fatalf("empty hunks err=%v, want ErrInvalidEdit", err)
	}

	// Partially overlapping ranges (2..4 and 4..5) are rejected.
	overlap := []edit.HashlineHunk{hunk(2, 4, "X"), hunk(4, 5, "Y")}
	if _, err := edit.ApplyHashlineMultiHunkFile(target, overlap, 50, 0, nil); !errors.Is(err, edit.ErrInvalidEdit) {
		t.Fatalf("overlapping hunks err=%v, want ErrInvalidEdit", err)
	}
	// Duplicate identical ranges are rejected.
	dup := []edit.HashlineHunk{hunk(3, 3, "X"), hunk(3, 3, "Y")}
	if _, err := edit.ApplyHashlineMultiHunkFile(target, dup, 50, 0, nil); !errors.Is(err, edit.ErrInvalidEdit) {
		t.Fatalf("duplicate hunks err=%v, want ErrInvalidEdit", err)
	}

	// A stale second hunk must roll back the entire call.
	stale := []edit.HashlineHunk{
		hunk(1, 1, "A1-NEW"),
		{
			StartRef:    hunkRef(7, lines[6]),
			EndRef:      fmt.Sprintf("8:%s", wrongHash4(lines[7])),
			Replacement: "G7-NEW",
		},
	}
	_, err := edit.ApplyHashlineMultiHunkFile(target, stale, 50, 0, nil)
	if !errors.Is(err, edit.ErrStaleHashline) {
		t.Fatalf("stale second hunk err=%v, want ErrStaleHashline", err)
	}
	var staleErr *edit.StaleHashlineError
	if !errors.As(err, &staleErr) {
		t.Fatalf("expected *StaleHashlineError, got %T", err)
	}
	// +/-8 around 7..8 clamps to the full 8-line document.
	var ctxLines []string
	for ln := 1; ln <= len(lines); ln++ {
		ctxLines = append(ctxLines, fmt.Sprintf("%d:%s| %s", ln, edit.Hash4(lines[ln-1]), lines[ln-1]))
	}
	if staleErr.Context != strings.Join(ctxLines, "\n") {
		t.Fatalf("stale context mismatch:\ngot:\n%s\nwant:\n%s", staleErr.Context, strings.Join(ctxLines, "\n"))
	}

	// Zero bytes mutated on disk after every rejection above.
	disk, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read after rejections: %v", err)
	}
	if string(disk) != orig {
		t.Fatalf("rejected multi-hunk calls mutated the file on disk: %q", string(disk))
	}

	// Success path applies both hunks and preserves file permissions.
	updated, err := edit.ApplyHashlineMultiHunkFile(target, []edit.HashlineHunk{hunk(1, 1, "A1-NEW"), hunk(7, 8, "GH-NEW")}, 50, 0, nil)
	if err != nil {
		t.Fatalf("valid multi-hunk file edit failed: %v", err)
	}
	want := "A1-NEW\nb2\nc3\nd4\ne5\nf6\nGH-NEW\n"
	if updated != want {
		t.Fatalf("file edit mismatch:\ngot:\n%s\nwant:\n%s", updated, want)
	}
	disk, err = os.ReadFile(target)
	if err != nil {
		t.Fatalf("read after success: %v", err)
	}
	if string(disk) != want {
		t.Fatalf("disk content mismatch after success: %q", string(disk))
	}
	info, err := os.Lstat(target)
	if err != nil {
		t.Fatalf("lstat after success: %v", err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("permissions changed: got %o want 640", info.Mode().Perm())
	}
	assertNoTmpFiles(t, dir)
}

func TestHashlineMultiHunkPerHunkAndAggregateLineLimits(t *testing.T) {
	lines := []string{"r01", "r02", "r03", "r04", "r05", "r06", "r07", "r08", "r09", "r10"}
	orig := strings.Join(lines, "\n") + "\n"
	hunk := func(s, e int, repl string) edit.HashlineHunk {
		return edit.HashlineHunk{
			StartRef:    hunkRef(s, lines[s-1]),
			EndRef:      hunkRef(e, lines[e-1]),
			Replacement: repl,
		}
	}
	// Each hunk changes 2 lines, so the aggregate changed-line count is 4.
	hunks := []edit.HashlineHunk{hunk(1, 2, "A\nB"), hunk(5, 6, "C\nD")}

	if _, err := edit.ApplyHashlineMultiHunk(orig, hunks, 2, 4); err != nil {
		t.Fatalf("edit at exact per-hunk and aggregate limits failed: %v", err)
	}
	// Aggregate budget of 3 rejects the 4 changed lines.
	if _, err := edit.ApplyHashlineMultiHunk(orig, hunks, 2, 3); !errors.Is(err, edit.ErrEditExceedsLineLimit) {
		t.Fatalf("aggregate limit err=%v, want ErrEditExceedsLineLimit", err)
	}
	// Per-hunk limit is enforced independently of a generous aggregate budget.
	if _, err := edit.ApplyHashlineMultiHunk(orig, hunks, 1, 100); !errors.Is(err, edit.ErrEditExceedsLineLimit) {
		t.Fatalf("per-hunk limit err=%v, want ErrEditExceedsLineLimit", err)
	}
	// A zero aggregate limit disables the aggregate cap only.
	if _, err := edit.ApplyHashlineMultiHunk(orig, hunks, 2, 0); err != nil {
		t.Fatalf("disabled aggregate cap still rejected: %v", err)
	}
	// Aggregate counts max(deleted, inserted) per hunk, so growth is counted too.
	grow := []edit.HashlineHunk{hunk(1, 1, "A\nB\nC"), hunk(9, 9, "X\nY")}
	if _, err := edit.ApplyHashlineMultiHunk(orig, grow, 3, 4); !errors.Is(err, edit.ErrEditExceedsLineLimit) {
		t.Fatalf("aggregate growth err=%v, want ErrEditExceedsLineLimit", err)
	}
	if _, err := edit.ApplyHashlineMultiHunk(orig, grow, 3, 5); err != nil {
		t.Fatalf("aggregate growth at exact limit failed: %v", err)
	}
}

func TestHashlineAnchorRefCatchesBoilerplateBraceShift(t *testing.T) {
	// The caller read this document and targeted lines 1..3 (start "}", end "}").
	orig := "}\nbody-a\n}\n}\nbody-b\n}\n"
	// The file later swapped the two blocks, so the start and end hashes still match at
	// 1..3 while the interior line is now "body-b": a classic boilerplate "}" collision.
	shifted := "}\nbody-b\n}\n}\nbody-a\n}\n"
	if orig == shifted {
		t.Fatal("fixture documents must differ")
	}

	startRef := hunkRef(1, "}")
	endRef := hunkRef(3, "}")
	anchorRef := hunkRef(2, "body-a")

	// Without an anchor the shifted document silently accepts the edit at the wrong block.
	if _, err := edit.ApplyHashline(shifted, startRef, endRef, "REPLACED", 50); err != nil {
		t.Fatalf("unanchored edit err=%v, want nil", err)
	}

	// With an anchor the boilerplate collision is reported as a stale hashline.
	hunks := []edit.HashlineHunk{{StartRef: startRef, EndRef: endRef, Replacement: "REPLACED", AnchorRef: anchorRef}}
	_, err := edit.ApplyHashlineMultiHunk(shifted, hunks, 50, 0)
	if !errors.Is(err, edit.ErrStaleHashline) {
		t.Fatalf("anchored edit err=%v, want ErrStaleHashline", err)
	}
	var staleErr *edit.StaleHashlineError
	if !errors.As(err, &staleErr) {
		t.Fatalf("expected *StaleHashlineError, got %T", err)
	}
	if !strings.Contains(staleErr.Message, "anchor mismatch") {
		t.Fatalf("stale message %q does not mention anchor mismatch", staleErr.Message)
	}
	// +/-8 over a 6-line document yields the whole document.
	if !strings.HasPrefix(staleErr.Context, "1:") || !strings.HasSuffix(staleErr.Context, "| }") {
		t.Fatalf("stale context bounds unexpected:\n%s", staleErr.Context)
	}

	// An anchor matching the true interior succeeds and keeps the neighbouring blocks intact.
	okHunks := []edit.HashlineHunk{{StartRef: startRef, EndRef: endRef, Replacement: "REPLACED", AnchorRef: hunkRef(2, "body-b")}}
	got, err := edit.ApplyHashlineMultiHunk(shifted, okHunks, 50, 0)
	if err != nil {
		t.Fatalf("matching anchor rejected: %v", err)
	}
	if got != "REPLACED\n}\nbody-a\n}\n" {
		t.Fatalf("anchored apply mismatch: %q", got)
	}

	// An anchor outside start..end, or a malformed anchor, is an invalid edit.
	outside := []edit.HashlineHunk{{StartRef: startRef, EndRef: endRef, Replacement: "x", AnchorRef: hunkRef(4, "}")}}
	if _, err := edit.ApplyHashlineMultiHunk(shifted, outside, 50, 0); !errors.Is(err, edit.ErrInvalidEdit) {
		t.Fatalf("anchor outside range err=%v, want ErrInvalidEdit", err)
	}
	malformed := []edit.HashlineHunk{{StartRef: startRef, EndRef: endRef, Replacement: "x", AnchorRef: "2:zz"}}
	if _, err := edit.ApplyHashlineMultiHunk(shifted, malformed, 50, 0); !errors.Is(err, edit.ErrInvalidEdit) {
		t.Fatalf("malformed anchor err=%v, want ErrInvalidEdit", err)
	}
}

func TestFormatHashlinesRangeAndFormatRawRange(t *testing.T) {
	var lines []string
	for i := 1; i <= 10; i++ {
		lines = append(lines, fmt.Sprintf("row-%02d", i))
	}
	doc := strings.Join(lines, "\n") + "\n"

	// A mid-document slice keeps authoritative global 1-based line numbers and has no
	// trailing newline because it does not reach the final line.
	got, err := edit.FormatHashlinesRange(doc, 4, 7)
	if err != nil {
		t.Fatalf("FormatHashlinesRange 4..7 failed: %v", err)
	}
	want := strings.Join([]string{
		fmt.Sprintf("4:%s| row-04", edit.Hash4("row-04")),
		fmt.Sprintf("5:%s| row-05", edit.Hash4("row-05")),
		fmt.Sprintf("6:%s| row-06", edit.Hash4("row-06")),
		fmt.Sprintf("7:%s| row-07", edit.Hash4("row-07")),
	}, "\n")
	if got != want {
		t.Fatalf("range hashline mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
	if strings.HasSuffix(got, "\n") {
		t.Fatalf("mid-document range unexpectedly kept a trailing newline: %q", got)
	}

	// A full-range request must equal FormatHashlines byte for byte.
	full, err := edit.FormatHashlinesRange(doc, 1, len(lines))
	if err != nil {
		t.Fatalf("FormatHashlinesRange 1..10 failed: %v", err)
	}
	if full != edit.FormatHashlines(doc) {
		t.Fatalf("full range mismatch:\ngot:\n%s\nwant:\n%s", full, edit.FormatHashlines(doc))
	}

	// endLine is clamped to the document length and keeps the trailing newline.
	clamped, err := edit.FormatHashlinesRange(doc, 8, 99)
	if err != nil {
		t.Fatalf("FormatHashlinesRange 8..99 failed: %v", err)
	}
	wantClamped := fmt.Sprintf("8:%s| row-08\n9:%s| row-09\n10:%s| row-10\n",
		edit.Hash4("row-08"), edit.Hash4("row-09"), edit.Hash4("row-10"))
	if clamped != wantClamped {
		t.Fatalf("clamped range mismatch:\ngot:\n%q\nwant:\n%q", clamped, wantClamped)
	}

	// CRLF documents keep their own line ending.
	crlf := "a\r\nb\r\n"
	crlfGot, err := edit.FormatHashlinesRange(crlf, 1, 2)
	if err != nil {
		t.Fatalf("FormatHashlinesRange CRLF failed: %v", err)
	}
	if crlfGot != edit.FormatHashlines(crlf) {
		t.Fatalf("CRLF range mismatch: got %q want %q", crlfGot, edit.FormatHashlines(crlf))
	}

	// Invalid bounds are rejected.
	for _, tc := range []struct {
		name       string
		content    string
		start, end int
	}{
		{"zero start", doc, 0, 3},
		{"start past end of doc", doc, 11, 12},
		{"end before start", doc, 5, 4},
		{"empty document", "", 1, 1},
		{"invalid UTF-8", "a\xff\n", 1, 1},
	} {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			if _, err := edit.FormatHashlinesRange(tc.content, tc.start, tc.end); !errors.Is(err, edit.ErrInvalidEdit) {
				t.Fatalf("FormatHashlinesRange err=%v, want ErrInvalidEdit", err)
			}
			if _, err := edit.FormatRawRange(tc.content, tc.start, tc.end); !errors.Is(err, edit.ErrInvalidEdit) {
				t.Fatalf("FormatRawRange err=%v, want ErrInvalidEdit", err)
			}
		})
	}

	// Raw ranges round-trip the whole document and slice by line.
	rawFull, err := edit.FormatRawRange(doc, 1, len(lines))
	if err != nil {
		t.Fatalf("FormatRawRange 1..10 failed: %v", err)
	}
	if rawFull != doc {
		t.Fatalf("raw full range mismatch:\ngot:\n%q\nwant:\n%q", rawFull, doc)
	}
	rawMid, err := edit.FormatRawRange(doc, 3, 5)
	if err != nil {
		t.Fatalf("FormatRawRange 3..5 failed: %v", err)
	}
	if rawMid != "row-03\nrow-04\nrow-05" {
		t.Fatalf("raw mid range = %q", rawMid)
	}
	rawCRLF, err := edit.FormatRawRange(crlf, 2, 2)
	if err != nil {
		t.Fatalf("FormatRawRange CRLF failed: %v", err)
	}
	if rawCRLF != "b\r\n" {
		t.Fatalf("raw CRLF range = %q, want %q", rawCRLF, "b\r\n")
	}
}

func TestHashlineStrategyEditsSchemaAndApply(t *testing.T) {
	strat, ok := edit.LookupStrategy(edit.ModeHashline)
	if !ok {
		t.Fatal("hashline strategy is not registered")
	}
	props, ok := strat.InputSchema()["properties"].(map[string]any)
	if !ok {
		t.Fatal("hashline InputSchema has no properties map")
	}
	if _, ok := props["anchor_ref"]; !ok {
		t.Fatal("hashline InputSchema missing anchor_ref")
	}
	editsProp, ok := props["edits"].(map[string]any)
	if !ok {
		t.Fatal("hashline InputSchema missing edits array")
	}
	if editsProp["type"] != "array" {
		t.Fatalf("edits schema type = %v, want array", editsProp["type"])
	}
	items, ok := editsProp["items"].(map[string]any)
	if !ok {
		t.Fatal("edits schema missing items")
	}
	itemProps, ok := items["properties"].(map[string]any)
	if !ok {
		t.Fatal("edits items schema missing properties")
	}
	for _, key := range []string{"start_ref", "end_ref", "replacement", "anchor_ref"} {
		if _, ok := itemProps[key]; !ok {
			t.Fatalf("edits item schema missing %q", key)
		}
	}

	dir := t.TempDir()
	target := filepath.Join(dir, "strat.txt")
	lines := []string{"s1", "s2", "s3", "s4", "s5", "s6"}
	orig := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(target, []byte(orig), 0o644); err != nil {
		t.Fatalf("write strat: %v", err)
	}

	req := edit.EditRequest{
		ResolvedPath: target,
		DisplayPath:  "strat.txt",
		Edits: []edit.HashlineHunk{
			{StartRef: hunkRef(5, lines[4]), EndRef: hunkRef(6, lines[5]), Replacement: "S5-S6"},
			{StartRef: hunkRef(1, lines[0]), EndRef: hunkRef(2, lines[1]), Replacement: "S1-S2"},
		},
		MaxSingleEditLines:    50,
		MaxAggregateEditLines: 4,
	}
	res, err := strat.Apply(req)
	if err != nil {
		t.Fatalf("strategy multi-hunk apply failed: %v", err)
	}
	if res.Summary != "edited strat.txt (hashline 2 hunks)" {
		t.Fatalf("summary = %q", res.Summary)
	}
	if len(res.TouchedPaths) != 1 || res.TouchedPaths[0] != "strat.txt" {
		t.Fatalf("touched paths = %v", res.TouchedPaths)
	}
	disk, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read strat: %v", err)
	}
	if string(disk) != "S1-S2\ns3\ns4\nS5-S6\n" {
		t.Fatalf("strategy multi-hunk result = %q", string(disk))
	}

	// Aggregate budget is enforced through the strategy as well.
	if err := os.WriteFile(target, []byte(orig), 0o644); err != nil {
		t.Fatalf("rewrite strat for aggregate limit: %v", err)
	}
	req.MaxAggregateEditLines = 3
	if _, err := strat.Apply(req); !errors.Is(err, edit.ErrEditExceedsLineLimit) {
		t.Fatalf("strategy aggregate limit err=%v, want ErrEditExceedsLineLimit", err)
	}

	// Single-hunk start_ref/end_ref/replacement stays fully backward compatible.
	if err := os.WriteFile(target, []byte(orig), 0o644); err != nil {
		t.Fatalf("rewrite strat: %v", err)
	}
	single := edit.EditRequest{
		ResolvedPath:       target,
		DisplayPath:        "strat.txt",
		StartRef:           hunkRef(3, lines[2]),
		EndRef:             hunkRef(3, lines[2]),
		AnchorRef:          hunkRef(3, lines[2]),
		Replacement:        "S3-NEW",
		MaxSingleEditLines: 50,
	}
	res, err = strat.Apply(single)
	if err != nil {
		t.Fatalf("strategy single-hunk apply failed: %v", err)
	}
	if res.Summary != fmt.Sprintf("edited strat.txt (hashline %s..%s)", single.StartRef, single.EndRef) {
		t.Fatalf("single summary = %q", res.Summary)
	}
	disk, err = os.ReadFile(target)
	if err != nil {
		t.Fatalf("read strat after single: %v", err)
	}
	if string(disk) != "s1\ns2\nS3-NEW\ns4\ns5\ns6\n" {
		t.Fatalf("strategy single-hunk result = %q", string(disk))
	}

	// A stale anchor through the strategy leaves the file untouched.
	stale := edit.EditRequest{
		ResolvedPath:       target,
		DisplayPath:        "strat.txt",
		StartRef:           hunkRef(1, lines[0]),
		EndRef:             hunkRef(2, lines[1]),
		AnchorRef:          hunkRef(1, "not-s1"),
		Replacement:        "NOPE",
		MaxSingleEditLines: 50,
	}
	if _, err := strat.Apply(stale); !errors.Is(err, edit.ErrStaleHashline) {
		t.Fatalf("strategy stale anchor err=%v, want ErrStaleHashline", err)
	}
	disk, err = os.ReadFile(target)
	if err != nil {
		t.Fatalf("read strat after stale: %v", err)
	}
	if string(disk) != "s1\ns2\nS3-NEW\ns4\ns5\ns6\n" {
		t.Fatalf("stale strategy apply mutated the file: %q", string(disk))
	}

	// Missing refs are still rejected.
	if _, err := strat.Apply(edit.EditRequest{ResolvedPath: target, DisplayPath: "strat.txt"}); !errors.Is(err, edit.ErrInvalidEdit) {
		t.Fatalf("empty refs err=%v, want ErrInvalidEdit", err)
	}
	assertNoTmpFiles(t, dir)
}
