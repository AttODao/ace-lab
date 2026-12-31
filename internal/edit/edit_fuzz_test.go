package edit_test

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/edit"
)

// Independent hash4 computation for Oracle F5 (does not call edit.Hash4).
func refHash4(line string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(line)))
	return fmt.Sprintf("%04x", binary.BigEndian.Uint16(sum[:2]))
}

// Independent line-slice reference splitter for Oracle F5 (does not call internal/edit helpers).
func refSplitDoc(s string) (lines []string, eol string, trailing bool) {
	if s == "" {
		return nil, "\n", false
	}
	eol = "\n"
	if idx := strings.IndexByte(s, '\n'); idx > 0 && s[idx-1] == '\r' {
		eol = "\r\n"
	}
	trailing = strings.HasSuffix(s, "\n")
	norm := strings.ReplaceAll(s, "\r\n", "\n")
	if trailing {
		norm = strings.TrimSuffix(norm, "\n")
	}
	return strings.Split(norm, "\n"), eol, trailing
}

func refJoinDoc(lines []string, eol string, trailing bool) string {
	if len(lines) == 0 {
		return ""
	}
	res := strings.Join(lines, eol)
	if trailing {
		res += eol
	}
	return res
}

func refSplitRepl(s string) []string {
	if s == "" {
		return nil
	}
	norm := strings.ReplaceAll(s, "\r\n", "\n")
	norm = strings.TrimSuffix(norm, "\n")
	return strings.Split(norm, "\n")
}

// FuzzHashlineEdit implements independent Oracle F5.
func FuzzHashlineEdit(f *testing.F) {
	f.Add("alpha\nbeta\ngamma\n", 1, 2, "NEW1\nNEW2")
	f.Add("alpha\r\nbeta\r\ngamma\r\n", 2, 2, "日本語\n🚀")
	f.Add("single-no-nl", 1, 1, "replaced")
	f.Add("alpha\nbeta", 2, 2, "\n")
	f.Add("alpha\nbeta", 2, 2, "BETA\n\n")
	f.Add("alpha\nbeta\n", 2, 2, "\n")
	f.Add("", 1, 1, "x")
	f.Add("a\nb\nc", 3, 1, "bad-range")
	f.Add("\n\n0", 59, -98, "")

	const maxLines = 10
	f.Fuzz(func(t *testing.T, content string, startIdx, endIdx int, replacement string) {
		if !utf8.ValidString(content) || !utf8.ValidString(replacement) {
			if _, err := edit.ApplyHashline(content, "1:0000", "1:0000", replacement, maxLines); err == nil {
				t.Fatalf("invalid UTF-8 unexpectedly succeeded")
			}
			return
		}
		refLines, refEOL, refTrail := refSplitDoc(content)

		// Exercise invalid/corrupted refs (must always fail).
		if _, err := edit.ApplyHashline(content, "0:0000", "1:0000", replacement, maxLines); err == nil {
			t.Fatalf("0:0000 ref unexpectedly succeeded")
		}
		if len(refLines) > 0 {
			badHash := "0000"
			if refHash4(refLines[0]) == badHash {
				badHash = "ffff"
			}
			staleRef := fmt.Sprintf("1:%s", badHash)
			if _, err := edit.ApplyHashline(content, staleRef, staleRef, replacement, maxLines); !errors.Is(err, edit.ErrStaleHashline) {
				t.Fatalf("stale ref %s err=%v, want ErrStaleHashline", staleRef, err)
			}
		}

		// Compute valid 1-based range from fuzz ints.
		if len(refLines) == 0 {
			if _, err := edit.ApplyHashline(content, "1:e3b0", "1:e3b0", replacement, maxLines); err == nil {
				t.Fatalf("empty document unexpectedly accepted hashline edit")
			}
			return
		}
		s := (absMod(startIdx, len(refLines))) + 1
		e := (absMod(endIdx, len(refLines))) + 1
		startRef := fmt.Sprintf("%d:%s", s, refHash4(refLines[s-1]))
		endRef := fmt.Sprintf("%d:%s", e, refHash4(refLines[e-1]))

		origCopy := strings.Clone(content)
		got, err := edit.ApplyHashline(content, startRef, endRef, replacement, maxLines)
		if content != origCopy {
			t.Fatalf("input string mutated")
		}
		replLines := refSplitRepl(replacement)
		if e < s {
			if err == nil {
				t.Fatalf("expected error for end %d < start %d", e, s)
			}
			return
		}
		delCount := e - s + 1
		insCount := len(replLines)
		if max(delCount, insCount) > maxLines {
			if !errors.Is(err, edit.ErrEditExceedsLineLimit) {
				t.Fatalf("expected ErrEditExceedsLineLimit for del=%d ins=%d, got %v", delCount, insCount, err)
			}
			return
		}

		var wantLines []string
		wantLines = append(wantLines, refLines[:s-1]...)
		wantLines = append(wantLines, replLines...)
		wantLines = append(wantLines, refLines[e:]...)
		if !refTrail && len(wantLines) > 0 && wantLines[len(wantLines)-1] == "" {
			if !errors.Is(err, edit.ErrInvalidEdit) {
				t.Fatalf("expected ErrInvalidEdit for trailing blank line without trailing newline, got (%q, %v)", got, err)
			}
			return
		}
		if err != nil {
			t.Fatalf("unexpected error on valid hashline edit: %v", err)
		}
		want := refJoinDoc(wantLines, refEOL, refTrail)
		if got != want {
			t.Fatalf("output mismatch vs independent oracle:\ngot:  %q\nwant: %q", got, want)
		}
		if len(wantLines) > 0 {
			wantSeps := len(wantLines) - 1
			if refTrail {
				wantSeps++
			}
			if gotSeps := strings.Count(got, refEOL); gotSeps != wantSeps {
				t.Fatalf("line ending count mismatch: got %d want %d (got=%q eol=%q trail=%v)", gotSeps, wantSeps, got, refEOL, refTrail)
			}
			if refTrail && !strings.HasSuffix(got, refEOL) {
				t.Fatalf("trailing newline lost: got=%q eol=%q", got, refEOL)
			}
			if !refTrail && strings.HasSuffix(got, "\n") {
				t.Fatalf("trailing newline added: got=%q", got)
			}
			if refEOL == "\r\n" && strings.Contains(strings.ReplaceAll(got, "\r\n", ""), "\n") {
				t.Fatalf("CRLF corrupted into bare LF: %q", got)
			}
		}
	})
}

