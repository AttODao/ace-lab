package knowledge_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/knowledge"
)

func initTestRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(root, "run"))

	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	run("init")
	run("config", "user.name", "Test User")
	run("config", "user.email", "test@example.local")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# demo\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	run("add", "README.md")
	run("commit", "-m", "init")
	return repo
}

func makeNLines(n int) string {
	lines := make([]string, n)
	for i := range n {
		lines[i] = fmt.Sprintf("line %d", i+1)
	}
	return strings.Join(lines, "\n") + "\n"
}

func TestKnowledgeBudgetsLayerCVendorReferences7DayUndoConflictAndEphemeralTrial(t *testing.T) {
	kdir := t.TempDir()
	for _, d := range []string{
		filepath.Join(kdir, "rules"),
		filepath.Join(kdir, "skills", "good-skill", "references"),
		filepath.Join(kdir, "skills", "legacy-skill"),
		filepath.Join(kdir, "vendor-skills", "ext-pack"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	opts := knowledge.LinterOptions{
		StaleTerms: []string{"deprecated_legacy_api"},
		GrandfatheredSkills: map[string]int{
			"legacy-skill": 180,
		},
	}

	// Clean baseline: OWNER_PROFILE 800 tokens, rule 60 lines, skill 150 lines,
	// grandfathered 180 lines, vendor-skills 320 lines at 0444.
	if err := os.WriteFile(filepath.Join(kdir, "OWNER_PROFILE.md"), []byte(strings.Repeat("a", 3200)), 0o644); err != nil {
		t.Fatalf("write owner profile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(kdir, "rules", "r1.md"), []byte(makeNLines(60)), 0o644); err != nil {
		t.Fatalf("write rule: %v", err)
	}
	if err := os.WriteFile(filepath.Join(kdir, "skills", "good-skill", "SKILL.md"), []byte(makeNLines(150)), 0o644); err != nil {
		t.Fatalf("write good skill: %v", err)
	}
	if err := os.WriteFile(filepath.Join(kdir, "skills", "legacy-skill", "SKILL.md"), []byte(makeNLines(180)), 0o644); err != nil {
		t.Fatalf("write legacy skill: %v", err)
	}
	vendorMD := filepath.Join(kdir, "vendor-skills", "ext-pack", "SKILL.md")
	if err := os.WriteFile(vendorMD, []byte(makeNLines(320)), 0o444); err != nil {
		t.Fatalf("write vendor skill: %v", err)
	}
	if err := os.Chmod(vendorMD, 0o444); err != nil {
		t.Fatalf("chmod vendor skill: %v", err)
	}

	rep, err := knowledge.LintKnowledgeDir(kdir, opts)
	if err != nil {
		t.Fatalf("LintKnowledgeDir baseline err: %v", err)
	}
	if err := rep.Err(); err != nil {
		t.Fatalf("expected clean baseline lint, got: %v", err)
	}

	// Layer B references/*.md warning-only: 450 lines (>400) and total 1300 (>1200) must warn without blocking.
	if err := os.WriteFile(filepath.Join(kdir, "skills", "good-skill", "references", "ref1.md"), []byte(makeNLines(450)), 0o644); err != nil {
		t.Fatalf("write ref1: %v", err)
	}
	if err := os.WriteFile(filepath.Join(kdir, "skills", "good-skill", "references", "ref2.md"), []byte(makeNLines(450)), 0o644); err != nil {
		t.Fatalf("write ref2: %v", err)
	}
	if err := os.WriteFile(filepath.Join(kdir, "skills", "good-skill", "references", "ref3.md"), []byte(makeNLines(400)), 0o644); err != nil {
		t.Fatalf("write ref3: %v", err)
	}
	rep, err = knowledge.LintKnowledgeDir(kdir, opts)
	if err != nil {
		t.Fatalf("LintKnowledgeDir refs err: %v", err)
	}
	if rep.Err() != nil {
		t.Fatalf("Layer B references must NOT block: %v", rep.Err())
	}
	if len(rep.Warnings) < 3 {
		t.Fatalf("expected >=3 Layer B warnings (2 file + 1 total), got %+v", rep.Warnings)
	}

	// Budget violations: OWNER_PROFILE >800 tok, rule 61L, skill 151L, grandfathered 181L, writable vendor 0644.
	if err := os.WriteFile(filepath.Join(kdir, "OWNER_PROFILE.md"), []byte(strings.Repeat("a", 3204)), 0o644); err != nil {
		t.Fatalf("write over-budget owner profile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(kdir, "rules", "r1.md"), []byte(makeNLines(61)), 0o644); err != nil {
		t.Fatalf("write 61L rule: %v", err)
	}
	if err := os.WriteFile(filepath.Join(kdir, "skills", "good-skill", "SKILL.md"), []byte(makeNLines(151)), 0o644); err != nil {
		t.Fatalf("write 151L skill: %v", err)
	}
	if err := os.WriteFile(filepath.Join(kdir, "skills", "legacy-skill", "SKILL.md"), []byte(makeNLines(181)), 0o644); err != nil {
		t.Fatalf("write 181L legacy: %v", err)
	}
	if err := os.Chmod(vendorMD, 0o644); err != nil {
		t.Fatalf("chmod vendor 0644: %v", err)
	}
	rep, err = knowledge.LintKnowledgeDir(kdir, opts)
	if err != nil {
		t.Fatalf("LintKnowledgeDir budget violations err: %v", err)
	}
	if !errors.Is(rep.Err(), knowledge.ErrKnowledgeBudgetExceeded) {
		t.Fatalf("expected ErrKnowledgeBudgetExceeded, got %v", rep.Err())
	}
	if !errors.Is(rep.Err(), knowledge.ErrVendorSkillWritable) {
		t.Fatalf("expected ErrVendorSkillWritable, got %v", rep.Err())
	}
	if len(rep.Errors) < 5 {
		t.Fatalf("expected >=5 lint errors, got %+v", rep.Errors)
	}

	// Restore vendor 0444 & clean budgets; test stale term, /tmp/, secret markers, and broken relative link.
	if err := os.Chmod(vendorMD, 0o444); err != nil {
		t.Fatalf("chmod vendor 0444: %v", err)
	}
	if err := os.WriteFile(filepath.Join(kdir, "OWNER_PROFILE.md"), []byte("ok\n"), 0o644); err != nil {
		t.Fatalf("reset owner: %v", err)
	}
	if err := os.WriteFile(filepath.Join(kdir, "rules", "r1.md"), []byte("ok\n"), 0o644); err != nil {
		t.Fatalf("reset rule: %v", err)
	}
	if err := os.WriteFile(filepath.Join(kdir, "skills", "legacy-skill", "SKILL.md"), []byte("ok\n"), 0o644); err != nil {
		t.Fatalf("reset legacy: %v", err)
	}
	badCases := []struct {
		name string
		body string
		want error
	}{
		{"stale_term", "Use DEPRECATED_LEGACY_API here\n", knowledge.ErrStaleTermFound},
		{"tmp_path", "Save cache in /tmp/foo\n", knowledge.ErrTempPathFound},
		{"age_secret", "AGE-SECRET-KEY-1XXXX\n", knowledge.ErrSecretMarkerFound},
		{"pem_begin", "-----BEGIN PRIVATE KEY-----\n", knowledge.ErrSecretMarkerFound},
		{"run_secrets", "read /run/secrets/tok\n", knowledge.ErrSecretMarkerFound},
		{"ssh_id", "copy ~/.ssh/id_rsa\n", knowledge.ErrSecretMarkerFound},
		{"broken_link", "See [doc](./missing.md)\n", knowledge.ErrBrokenMarkdownLink},
	}
	for _, tc := range badCases {
		t.Run("scan/"+tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(kdir, "skills", "good-skill", "SKILL.md"), []byte(tc.body), 0o644); err != nil {
				t.Fatalf("write bad skill: %v", err)
			}
			r, lerr := knowledge.LintKnowledgeDir(kdir, opts)
			if lerr != nil {
				t.Fatalf("LintKnowledgeDir err: %v", lerr)
			}
			if !errors.Is(r.Err(), tc.want) {
				t.Fatalf("got %v, want %v", r.Err(), tc.want)
			}
		})
	}

	// Tier 1 paths: glob rules fire at most once per session, and Tier 2 enforces max_active_skills.
	rule := knowledge.ParseRuleFrontmatter("go-rule", "---\npaths:\n  - \"internal/**/*.go\"\n---\nUse explicit error handling.\n")
	tracker := knowledge.NewSessionKnowledgeTracker([]knowledge.RuleDoc{rule}, 1)
	first, err := tracker.MatchNewRules([]string{"internal/db/db.go"})
	if err != nil || len(first) != 1 {
		t.Fatalf("first MatchNewRules got (%v, %v), want 1 rule", first, err)
	}
	delta := knowledge.FormatRuleStateDelta(first)
	if !strings.Contains(delta, "<system-state-delta>") || !strings.Contains(delta, "Use explicit error handling.") {
		t.Fatalf("unexpected delta: %q", delta)
	}
	second, err := tracker.MatchNewRules([]string{"internal/mcp/mcp.go"})
	if err != nil || len(second) != 0 {
		t.Fatalf("second MatchNewRules got (%v, %v), want 0 (fire once)", second, err)
	}
	if err := tracker.ActivateSkill("s1"); err != nil {
		t.Fatalf("ActivateSkill s1 failed: %v", err)
	}
	if err := tracker.ActivateSkill("s1"); err != nil {
		t.Fatalf("idempotent ActivateSkill s1 failed: %v", err)
	}
	if err := tracker.ActivateSkill("s2"); !errors.Is(err, knowledge.ErrKnowledgeBudgetExceeded) {
		t.Fatalf("ActivateSkill s2 err=%v, want ErrKnowledgeBudgetExceeded", err)
	}

	// .ace/facts.md append + 7-day Undo + age/scope rejections + conflict abort.
	repo := initTestRepo(t)
	ctx := context.Background()
	sha1, err := knowledge.AppendFact(ctx, repo, "SQLite driver name must be sqlite.", opts)
	if err != nil {
		t.Fatalf("AppendFact failed: %v", err)
	}
	// Clean undo (< 7 days).
	now := time.Now()
	if err := knowledge.UndoFactCommit(ctx, repo, sha1, config.NewFakeClock(now)); err != nil {
		t.Fatalf("UndoFactCommit clean revert failed: %v", err)
	}
	// Reject >= 7 days old.
	sha2, err := knowledge.AppendFact(ctx, repo, "Fact two for age check.", opts)
	if err != nil {
		t.Fatalf("AppendFact sha2 failed: %v", err)
	}
	if err := knowledge.UndoFactCommit(ctx, repo, sha2, config.NewFakeClock(now.Add(7*24*time.Hour))); !errors.Is(err, knowledge.ErrFactUndoTooOld) {
		t.Fatalf("age>=7d err=%v, want ErrFactUndoTooOld", err)
	}

	// Reject commit touching paths outside .ace/facts.md.
	if err := os.WriteFile(filepath.Join(repo, "other.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("write other.txt: %v", err)
	}
	for _, args := range [][]string{
		{"add", "other.txt"},
		{"commit", "-m", "touch other"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, rerr := cmd.CombinedOutput(); rerr != nil {
			t.Fatalf("git %v: %v\n%s", args, rerr, out)
		}
	}
	outSHA, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatalf("rev-parse HEAD: %v", err)
	}
	if err := knowledge.UndoFactCommit(ctx, repo, strings.TrimSpace(string(outSHA)), config.NewFakeClock(now)); !errors.Is(err, knowledge.ErrFactUndoScopeViolation) {
		t.Fatalf("scope violation err=%v, want ErrFactUndoScopeViolation", err)
	}

	// Conflict path: append fact sha3, overwrite same line, undo -> ErrFactUndoConflict + clean abort.
	sha3, err := knowledge.AppendFact(ctx, repo, "Original line that will conflict.", opts)
	if err != nil {
		t.Fatalf("AppendFact sha3 failed: %v", err)
	}
	factsPath := filepath.Join(repo, ".ace", "facts.md")
	curFacts, err := os.ReadFile(factsPath)
	if err != nil {
		t.Fatalf("read facts: %v", err)
	}
	overwritten := strings.Replace(string(curFacts), "Original line that will conflict.", "Conflicting replacement line.", 1)
	if err := os.WriteFile(factsPath, []byte(overwritten), 0o644); err != nil {
		t.Fatalf("overwrite facts: %v", err)
	}
	for _, args := range [][]string{
		{"add", ".ace/facts.md"},
		{"commit", "-m", "conflicting fact edit"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, rerr := cmd.CombinedOutput(); rerr != nil {
			t.Fatalf("git %v: %v\n%s", args, rerr, out)
		}
	}
	if err := knowledge.UndoFactCommit(ctx, repo, sha3, config.NewFakeClock(now)); !errors.Is(err, knowledge.ErrFactUndoConflict) {
		t.Fatalf("conflict undo err=%v, want ErrFactUndoConflict", err)
	}
	if _, serr := os.Stat(filepath.Join(repo, ".git", "REVERT_HEAD")); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf(".git/REVERT_HEAD still present after abort: %v", serr)
	}
	porcelain, err := exec.Command("git", "-C", repo, "status", "--porcelain").Output()
	if err != nil {
		t.Fatalf("git status --porcelain: %v", err)
	}
	if strings.TrimSpace(string(porcelain)) != "" {
		t.Fatalf("git status --porcelain not empty after abort: %q", porcelain)
	}

	// Ephemeral Trial Lane: extracts prose-only SKILL.md (0444), strips scripts, cleans up on close.
	srcTrial := filepath.Join(t.TempDir(), "trial-src")
	if err := os.MkdirAll(filepath.Join(srcTrial, "scripts"), 0o755); err != nil {
		t.Fatalf("mkdir trial scripts: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcTrial, "SKILL.md"), []byte("# Trial\nRead-only prose.\n"), 0o644); err != nil {
		t.Fatalf("write trial SKILL.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcTrial, "scripts", "evil.sh"), []byte("#!/bin/sh\necho pwn\n"), 0o755); err != nil {
		t.Fatalf("write trial evil.sh: %v", err)
	}
	runtimeDir := t.TempDir()
	mounted, err := knowledge.MountTrialSkill(runtimeDir, "sess-1", "trial-a", srcTrial)
	if err != nil {
		t.Fatalf("MountTrialSkill failed: %v", err)
	}
	info, err := os.Stat(mounted)
	if err != nil {
		t.Fatalf("stat mounted SKILL.md: %v", err)
	}
	if info.Mode().Perm() != 0o444 {
		t.Fatalf("mounted mode = %04o, want 0444", info.Mode().Perm())
	}
	if _, serr := os.Stat(filepath.Join(filepath.Dir(mounted), "scripts")); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("scripts dir must be stripped from ephemeral trial mount")
	}
	if err := knowledge.CleanupTrialSkills(runtimeDir, "sess-1"); err != nil {
		t.Fatalf("CleanupTrialSkills failed: %v", err)
	}
	if _, serr := os.Stat(filepath.Join(runtimeDir, "ephemeral", "sess-1")); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("ephemeral session dir not removed after cleanup")
	}
}
