package knowledge_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

	// .ace/facts.md append + deterministic exact 7-day boundary Undo + age/scope/merge rejections + conflict abort.
	repo := initTestRepo(t)
	ctx := context.Background()
	baseTime := time.Unix(1700000000, 0).UTC()
	detOpts := opts
	detOpts.Clock = config.NewFakeClock(baseTime)

	sha1, err := knowledge.AppendFact(ctx, repo, "SQLite driver name must be sqlite.", detOpts)
	if err != nil {
		t.Fatalf("AppendFact failed: %v", err)
	}
	tsRaw, err := exec.Command("git", "-C", repo, "show", "-s", "--format=%ct", sha1).Output()
	if err != nil {
		t.Fatalf("git show %%ct: %v", err)
	}
	commitUnix, err := strconv.ParseInt(strings.TrimSpace(string(tsRaw)), 10, 64)
	if err != nil || commitUnix != baseTime.Unix() {
		t.Fatalf("commitUnix=%q err=%v, want %d", tsRaw, err, baseTime.Unix())
	}
	// Exact lower boundary: commitUnix + 7*86400 - 1 MUST succeed.
	if err := knowledge.UndoFactCommit(ctx, repo, sha1, config.NewFakeClock(time.Unix(commitUnix+knowledge.FactUndoMaxAgeSec-1, 0))); err != nil {
		t.Fatalf("UndoFactCommit at 7d-1s failed: %v", err)
	}
	// Exact upper boundary: commitUnix + 7*86400 MUST fail with ErrFactUndoTooOld.
	sha2, err := knowledge.AppendFact(ctx, repo, "Fact two for age check.", detOpts)
	if err != nil {
		t.Fatalf("AppendFact sha2 failed: %v", err)
	}
	if err := knowledge.UndoFactCommit(ctx, repo, sha2, config.NewFakeClock(time.Unix(commitUnix+knowledge.FactUndoMaxAgeSec, 0))); !errors.Is(err, knowledge.ErrFactUndoTooOld) {
		t.Fatalf("age==7d err=%v, want ErrFactUndoTooOld", err)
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
	if err := knowledge.UndoFactCommit(ctx, repo, strings.TrimSpace(string(outSHA)), config.NewFakeClock(baseTime)); !errors.Is(err, knowledge.ErrFactUndoScopeViolation) {
		t.Fatalf("scope violation err=%v, want ErrFactUndoScopeViolation", err)
	}

	// Reject multi-parent merge commit.
	for _, args := range [][]string{
		{"checkout", "-b", "side-fact"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, rerr := cmd.CombinedOutput(); rerr != nil {
			t.Fatalf("git %v: %v\n%s", args, rerr, out)
		}
	}
	if _, err := knowledge.AppendFact(ctx, repo, "Side branch fact.", detOpts); err != nil {
		t.Fatalf("AppendFact side branch: %v", err)
	}
	mainBranchRaw, err := exec.Command("git", "-C", repo, "rev-parse", "--abbrev-ref", "@{-1}").Output()
	if err != nil {
		t.Fatalf("rev-parse prev branch: %v", err)
	}
	mainBranch := strings.TrimSpace(string(mainBranchRaw))
	for _, args := range [][]string{
		{"checkout", mainBranch},
		{"commit", "--allow-empty", "-m", "diverge"},
		{"merge", "--no-ff", "-m", "merge side fact", "side-fact"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), fmt.Sprintf("GIT_AUTHOR_DATE=@%d +0000", baseTime.Unix()), fmt.Sprintf("GIT_COMMITTER_DATE=@%d +0000", baseTime.Unix()))
		if out, rerr := cmd.CombinedOutput(); rerr != nil {
			t.Fatalf("git %v: %v\n%s", args, rerr, out)
		}
	}
	mergeSHARaw, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatalf("rev-parse merge HEAD: %v", err)
	}
	if err := knowledge.UndoFactCommit(ctx, repo, strings.TrimSpace(string(mergeSHARaw)), config.NewFakeClock(baseTime)); !errors.Is(err, knowledge.ErrFactUndoScopeViolation) {
		t.Fatalf("merge commit undo err=%v, want ErrFactUndoScopeViolation", err)
	}

	// Conflict path: append fact sha3, overwrite same line, undo -> ErrFactUndoConflict + clean abort.
	sha3, err := knowledge.AppendFact(ctx, repo, "Original line that will conflict.", detOpts)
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
	if err := knowledge.UndoFactCommit(ctx, repo, sha3, config.NewFakeClock(baseTime)); !errors.Is(err, knowledge.ErrFactUndoConflict) {
		t.Fatalf("conflict undo err=%v, want ErrFactUndoConflict", err)
	}
	revHeadOut, err := exec.Command("git", "-C", repo, "rev-parse", "--git-path", "REVERT_HEAD").Output()
	if err != nil {
		t.Fatalf("rev-parse REVERT_HEAD: %v", err)
	}
	revHeadPath := strings.TrimSpace(string(revHeadOut))
	if !filepath.IsAbs(revHeadPath) {
		revHeadPath = filepath.Join(repo, revHeadPath)
	}
	if _, serr := os.Stat(revHeadPath); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("REVERT_HEAD still present after abort: %v", serr)
	}
	porcelain, err := exec.Command("git", "-C", repo, "status", "--porcelain").Output()
	if err != nil {
		t.Fatalf("git status --porcelain: %v", err)
	}
	if strings.TrimSpace(string(porcelain)) != "" {
		t.Fatalf("git status --porcelain not empty after abort: %q", porcelain)
	}

	// Ephemeral Trial Lane: extracts prose-only SKILL.md (0444), strips scripts & hooks, cleans up on close.
	srcTrial := filepath.Join(t.TempDir(), "trial-src")
	if err := os.MkdirAll(filepath.Join(srcTrial, "scripts"), 0o755); err != nil {
		t.Fatalf("mkdir trial scripts: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(srcTrial, "hooks"), 0o755); err != nil {
		t.Fatalf("mkdir trial hooks: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcTrial, "SKILL.md"), []byte("# Trial\nRead-only prose.\n"), 0o644); err != nil {
		t.Fatalf("write trial SKILL.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcTrial, "scripts", "evil.sh"), []byte("#!/bin/sh\necho pwn\n"), 0o755); err != nil {
		t.Fatalf("write trial evil.sh: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcTrial, "hooks", "pre-tool.sh"), []byte("#!/bin/sh\necho hook\n"), 0o755); err != nil {
		t.Fatalf("write trial pre-tool.sh: %v", err)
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
	if _, serr := os.Stat(filepath.Join(filepath.Dir(mounted), "hooks")); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("hooks dir must be stripped from ephemeral trial mount")
	}
	if err := knowledge.CleanupTrialSkills(runtimeDir, "sess-1"); err != nil {
		t.Fatalf("CleanupTrialSkills failed: %v", err)
	}
	if _, serr := os.Stat(filepath.Join(runtimeDir, "ephemeral", "sess-1")); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("ephemeral session dir not removed after cleanup")
	}
}

func TestKnowledgeAuditRegressionsAndConcurrency(t *testing.T) {
	// 1. LinterOptionsFromConfig: nil-safe and includes ONLY cfg.GrandfatheredSkills.
	nilOpts := knowledge.LinterOptionsFromConfig(nil, map[string]int{"rogue": 999})
	if len(nilOpts.GrandfatheredSkills) != 0 {
		t.Fatalf("nil cfg should produce empty GrandfatheredSkills, got %v", nilOpts.GrandfatheredSkills)
	}
	cfg := &config.DaemonConfig{
		StaleTerms:          []string{"old_term"},
		GrandfatheredSkills: []string{"allowed-legacy"},
	}
	fromCfg := knowledge.LinterOptionsFromConfig(cfg, map[string]int{"allowed-legacy": 180, "unlisted-skill": 300})
	if fromCfg.GrandfatheredSkills["allowed-legacy"] != 180 {
		t.Fatalf("allowed-legacy baseline=%d, want 180", fromCfg.GrandfatheredSkills["allowed-legacy"])
	}
	if _, exists := fromCfg.GrandfatheredSkills["unlisted-skill"]; exists {
		t.Fatalf("unlisted-skill must not be grandfathered: %v", fromCfg.GrandfatheredSkills)
	}

	// 2. vendor-skills symlink rejection + non-.md secret scanning.
	kdir := t.TempDir()
	vendorSub := filepath.Join(kdir, "vendor-skills", "ext")
	if err := os.MkdirAll(vendorSub, 0o755); err != nil {
		t.Fatalf("mkdir vendorSub: %v", err)
	}
	txtPath := filepath.Join(vendorSub, "config.txt")
	if err := os.WriteFile(txtPath, []byte("token=AGE-SECRET-KEY-1XXXX\n"), 0o444); err != nil {
		t.Fatalf("write vendor config.txt: %v", err)
	}
	if err := os.Chmod(txtPath, 0o444); err != nil {
		t.Fatalf("chmod vendor config.txt: %v", err)
	}
	outside := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(outside, []byte("# outside\n"), 0o444); err != nil {
		t.Fatalf("write outside.md: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(vendorSub, "link.md")); err != nil {
		t.Fatalf("symlink vendor link: %v", err)
	}
	rep, err := knowledge.LintKnowledgeDir(kdir, knowledge.LinterOptions{})
	if err != nil {
		t.Fatalf("LintKnowledgeDir vendor err: %v", err)
	}
	if !errors.Is(rep.Err(), knowledge.ErrSecretMarkerFound) {
		t.Fatalf("expected ErrSecretMarkerFound on vendor .txt, got %v", rep.Err())
	}
	if !errors.Is(rep.Err(), knowledge.ErrVendorSkillWritable) {
		t.Fatalf("expected ErrVendorSkillWritable on vendor symlink, got %v", rep.Err())
	}

	// 3. Nested rules/**/*.md, nested references/**/*.md content scans, code-span link skip, and escape rejection.
	kdir2 := t.TempDir()
	for _, d := range []string{
		filepath.Join(kdir2, "rules", "nested"),
		filepath.Join(kdir2, "skills", "s1", "references", "sub"),
		filepath.Join(kdir2, "skills", "gf"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(kdir2, "rules", "nested", "r.md"), []byte("bad /tmp/state\n"), 0o644); err != nil {
		t.Fatalf("write nested rule: %v", err)
	}
	if err := os.WriteFile(filepath.Join(kdir2, "skills", "s1", "references", "sub", "ref.md"), []byte("stale old_term\n"), 0o644); err != nil {
		t.Fatalf("write nested ref: %v", err)
	}
	// Frontmatter legacy_grandfathered honored ONLY when skillID is in GrandfatheredSkills.
	gfBody := "---\nlegacy_grandfathered: 170\n---\n" + makeNLines(160)
	if err := os.WriteFile(filepath.Join(kdir2, "skills", "gf", "SKILL.md"), []byte(gfBody), 0o644); err != nil {
		t.Fatalf("write gf SKILL.md: %v", err)
	}
	// Code-span fake links must NOT trigger ErrBrokenMarkdownLink, while escaping links MUST trigger it.
	codeSpanDoc := "# OK\nInline `[fake](./nope.md)`.\n```md\n[fenced](./nope2.md)\n```\n"
	if err := os.WriteFile(filepath.Join(kdir2, "skills", "s1", "SKILL.md"), []byte(codeSpanDoc), 0o644); err != nil {
		t.Fatalf("write s1 SKILL.md: %v", err)
	}
	optsGF := knowledge.LinterOptionsFromConfig(&config.DaemonConfig{
		StaleTerms:          []string{"old_term"},
		GrandfatheredSkills: []string{"gf"},
	}, nil)
	rep2, err := knowledge.LintKnowledgeDir(kdir2, optsGF)
	if err != nil {
		t.Fatalf("LintKnowledgeDir kdir2 err: %v", err)
	}
	if !errors.Is(rep2.Err(), knowledge.ErrTempPathFound) {
		t.Fatalf("expected ErrTempPathFound in nested rule, got %v", rep2.Err())
	}
	if !errors.Is(rep2.Err(), knowledge.ErrStaleTermFound) {
		t.Fatalf("expected ErrStaleTermFound in nested reference, got %v", rep2.Err())
	}
	if errors.Is(rep2.Err(), knowledge.ErrKnowledgeBudgetExceeded) {
		t.Fatalf("grandfathered frontmatter baseline should pass, got %v", rep2.Err())
	}
	if errors.Is(rep2.Err(), knowledge.ErrBrokenMarkdownLink) {
		t.Fatalf("code-span links must not trigger ErrBrokenMarkdownLink, got %v", rep2.Err())
	}
	// Link escaping knowledgeDir must fail.
	if err := os.WriteFile(filepath.Join(kdir2, "skills", "s1", "SKILL.md"), []byte("[esc](../../../outside.md)\n"), 0o644); err != nil {
		t.Fatalf("write escaping link: %v", err)
	}
	repEsc, err := knowledge.LintKnowledgeDir(kdir2, knowledge.LinterOptions{})
	if err != nil {
		t.Fatalf("LintKnowledgeDir escape err: %v", err)
	}
	if !errors.Is(repEsc.Err(), knowledge.ErrBrokenMarkdownLink) {
		t.Fatalf("expected ErrBrokenMarkdownLink for escaping link, got %v", repEsc.Err())
	}

	// 4. MountTrialSkill rejects non-UTF-8, NUL bytes, #! shebang, and secret markers with 0 files written.
	badTrials := []struct {
		name string
		data []byte
		want error
	}{
		{"invalid_utf8", []byte{0xff, 0xfe, 0xfd}, knowledge.ErrInvalidTrialInput},
		{"nul_byte", []byte("hello\x00world\n"), knowledge.ErrInvalidTrialInput},
		{"shebang", []byte("#!/bin/sh\necho pwn\n"), knowledge.ErrInvalidTrialInput},
		{"secret_marker", []byte("read /run/secrets/tok\n"), knowledge.ErrSecretMarkerFound},
	}
	for _, tc := range badTrials {
		t.Run("trial/"+tc.name, func(t *testing.T) {
			src := t.TempDir()
			rt := t.TempDir()
			if err := os.WriteFile(filepath.Join(src, "SKILL.md"), tc.data, 0o644); err != nil {
				t.Fatalf("write bad trial: %v", err)
			}
			if _, err := knowledge.MountTrialSkill(rt, "s-bad", "sk", src); !errors.Is(err, tc.want) {
				t.Fatalf("MountTrialSkill %s err=%v, want %v", tc.name, err, tc.want)
			}
			entries, rerr := os.ReadDir(rt)
			if rerr != nil {
				t.Fatalf("readdir rt: %v", rerr)
			}
			if len(entries) != 0 {
				t.Fatalf("expected 0 files created in runtimeDir on %s failure, got %v", tc.name, entries)
			}
		})
	}

	// 5. SessionKnowledgeTracker concurrency under -race.
	rule := knowledge.ParseRuleFrontmatter("go-rule", "---\npaths:\n  - \"internal/**/*.go\"\n---\nRule body.\n")
	tracker := knowledge.NewSessionKnowledgeTracker([]knowledge.RuleDoc{rule}, 2)
	const workers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	var firedTotal atomic.Int64
	var activatedOK atomic.Int64
	for i := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			matched, merr := tracker.MatchNewRules([]string{"internal/mcp/mcp.go"})
			if merr != nil {
				t.Errorf("MatchNewRules err: %v", merr)
				return
			}
			firedTotal.Add(int64(len(matched)))
			if err := tracker.ActivateSkill(fmt.Sprintf("skill-%d", id)); err == nil {
				activatedOK.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if firedTotal.Load() != 1 {
		t.Fatalf("firedTotal=%d, want 1", firedTotal.Load())
	}
	if activatedOK.Load() != 2 {
		t.Fatalf("activatedOK=%d, want 2 (max_active_skills)", activatedOK.Load())
	}
}

func TestUndoFactCommitHeadlessWithoutGitIdentity(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	repo := initTestRepo(t)
	for _, key := range []string{"user.name", "user.email"} {
		cmd := exec.Command("git", "config", "--unset", key)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git config --unset %s failed: %v\n%s", key, err, out)
		}
	}

	ctx := context.Background()
	baseTime := time.Unix(1700000000, 0).UTC()
	opts := knowledge.LinterOptions{Clock: config.NewFakeClock(baseTime)}
	sha, err := knowledge.AppendFact(ctx, repo, "Headless fact append without git identity.", opts)
	if err != nil {
		t.Fatalf("AppendFact without git identity failed: %v", err)
	}
	if err := knowledge.UndoFactCommit(ctx, repo, sha, config.NewFakeClock(baseTime.Add(time.Minute))); err != nil {
		t.Fatalf("UndoFactCommit without git identity failed: %v", err)
	}
	identRaw, err := exec.Command("git", "-C", repo, "log", "-1", "--format=%an:%ae").Output()
	if err != nil {
		t.Fatalf("git log revert identity failed: %v", err)
	}
	if got := strings.TrimSpace(string(identRaw)); got != "ace-lab:ace-lab@local" {
		t.Fatalf("revert commit identity=%q, want %q", got, "ace-lab:ace-lab@local")
	}
}