// FuzzHashlineMultiHunkEdit implements independent Oracle F5 for atomic bottom-up
// multi-hunk hashline edits: bottom-up application must equal sequential top-to-bottom
// offset-adjusted edits, overlapping hunks must be rejected, and a stale hash must leave
// zero bytes mutated on disk.
func FuzzHashlineMultiHunkEdit(f *testing.F) {
	f.Add("a\nb\nc\nd\ne\nf\n", 2, 0, 1, 2, "A1\nA2", "B1")
	f.Add("a\r\nb\r\nc\r\nd\r\n", 1, 1, 0, 0, "X", "Y\nZ")
	f.Add("a\nb", 0, 0, 0, 0, "", "")
	f.Add("only", 0, 0, 0, 0, "x", "y")
	f.Add("a\nb\nc", 5, 3, 7, 1, "p\nq", "")
	f.Add("", 0, 0, 0, 0, "x", "y")
	f.Add("a\nb\nc\nd", 1, 2, 1, 1, "line", "trail\n\n")

	const maxSingle = 6
	const maxAggregate = 8

	type rangeSpec struct {
		s, e int
		repl string
	}

	f.Fuzz(func(t *testing.T, content string, splitSeed, aSeed, bSeed, cSeed int, repl1, repl2 string) {
		if !utf8.ValidString(content) || !utf8.ValidString(repl1) || !utf8.ValidString(repl2) {
			bad := []edit.HashlineHunk{{StartRef: "1:0000", EndRef: "1:0000", Replacement: repl1}}
			if _, err := edit.ApplyHashlineMultiHunk(content, bad, maxSingle, maxAggregate); err == nil {
				t.Fatal("invalid UTF-8 multi-hunk unexpectedly succeeded")
			}
			return
		}
		refLines, refEOL, refTrail := refSplitDoc(content)
		n := len(refLines)
		if n == 0 {
			empty := []edit.HashlineHunk{{StartRef: "1:e3b0", EndRef: "1:e3b0", Replacement: repl1}}
			if _, err := edit.ApplyHashlineMultiHunk(content, empty, maxSingle, maxAggregate); err == nil {
				t.Fatal("empty document unexpectedly accepted a multi-hunk edit")
			}
			return
		}

		// Derive two guaranteed-disjoint ranges split at p (1..n-1).
		var specs []rangeSpec
		if n == 1 {
			specs = []rangeSpec{{1, 1, repl1}}
		} else {
			p := 1 + absMod(splitSeed, n-1)
			s1 := 1 + absMod(aSeed, p)
			e1 := s1 + absMod(bSeed, p-s1+1)
			s2 := p + 1 + absMod(cSeed, n-p)
			e2 := s2 + absMod(aSeed, n-s2+1)
			specs = []rangeSpec{{s1, e1, repl1}, {s2, e2, repl2}}
		}

		// Independent expected output plus the per-hunk and aggregate limit verdicts.
		hunks := make([]edit.HashlineHunk, 0, len(specs))
		wantLines := make([]string, 0, n)
		aggregate := 0
		limitErr := false
		prevEnd := 0
		for _, sp := range specs {
			hunks = append(hunks, edit.HashlineHunk{
				StartRef:    fmt.Sprintf("%d:%s", sp.s, refHash4(refLines[sp.s-1])),
				EndRef:      fmt.Sprintf("%d:%s", sp.e, refHash4(refLines[sp.e-1])),
				Replacement: sp.repl,
			})
			replLines := refSplitRepl(sp.repl)
			wantLines = append(wantLines, refLines[prevEnd:sp.s-1]...)
			wantLines = append(wantLines, replLines...)
			prevEnd = sp.e
			changed := max(sp.e-sp.s+1, len(replLines))
			if changed > maxSingle {
				limitErr = true
			}
			aggregate += changed
		}
		wantLines = append(wantLines, refLines[prevEnd:]...)
		if aggregate > maxAggregate {
			limitErr = true
		}

		origCopy := strings.Clone(content)
		got, err := edit.ApplyHashlineMultiHunk(content, hunks, maxSingle, maxAggregate)
		if content != origCopy {
			t.Fatal("input string mutated")
		}
		if limitErr {
			if !errors.Is(err, edit.ErrEditExceedsLineLimit) {
				t.Fatalf("expected ErrEditExceedsLineLimit for aggregate=%d, got (%q, %v)", aggregate, got, err)
			}
			if got != "" {
				t.Fatalf("rejected multi-hunk returned content %q", got)
			}
			return
		}
		if !refTrail && len(wantLines) > 0 && wantLines[len(wantLines)-1] == "" {
			if !errors.Is(err, edit.ErrInvalidEdit) {
				t.Fatalf("expected ErrInvalidEdit for trailing blank line without trailing newline, got (%q, %v)", got, err)
			}
			return
		}
		if err != nil {
			t.Fatalf("unexpected error on valid multi-hunk edit: %v", err)
		}
		want := refJoinDoc(wantLines, refEOL, refTrail)
		if got != want {
			t.Fatalf("multi-hunk output mismatch vs independent oracle:\ngot:  %q\nwant: %q", got, want)
		}

		// Bottom-up application must equal sequential top-to-bottom offset-adjusted edits.
		seq := content
		cur := append([]string(nil), refLines...)
		off := 0
		for _, sp := range specs {
			cs := sp.s + off
			ce := sp.e + off
			next, aerr := edit.ApplyHashline(seq,
				fmt.Sprintf("%d:%s", cs, refHash4(cur[cs-1])),
				fmt.Sprintf("%d:%s", ce, refHash4(cur[ce-1])),
				sp.repl, maxSingle)
			if aerr != nil {
				t.Fatalf("sequential apply %d..%d failed: %v", cs, ce, aerr)
			}
			seq = next
			replLines := refSplitRepl(sp.repl)
			updated := make([]string, 0, len(cur)-(ce-cs+1)+len(replLines))
			updated = append(updated, cur[:cs-1]...)
			updated = append(updated, replLines...)
			updated = append(updated, cur[ce:]...)
			cur = updated
			off += len(replLines) - (sp.e - sp.s + 1)
		}
		if seq != got {
			t.Fatalf("bottom-up multi-hunk diverged from sequential offset-adjusted edits:\nseq:   %q\nmulti: %q", seq, got)
		}

		// A hunk that re-uses the previous hunk's end line must always be rejected as overlapping.
		first := specs[0]
		overlap := []edit.HashlineHunk{
			{StartRef: fmt.Sprintf("%d:%s", first.s, refHash4(refLines[first.s-1])), EndRef: fmt.Sprintf("%d:%s", first.e, refHash4(refLines[first.e-1])), Replacement: "OV1"},
			{StartRef: fmt.Sprintf("%d:%s", first.e, refHash4(refLines[first.e-1])), EndRef: fmt.Sprintf("%d:%s", first.e, refHash4(refLines[first.e-1])), Replacement: "OV2"},
		}
		if _, oerr := edit.ApplyHashlineMultiHunk(content, overlap, maxSingle, maxAggregate); !errors.Is(oerr, edit.ErrInvalidEdit) {
			t.Fatalf("overlapping hunks err=%v, want ErrInvalidEdit", oerr)
		}

		// Corrupting the last hunk's end hash must fail with ErrStaleHashline, expose the
		// +/-8 context window, and leave zero bytes mutated on disk.
		lastSpec := specs[len(specs)-1]
		badHash := "0000"
		if refHash4(refLines[lastSpec.e-1]) == badHash {
			badHash = "ffff"
		}
		stale := append([]edit.HashlineHunk(nil), hunks...)
		stale[len(stale)-1] = edit.HashlineHunk{
			StartRef:    stale[len(stale)-1].StartRef,
			EndRef:      fmt.Sprintf("%d:%s", lastSpec.e, badHash),
			Replacement: stale[len(stale)-1].Replacement,
		}
		dir := t.TempDir()
		path := filepath.Join(dir, "fuzz-multi.txt")
		if werr := os.WriteFile(path, []byte(content), 0o600); werr != nil {
			t.Fatalf("write fuzz file: %v", werr)
		}
		if _, serr := edit.ApplyHashlineMultiHunkFile(path, stale, maxSingle, maxAggregate, nil); !errors.Is(serr, edit.ErrStaleHashline) {
			t.Fatalf("stale multi-hunk err=%v, want ErrStaleHashline", serr)
		} else {
			var staleErr *edit.StaleHashlineError
			if !errors.As(serr, &staleErr) {
				t.Fatalf("expected *StaleHashlineError, got %T", serr)
			}
			var ctxLines []string
			for ln := max(1, lastSpec.s-8); ln <= min(n, lastSpec.e+8); ln++ {
				ctxLines = append(ctxLines, fmt.Sprintf("%d:%s| %s", ln, refHash4(refLines[ln-1]), refLines[ln-1]))
			}
			if staleErr.Context != strings.Join(ctxLines, "\n") {
				t.Fatalf("stale context mismatch:\ngot:\n%s\nwant:\n%s", staleErr.Context, strings.Join(ctxLines, "\n"))
			}
		}
		disk, rerr := os.ReadFile(path)
		if rerr != nil {
			t.Fatalf("read fuzz file: %v", rerr)
		}
		if string(disk) != content {
			t.Fatalf("stale multi-hunk mutated disk:\ngot:  %q\nwant: %q", string(disk), content)
		}
		assertNoTmpFiles(t, dir)
	})
}

func absMod(v, n int) int {
	if v < 0 {
		v = -v
	}
	if v < 0 { // math.MinInt guard
		return 0
	}
	return v % n
}

// FuzzFuzzy4StageEdit implements independent 3-part Oracle F6.
func FuzzFuzzy4StageEdit(f *testing.F) {
	f.Add("alpha\nbeta\ngamma\n", "beta", "BETA")
	f.Add("func x() {\n  return 1\n}\n", "return 1", "return 2")
	f.Add("a\n設定項目: 充電上限スライダを80%に制限する\nb\n", "a\n設定項目: 充電上限スライダーを80%に制限する\nb", "a\nUPDATED\nb")
	f.Add("dup\ndup\n", "dup", "x")
	f.Add("one line\n", "", "y")
	f.Add("0", "0\n0", "0")
	f.Add("0\n", "\n", "x")
	f.Add(" \n", "\n", "x")
	f.Add(" \n\n", "\n ", "x")
	f.Add("\r", "\n", "x")

	const maxLines = 12
	f.Fuzz(func(t *testing.T, doc, oldText, newText string) {
		origDoc := strings.Clone(doc)

		// Part 1: Ambiguity invariant — duplicated doc must never return err == nil for any line block from doc.
		oldLines := refSplitRepl(oldText)
		newLines := refSplitRepl(newText)
		docLines, _, _ := refSplitDoc(doc)
		makeDupDoc := func(s string) string {
			if strings.HasSuffix(s, "\n") {
				return s + s
			}
			return s + "\n" + s
		}
		// Joining a trailing bare '\r' with '\n' collapses into CRLF ("\r\n"), mutating the first copy.
		canDup := doc != "" && !strings.HasSuffix(doc, "\r") && utf8.ValidString(doc) && utf8.ValidString(oldText) && utf8.ValidString(newText)
		if canDup && len(oldLines) > 0 && containsLineSubslice(docLines, oldLines) {
			dupDoc := makeDupDoc(doc)
			if _, _, derr := edit.ApplyFuzzy4Stage(dupDoc, oldText, newText, maxLines); derr == nil {
				t.Fatalf("ambiguity invariant violated: duplicated doc accepted oldText=%q from doc=%q", oldText, doc)
			}
		}

		// Part 2 & 3: Error immutability + output validity/content/line-limit check.
		got, _, err := edit.ApplyFuzzy4Stage(doc, oldText, newText, maxLines)
		if doc != origDoc {
			t.Fatalf("input mutated")
		}
		if err != nil {
			if got != "" {
				t.Fatalf("expected empty output on error %v, got %q", err, got)
			}
			return
		}
		if !utf8.ValidString(got) {
			t.Fatalf("output is not valid UTF-8")
		}
		if max(len(oldLines), len(newLines)) > maxLines {
			t.Fatalf("exceeded maxLines=%d (del=%d ins=%d) yet err==nil", maxLines, len(oldLines), len(newLines))
		}
		for _, nl := range newLines {
			tr := strings.TrimSpace(nl)
			if tr != "" && !strings.Contains(got, tr) {
				t.Fatalf("output missing trimmed newText line %q:\ngot: %q", tr, got)
			}
		}
		// Part 1b: Whenever oldText matched doc (any stage 1..4), duplicating doc separated by a
		// non-matching seam line (preventing cyclic-rotation exact matches across the boundary) must
		// never return err == nil.
		if canDup {
			seam := "__ACE_FUZZ_SEAM__"
			for strings.Contains(doc, seam) || strings.Contains(oldText, seam) {
				seam += "X"
			}
			var sepDup string
			if strings.HasSuffix(doc, "\n") {
				sepDup = doc + seam + "\n" + doc
			} else {
				sepDup = doc + "\n" + seam + "\n" + doc
			}
			if _, _, derr := edit.ApplyFuzzy4Stage(sepDup, oldText, newText, maxLines); derr == nil {
				t.Fatalf("ambiguity invariant violated after match: duplicated doc accepted oldText=%q from doc=%q", oldText, doc)
			}
		}
	})
}

func containsLineSubslice(doc, needle []string) bool {
	if len(needle) == 0 || len(needle) > len(doc) {
		return false
	}
	for i := 0; i <= len(doc)-len(needle); i++ {
		ok := true
		for k := range needle {
			if doc[i+k] != needle[k] {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

type fileSnap struct {
	sha256 string
	mode   fs.FileMode
}

func snapshotTree(t *testing.T, root string) map[string]fileSnap {
	t.Helper()
	snap := make(map[string]fileSnap)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		if rel == "." {
			return nil
		}
		info, lerr := os.Lstat(path)
		if lerr != nil {
			return lerr
		}
		key := filepath.ToSlash(rel)
		if info.Mode()&os.ModeSymlink != 0 {
			target, terr := os.Readlink(path)
			if terr != nil {
				return terr
			}
			sum := sha256.Sum256([]byte(target))
			snap[key] = fileSnap{sha256: "symlink:" + hex.EncodeToString(sum[:]), mode: info.Mode()}
			return nil
		}
		if info.IsDir() {
			snap[key] = fileSnap{sha256: "dir", mode: info.Mode()}
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		sum := sha256.Sum256(data)
		snap[key] = fileSnap{sha256: hex.EncodeToString(sum[:]), mode: info.Mode()}
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", root, err)
	}
	return snap
}

func equalSnap(a, b map[string]fileSnap) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		if vb, ok := b[k]; !ok || va != vb {
			return false
		}
	}
	return true
}

// FuzzV4APatch implements independent directory-tree snapshot Oracle F7.
func FuzzV4APatch(f *testing.F) {
	f.Add("*** Begin Patch\n*** Update File: a.txt\n@@\n-line1\n+LINE1\n*** Add File: sub/new.txt\n+hi\n*** End Patch")
	f.Add("*** Begin Patch\n*** Update File: a.txt\n@@\n-line1\n+LINE1\n*** Update File: b.txt\n@@\n-missing\n+x\n*** End Patch")
	f.Add("*** Begin Patch\n*** Update File: ../outside.txt\n@@\n-SECRET\n+PWN\n*** End Patch")
	f.Add("*** Begin Patch\n*** Update File: link/secret.txt\n@@\n-SECRET\n+PWN\n*** End Patch")
	f.Add("*** Begin Patch\n*** Delete File: a.txt\n*** End Patch")
	f.Add("garbage")

	base := f.TempDir()
	f.Fuzz(func(t *testing.T, patch string) {
		runDir, err := os.MkdirTemp(base, "run-*")
		if err != nil {
			t.Fatalf("mkdtemp: %v", err)
		}
		defer func() {
			if rerr := os.RemoveAll(runDir); rerr != nil {
				t.Errorf("remove runDir: %v", rerr)
			}
		}()

		wt := filepath.Join(runDir, "wt")
		outside := filepath.Join(runDir, "outside")
		if err := os.MkdirAll(wt, 0o755); err != nil {
			t.Fatalf("mkdir wt: %v", err)
		}
		if err := os.MkdirAll(outside, 0o755); err != nil {
			t.Fatalf("mkdir outside: %v", err)
		}
		if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte("line1\nline2\n"), 0o644); err != nil {
			t.Fatalf("write a.txt: %v", err)
		}
		if err := os.WriteFile(filepath.Join(wt, "b.txt"), []byte("alpha\nbeta\n"), 0o644); err != nil {
			t.Fatalf("write b.txt: %v", err)
		}
		if err := os.WriteFile(filepath.Join(outside, "outside.txt"), []byte("SECRET\n"), 0o644); err != nil {
			t.Fatalf("write outside: %v", err)
		}
		if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("SECRET\n"), 0o644); err != nil {
			t.Fatalf("write outside secret: %v", err)
		}
		if err := os.Symlink(outside, filepath.Join(wt, "link")); err != nil {
			t.Fatalf("symlink: %v", err)
		}

		preWT := snapshotTree(t, wt)
		preOut := snapshotTree(t, outside)

		_, applyErr := edit.ApplyV4APatch(wt, patch, 20, nil)

		postWT := snapshotTree(t, wt)
		postOut := snapshotTree(t, outside)

		if !equalSnap(preOut, postOut) {
			t.Fatalf("write escaped worktree! patch=%q", patch)
		}
		for k := range postWT {
			if strings.Contains(k, ".ace-edit-") && strings.Contains(k, ".tmp") {
				t.Fatalf("leftover temp file %q after patch=%q", k, patch)
			}
		}
		if applyErr != nil && !equalSnap(preWT, postWT) {
			t.Fatalf("worktree mutated on failed patch (err=%v): pre=%v post=%v", applyErr, preWT, postWT)
		}
	})
}
