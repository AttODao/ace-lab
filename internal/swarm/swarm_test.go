package swarm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/blobs"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/quota"
)

type fakeTurnCall struct {
	SessionID    string
	ProviderSID  string
	EngineID     string
	ModelID      string
	Effort       string
	StaticPrefix string
	TurnSeq      int
	MaxToolSteps int
	PromptText   string
	Driver       *fakeSwarmDriver
	Callbacks    acp.WorkerCallbacks
}

type fakePromptHandler func(ctx context.Context, call fakeTurnCall) (acp.SessionPromptResult, error)

type fakeSwarmDriver struct {
	mu           sync.Mutex
	cfg          acp.SessionConfig
	clock        config.Clock
	handler      fakePromptHandler
	lastUsed     time.Time
	providerSID  string
	newSessions  atomic.Int64
	prompts      atomic.Int64
	closed       atomic.Bool
	steers       []string
	turnSeq      int
	maxToolSteps int
	maxCostUSD   float64
	callbacks    acp.WorkerCallbacks
}

func (d *fakeSwarmDriver) PID() int { return 0 }
func (d *fakeSwarmDriver) LastUsed() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastUsed
}
func (d *fakeSwarmDriver) Touch() {
	d.mu.Lock()
	d.lastUsed = d.clock.Now()
	d.mu.Unlock()
}
func (d *fakeSwarmDriver) Alive() bool { return !d.closed.Load() }

func (d *fakeSwarmDriver) SetTurnOptions(turnSeq, maxToolSteps int, maxCostUSD float64) {
	d.mu.Lock()
	d.turnSeq = turnSeq
	d.maxToolSteps = maxToolSteps
	d.maxCostUSD = maxCostUSD
	d.mu.Unlock()
}

func (d *fakeSwarmDriver) NewSession(_ context.Context, p acp.DriverSessionParams) (string, error) {
	n := d.newSessions.Add(1)
	psid := fmt.Sprintf("prov-%s-%d", p.SessionID, n)
	d.mu.Lock()
	d.providerSID = psid
	d.callbacks = p.Callbacks
	d.lastUsed = d.clock.Now()
	d.mu.Unlock()
	return psid, nil
}

func (d *fakeSwarmDriver) LoadSession(ctx context.Context, p acp.DriverSessionParams) (string, error) {
	return d.NewSession(ctx, p)
}

func (d *fakeSwarmDriver) ForkSession(ctx context.Context, p acp.DriverSessionParams) (string, error) {
	return d.NewSession(ctx, p)
}

func (d *fakeSwarmDriver) Prompt(ctx context.Context, providerSID string, blocks []acp.PromptContentBlock) (acp.SessionPromptResult, error) {
	d.prompts.Add(1)
	d.mu.Lock()
	turnSeq := d.turnSeq
	maxSteps := d.maxToolSteps
	cb := d.callbacks
	cfg := d.cfg
	d.lastUsed = d.clock.Now()
	d.mu.Unlock()

	var textParts []string
	for _, b := range blocks {
		if b.Text != "" {
			textParts = append(textParts, b.Text)
		}
	}
	return d.handler(ctx, fakeTurnCall{
		SessionID:    cfg.SessionID,
		ProviderSID:  providerSID,
		EngineID:     cfg.EngineID,
		ModelID:      cfg.ModelID,
		Effort:       cfg.Effort,
		StaticPrefix: cfg.StaticPrefix,
		TurnSeq:      turnSeq,
		MaxToolSteps: maxSteps,
		PromptText:   strings.Join(textParts, "\n"),
		Driver:       d,
		Callbacks:    cb,
	})
}

func (d *fakeSwarmDriver) Steer(_ context.Context, _ string, text string) (bool, error) {
	d.mu.Lock()
	d.steers = append(d.steers, text)
	d.mu.Unlock()
	return true, nil
}

func (d *fakeSwarmDriver) CancelSession(_ string) error { return nil }
func (d *fakeSwarmDriver) Close()                       { d.closed.Store(true) }

func (d *fakeSwarmDriver) Steers() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.steers...)
}

type stubQuotaGuard struct {
	mu     sync.Mutex
	checks map[string]struct {
		st  quota.Status
		err error
	}
	policies map[string]quota.BucketPolicy
}

var (
	_ quota.Guard                 = (*stubQuotaGuard)(nil)
	_ quota.BucketPolicyInspector = (*stubQuotaGuard)(nil)
)

func (g *stubQuotaGuard) CheckBeforeTurn(_ context.Context, engineID, modelID string) (quota.Status, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	key := engineID + "|" + modelID
	if res, ok := g.checks[key]; ok {
		return res.st, res.err
	}
	return quota.Status{Allowed: true, Bucket: key, RemainingRatio: 1.0}, nil
}

func (g *stubQuotaGuard) InspectBucketPolicy(engineID, modelID string) (quota.BucketPolicy, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p, ok := g.policies[engineID+"|"+modelID]
	return p, ok
}

func (g *stubQuotaGuard) RecordUsage(string, int64, float64) {}
func (g *stubQuotaGuard) Record429(string)                   {}
func (g *stubQuotaGuard) Snapshot() []quota.Status           { return nil }

type testSwarmHarness struct {
	t        *testing.T
	tmpDir   string
	repoDir  string
	clock    *config.FakeClock
	dbStore  *db.Store
	blobs    *blobs.Store
	bus      *notify.EventBus
	mcpSrv   *mcp.Server
	acpMgr   *acp.WorkerManager
	quota    *stubQuotaGuard
	engine   *SwarmEngine
	driversM sync.Mutex
	drivers  []*fakeSwarmDriver
}

func newTestSwarmHarness(
	t *testing.T,
	handler fakePromptHandler,
	mutateOpts func(*Options, *stubQuotaGuard),
) *testSwarmHarness {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "data"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(tmp, "run"))

	clk := config.NewFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	blobStore, err := blobs.NewStore(filepath.Join(tmp, "blobs"))
	if err != nil {
		t.Fatalf("blobs.NewStore: %v", err)
	}
	dbStore, err := db.Open(context.Background(), filepath.Join(tmp, "core.db"), blobStore, db.WithClock(clk))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		if cerr := dbStore.Close(); cerr != nil {
			t.Errorf("dbStore.Close: %v", cerr)
		}
	})

	repoDir := filepath.Join(tmp, "repo")
	initTestGitRepo(t, repoDir)

	bus := notify.NewEventBus(256)
	broker := policy.NewBroker(&config.DaemonConfig{}, policy.WithHomeDir(tmp))
	mcpSrv := mcp.NewServer(dbStore, blobStore, broker, mcp.WithClock(clk))

	qg := &stubQuotaGuard{
		checks: make(map[string]struct {
			st  quota.Status
			err error
		}),
		policies: make(map[string]quota.BucketPolicy),
	}

	h := &testSwarmHarness{
		t:       t,
		tmpDir:  tmp,
		repoDir: repoDir,
		clock:   clk,
		dbStore: dbStore,
		blobs:   blobStore,
		bus:     bus,
		mcpSrv:  mcpSrv,
		quota:   qg,
	}

	acpMgr := acp.NewWorkerManager(
		acp.WithStore(dbStore),
		acp.WithBlobStore(blobStore),
		acp.WithEventBus(bus),
		acp.WithQuotaGuard(qg),
		acp.WithClock(clk),
		acp.WithManagerLimits(4, 10*time.Minute, 60*time.Second, 200*time.Millisecond, 500*time.Millisecond),
		acp.WithMaxConcurrentSubprocesses(12),
		acp.WithInProcessToolCaller(mcpSrv.CallToolInProcess),
		acp.WithToolVisibilityLister(mcpSrv.ListToolsForContext),
		acp.WithDriverFactory("fake_acp", func(_ context.Context, cfg acp.SessionConfig, _ acp.DriverLimits) (acp.EngineDriver, error) {
			d := &fakeSwarmDriver{
				cfg:      cfg,
				clock:    clk,
				handler:  handler,
				lastUsed: clk.Now(),
			}
			h.driversM.Lock()
			h.drivers = append(h.drivers, d)
			h.driversM.Unlock()
			return d, nil
		}),
	)
	t.Cleanup(func() {
		acpMgr.Shutdown(context.Background())
	})
	h.acpMgr = acpMgr

	defaultProfile := config.ModelBehaviorProfile{
		ProfileID:     "prof-default",
		MatchPatterns: []string{"*"},
		EditStrategy: config.EditStrategyConfig{
			Mode:               "fuzzy_4stage",
			MaxSingleEditLines: 80,
		},
		ToolPreset: config.ToolPresetConfig{
			Preset:             "standard",
			ToolOutputMaxLines: 200,
		},
	}

	swarmCfg := config.DefaultSwarmConfig()
	swarmCfg.Presets = map[string]config.SwarmPresetConfig{
		"review": {
			Kind:               "review",
			IsolationMode:      IsolationBlind,
			AnchorAdjudicates:  true,
			DefaultWorkerCount: 2,
			MaxWorkers:         5,
			FallbackMaxWorkers: 2,
			Anchor: &config.SwarmMemberTemplate{
				ID:     "anchor",
				Title:  "Review Anchor",
				Role:   config.RoleReviewer,
				Engine: "eng-anchor",
				Model:  "model-anchor",
			},
			Lenses: []config.SwarmMemberTemplate{
				{ID: "lens-a", Title: "Correctness Lens", Role: config.RoleFast, PromptFocus: "Check correctness"},
				{ID: "lens-b", Title: "Security Lens", Role: config.RoleFast, PromptFocus: "Check security"},
			},
		},
		"final_review": {
			Kind:               "review",
			IsolationMode:      IsolationBlind,
			AnchorAdjudicates:  true,
			DefaultWorkerCount: 3,
			MaxWorkers:         5,
			FallbackMaxWorkers: 2,
		},
		"explore": {
			Kind:               "explore",
			IsolationMode:      IsolationSharedBoard,
			DefaultWorkerCount: 2,
			MaxWorkers:         6,
		},
	}

	opts := Options{
		DB:       dbStore,
		ACP:      acpMgr,
		MCP:      mcpSrv,
		Quota:    qg,
		Bus:      bus,
		SwarmCfg: swarmCfg,
		Engines: config.EnginesConfig{
			Engines: map[string]config.EngineSpec{
				"eng-primary":  {Kind: "fake_acp", SupportsMidTurnSteer: true},
				"eng-anchor":   {Kind: "fake_acp", SupportsMidTurnSteer: true},
				"eng-fallback": {Kind: "fake_acp", SupportsMidTurnSteer: true},
			},
		},
		Routing: config.RoutingConfig{
			DisallowModels: []string{"blocked-*"},
			Roles: map[config.RoleID]config.RoleBinding{
				config.RoleFast:        {Engine: "eng-primary", Model: "model-fast", BehaviorProfile: "prof-default"},
				config.RoleReviewer:    {Engine: "eng-primary", Model: "model-fast", BehaviorProfile: "prof-default"},
				config.RoleArchitect:   {Engine: "eng-anchor", Model: "model-anchor", BehaviorProfile: "prof-default"},
				config.RoleImplementer: {Engine: "eng-primary", Model: "model-fast", BehaviorProfile: "prof-default"},
			},
		},
		Profiles:         map[string]config.ModelBehaviorProfile{"prof-default": defaultProfile},
		BaseStaticPrefix: "base-system-prefix",
		RuntimeDir:       filepath.Join(tmp, "rt"),
		Clock:            clk,
	}
	if mutateOpts != nil {
		mutateOpts(&opts, qg)
	}
	h.engine = NewSwarmEngine(opts)
	if err := mcpSrv.SetSwarmController(h.engine); err != nil {
		t.Fatalf("mcpSrv.SetSwarmController: %v", err)
	}
	t.Cleanup(func() {
		if serr := h.engine.Shutdown(context.Background()); serr != nil {
			t.Errorf("engine.Shutdown: %v", serr)
		}
	})
	return h
}

func runGitStrict(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}

func initTestGitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	runGitStrict(t, dir, "init")
	runGitStrict(t, dir, "config", "user.name", "Test Bot")
	runGitStrict(t, dir, "config", "user.email", "test@example.com")
	writeTestFile(t, filepath.Join(dir, "pkg", "auth.go"), `package pkg

type Store struct{}

func (s *Store) ValidateToken(tok string) bool {
	if tok == "" {
		return false
	}
	return tok == "secret"
}

func HelperCheck(x int) bool {
	return x > 0
}
`)
	runGitStrict(t, dir, "add", ".")
	runGitStrict(t, dir, "commit", "-m", "initial")
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func seedTestSession(t *testing.T, store *db.Store, sid, worktree string, nowUnix int64) {
	t.Helper()
	if _, err := store.Writer().ExecContext(context.Background(), `
		INSERT INTO sessions(id, title, source, worktree_path, engine_id, model_id, behavior_profile_id, updated_at)
		VALUES (?, 'origin', 'web', ?, 'eng-primary', 'model-fast', 'prof-default', ?);`,
		sid, worktree, nowUnix,
	); err != nil {
		t.Fatalf("seed session %s: %v", sid, err)
	}
}

func intPtr(v int) *int    { return &v }
func boolPtr(v bool) *bool { return &v }

func TestSwarmBlindThenAdjudicateWarmAnchor(t *testing.T) {
	ctx := context.Background()

	var (
		mu             sync.Mutex
		staticPrefixes = make(map[string]string)
		anchorTurn1Drv *fakeSwarmDriver
		anchorTurn2Drv *fakeSwarmDriver
		anchorTurn1PID string
		anchorTurn2PID string
		anchorTurn2Seq int
		anchorTurn2Cap int
		anchorTurn2Txt string
		realSeq        int64
		fpSeq          int64
		readBoardP1Err = make(map[string]error)
		readBoardP2OK  bool
		anchorP1Done   = make(chan struct{})
	)

	var h *testSwarmHarness
	h = newTestSwarmHarness(t, func(pctx context.Context, call fakeTurnCall) (acp.SessionPromptResult, error) {
		mu.Lock()
		staticPrefixes[call.SessionID] = call.StaticPrefix
		mu.Unlock()

		if call.Callbacks.OnUpdate != nil {
			call.Callbacks.OnUpdate(acp.UpdateEvent{
				SessionID: call.ProviderSID,
				Kind:      "agent_message_chunk",
				Text:      "inspecting workspace",
			})
		}

		switch {
		case strings.HasSuffix(call.SessionID, "-anchor") && call.TurnSeq == 1:
			_, _, berr := h.engine.ReadBoard(pctx, call.SessionID, 0, 50)
			mu.Lock()
			readBoardP1Err["anchor"] = berr
			anchorTurn1Drv = call.Driver
			anchorTurn1PID = call.ProviderSID
			mu.Unlock()
			close(anchorP1Done)
			return acp.SessionPromptResult{
				StopReason: "end_turn",
				Text:       "anchor phase 1 complete",
				ToolCalls:  1,
				Usage:      &acp.SessionPromptUsage{InputTokens: 1000, CachedReadTokens: 800, OutputTokens: 100},
			}, nil

		case strings.HasSuffix(call.SessionID, "-anchor") && call.TurnSeq == 2:
			entries, _, berr := h.engine.ReadBoard(pctx, call.SessionID, 0, 50)
			mu.Lock()
			anchorTurn2Drv = call.Driver
			anchorTurn2PID = call.ProviderSID
			anchorTurn2Seq = call.TurnSeq
			anchorTurn2Cap = call.MaxToolSteps
			anchorTurn2Txt = call.PromptText
			readBoardP2OK = berr == nil && len(entries) >= 3
			rSeq := realSeq
			fSeq := fpSeq
			mu.Unlock()

			if _, perr := h.engine.PostEntry(pctx, call.SessionID, mcp.SwarmEntryInput{
				EntryKind: EntryAdjudication,
				Title:     fmt.Sprintf("Confirmed seq:%d", rSeq),
				Detail:    "Verified plaintext secret comparison in ValidateToken.",
			}); perr != nil {
				return acp.SessionPromptResult{}, perr
			}
			if _, perr := h.engine.PostEntry(pctx, call.SessionID, mcp.SwarmEntryInput{
				EntryKind: EntryAdjudication,
				Title:     fmt.Sprintf("Refuted seq:%d", fSeq),
				Detail:    "False positive: HelperCheck intentionally checks x > 0.",
			}); perr != nil {
				return acp.SessionPromptResult{}, perr
			}
			return acp.SessionPromptResult{
				StopReason: "end_turn",
				Text:       "anchor phase 2 adjudications complete",
				ToolCalls:  2,
				Usage:      &acp.SessionPromptUsage{InputTokens: 400, CachedReadTokens: 300, OutputTokens: 80},
			}, nil

		case strings.HasSuffix(call.SessionID, "-lens-a"):
			_, _, berr := h.engine.ReadBoard(pctx, call.SessionID, 0, 50)
			mu.Lock()
			readBoardP1Err["lens-a"] = berr
			mu.Unlock()

			realPosted, perr := h.engine.PostEntry(pctx, call.SessionID, mcp.SwarmEntryInput{
				EntryKind:       EntryFinding,
				Severity:        "P1",
				Category:        "security",
				FilePath:        "pkg/auth.go",
				LineStart:       9,
				LineEnd:         9,
				Title:           "Non-constant-time token comparison",
				Detail:          "ValidateToken uses == directly on secret token.",
				EvidenceSnippet: `return tok == "secret"`,
				SuggestedFix:    "Use subtle.ConstantTimeCompare.",
				Confidence:      "high",
			})
			if perr != nil {
				return acp.SessionPromptResult{}, perr
			}
			fpPosted, perr := h.engine.PostEntry(pctx, call.SessionID, mcp.SwarmEntryInput{
				EntryKind:       EntryFinding,
				Severity:        "P2",
				Category:        "style",
				FilePath:        "pkg/auth.go",
				LineStart:       13,
				LineEnd:         13,
				Title:           "Positive check suspicion",
				Detail:          "HelperCheck rejects zero.",
				EvidenceSnippet: "return x > 0",
				Confidence:      "low",
			})
			if perr != nil {
				return acp.SessionPromptResult{}, perr
			}
			mu.Lock()
			realSeq = realPosted.Seq
			fpSeq = fpPosted.Seq
			mu.Unlock()
			return acp.SessionPromptResult{
				StopReason: "end_turn",
				Text:       "lens-a done",
				ToolCalls:  2,
				Usage:      &acp.SessionPromptUsage{InputTokens: 1000, CachedReadTokens: 700, OutputTokens: 120},
			}, nil

		default:
			select {
			case <-anchorP1Done:
			case <-pctx.Done():
				return acp.SessionPromptResult{}, pctx.Err()
			}
			_, _, berr := h.engine.ReadBoard(pctx, call.SessionID, 0, 50)
			mu.Lock()
			readBoardP1Err["lens-b"] = berr
			mu.Unlock()
			if _, perr := h.engine.PostEntry(pctx, call.SessionID, mcp.SwarmEntryInput{
				EntryKind:       EntryFinding,
				Severity:        "P0",
				Category:        "security",
				FilePath:        "pkg/auth.go",
				LineStart:       6,
				LineEnd:         9,
				Title:           "Hardcoded token comparison",
				Detail:          "ValidateToken compares against literal secret without constant-time comparison.",
				EvidenceSnippet: `if tok == ""`,
				Confidence:      "high",
			}); perr != nil {
				return acp.SessionPromptResult{}, perr
			}
			return acp.SessionPromptResult{
				StopReason: "end_turn",
				Text:       "lens-b done",
				ToolCalls:  1,
				Usage:      &acp.SessionPromptUsage{InputTokens: 1000, CachedReadTokens: 600, OutputTokens: 90},
			}, nil
		}
	}, nil)

	sub := h.bus.Subscribe(256)
	defer sub.Close()

	info, err := h.engine.StartRun(ctx, mcp.SwarmStartRequest{
		Preset:       "review",
		Goal:         "Audit auth token validation",
		WorktreePath: h.repoDir,
		Wait:         true,
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if info.Status != StatusDone {
		t.Fatalf("status = %q, want %q (err=%q)", info.Status, StatusDone, info.ErrorSummary)
	}
	if !info.AnchorAdjudicated {
		t.Fatal("expected AnchorAdjudicated == true")
	}
	if h.engine.ActiveRunCount() != 0 {
		t.Fatalf("ActiveRunCount = %d, want 0", h.engine.ActiveRunCount())
	}

	for _, who := range []string{"lens-a", "lens-b", "anchor"} {
		if readBoardP1Err[who] == nil {
			t.Fatalf("expected blind ReadBoard error in Phase 1 for %s, got nil", who)
		}
	}
	if !readBoardP2OK {
		t.Fatal("expected Anchor ReadBoard to succeed during Phase 2 adjudication")
	}

	if anchorTurn1Drv == nil || anchorTurn2Drv == nil || anchorTurn1Drv != anchorTurn2Drv {
		t.Fatalf("anchor Phase 2 did not reuse warm driver: p1=%p p2=%p", anchorTurn1Drv, anchorTurn2Drv)
	}
	if anchorTurn1PID == "" || anchorTurn1PID != anchorTurn2PID {
		t.Fatalf("anchor Phase 2 providerSID = %q, want %q", anchorTurn2PID, anchorTurn1PID)
	}
	if anchorTurn1Drv.newSessions.Load() != 1 {
		t.Fatalf("anchor NewSession count = %d, want 1", anchorTurn1Drv.newSessions.Load())
	}
	if anchorTurn2Seq != 2 || anchorTurn2Cap != 2 {
		t.Fatalf("anchor Turn 2 options = (seq=%d, cap=%d), want (2, 2)", anchorTurn2Seq, anchorTurn2Cap)
	}
	if !strings.Contains(anchorTurn2Txt, "<candidate-findings>") {
		t.Fatalf("anchor Turn 2 prompt missing <candidate-findings>: %q", anchorTurn2Txt)
	}
	if !anchorTurn1Drv.closed.Load() {
		t.Fatal("expected warm Anchor driver to be cleanly closed after Phase 2")
	}

	var firstPrefix string
	for sid, pfx := range staticPrefixes {
		if pfx == "" {
			t.Fatalf("empty StaticPrefix for %s", sid)
		}
		if firstPrefix == "" {
			firstPrefix = pfx
		} else if pfx != firstPrefix {
			t.Fatalf("StaticPrefix mismatch for %s", sid)
		}
	}

	var digest Digest
	if err := json.Unmarshal(info.Digest, &digest); err != nil {
		t.Fatalf("unmarshal digest: %v", err)
	}
	if !digest.AnchorAdjudicated {
		t.Fatal("digest.AnchorAdjudicated = false, want true")
	}
	if len(digest.ConsensusFindings) != 1 {
		t.Fatalf("ConsensusFindings len = %d, want 1: %+v", len(digest.ConsensusFindings), digest.ConsensusFindings)
	}
	cf := digest.ConsensusFindings[0]
	if cf.AnchorVerdict != "confirmed" || cf.VerificationStatus != VerifyConfirmed || cf.AgreementCount != 2 || cf.Symbol != "(*Store).ValidateToken" || cf.Severity != "P0" {
		t.Fatalf("unexpected ConsensusFinding: %+v", cf)
	}
	if len(digest.RejectedFindings) != 1 {
		t.Fatalf("RejectedFindings len = %d, want 1: %+v", len(digest.RejectedFindings), digest.RejectedFindings)
	}
	rf := digest.RejectedFindings[0]
	if rf.AnchorVerdict != "refuted" || rf.VerificationStatus != VerifyRefuted {
		t.Fatalf("unexpected RejectedFinding: %+v", rf)
	}

	fullInfo, err := h.engine.GetRun(ctx, info.ID, true, 0, 50)
	if err != nil {
		t.Fatalf("GetRun with entries: %v", err)
	}
	statusBySeq := make(map[int64]string, len(fullInfo.Entries))
	for _, e := range fullInfo.Entries {
		statusBySeq[e.Seq] = e.VerificationStatus
	}
	if statusBySeq[realSeq] != VerifyConfirmed || statusBySeq[fpSeq] != VerifyRefuted {
		t.Fatalf("persisted verification statuses: real=%q fp=%q, want confirmed/refuted", statusBySeq[realSeq], statusBySeq[fpSeq])
	}

	seenKinds := make(map[string]int)
	for {
		select {
		case ev := <-sub.C():
			seenKinds[ev.Kind]++
		default:
			goto doneDrain
		}
	}
doneDrain:
	for _, wantKind := range []string{"swarm_updated", "swarm_entry", "swarm_member_delta"} {
		if seenKinds[wantKind] == 0 {
			t.Fatalf("expected EventBus event kind %q, saw %v", wantKind, seenKinds)
		}
	}
}

func TestSwarmAnchorPhase2GracefulDegradation(t *testing.T) {
	ctx := context.Background()
	var h *testSwarmHarness
	h = newTestSwarmHarness(t, func(pctx context.Context, call fakeTurnCall) (acp.SessionPromptResult, error) {
		if strings.HasSuffix(call.SessionID, "-anchor") && call.TurnSeq == 2 {
			return acp.SessionPromptResult{}, errors.New("simulated phase2 timeout")
		}
		if strings.HasSuffix(call.SessionID, "-lens-a") {
			if _, err := h.engine.PostEntry(pctx, call.SessionID, mcp.SwarmEntryInput{
				EntryKind:       EntryFinding,
				Severity:        "P1",
				Category:        "security",
				FilePath:        "pkg/auth.go",
				LineStart:       9,
				Title:           "Literal token compare",
				EvidenceSnippet: `return tok == "secret"`,
			}); err != nil {
				return acp.SessionPromptResult{}, err
			}
		}
		return acp.SessionPromptResult{StopReason: "end_turn", Text: "ok"}, nil
	}, nil)

	info, err := h.engine.StartRun(ctx, mcp.SwarmStartRequest{
		Preset:       "review",
		Goal:         "Check degradation",
		WorktreePath: h.repoDir,
		Wait:         true,
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if info.Status != StatusDone {
		t.Fatalf("status = %q, want %q on phase2 failure degradation", info.Status, StatusDone)
	}
	if info.AnchorAdjudicated {
		t.Fatal("expected AnchorAdjudicated == false when Phase 2 failed")
	}
	var digest Digest
	if err := json.Unmarshal(info.Digest, &digest); err != nil {
		t.Fatalf("unmarshal digest: %v", err)
	}
	if len(digest.ConsensusFindings) != 1 || digest.ConsensusFindings[0].VerificationStatus != VerifyVerified {
		t.Fatalf("expected Phase 1 verified finding preserved, got %+v", digest.ConsensusFindings)
	}
}

func TestSwarmFlexibleWorkerCountAndReviewCap(t *testing.T) {
	ctx := context.Background()
	h := newTestSwarmHarness(t, func(_ context.Context, _ fakeTurnCall) (acp.SessionPromptResult, error) {
		return acp.SessionPromptResult{StopReason: "end_turn", Text: "done"}, nil
	}, nil)

	// Flexible worker_count = 1 and worker_count = 5 succeed on review preset.
	for _, wc := range []int{1, 5} {
		info, err := h.engine.StartRun(ctx, mcp.SwarmStartRequest{
			Preset:        "review",
			Goal:          fmt.Sprintf("Review with %d lenses", wc),
			WorktreePath:  h.repoDir,
			WorkerCount:   intPtr(wc),
			IncludeAnchor: boolPtr(false),
			Wait:          true,
		})
		if err != nil {
			t.Fatalf("StartRun worker_count=%d: %v", wc, err)
		}
		if info.Status != StatusDone {
			t.Fatalf("worker_count=%d status=%q, want done", wc, info.Status)
		}
		if len(info.Members) != wc {
			t.Fatalf("worker_count=%d members=%d, want %d", wc, len(info.Members), wc)
		}
	}

	sixLenses := make([]mcp.SwarmLensSpec, 6)
	for i := range sixLenses {
		sixLenses[i] = mcp.SwarmLensSpec{ID: fmt.Sprintf("l%d", i+1), Title: fmt.Sprintf("L%d", i+1)}
	}

	capCases := []struct {
		name string
		req  mcp.SwarmStartRequest
	}{
		{"review worker_count=6", mcp.SwarmStartRequest{Preset: "review", Goal: "cap", WorkerCount: intPtr(6)}},
		{"final_review worker_count=6", mcp.SwarmStartRequest{Preset: "final_review", Goal: "cap", WorkerCount: intPtr(6)}},
		{"custom+diff_ref worker_count=6", mcp.SwarmStartRequest{Kind: "custom", DiffRef: "HEAD~1..HEAD", Goal: "cap", WorkerCount: intPtr(6)}},
		{"review lenses=6", mcp.SwarmStartRequest{Preset: "review", Goal: "cap", Lenses: sixLenses}},
		{"final_review lenses=6", mcp.SwarmStartRequest{Preset: "final_review", Goal: "cap", Lenses: sixLenses}},
		{"custom+diff_ref lenses=6", mcp.SwarmStartRequest{Kind: "custom", DiffRef: "HEAD~1..HEAD", Goal: "cap", Lenses: sixLenses}},
	}
	beforeRuns, err := h.engine.ListRuns(ctx, false, "", 100)
	if err != nil {
		t.Fatalf("ListRuns before cap checks: %v", err)
	}
	for _, tc := range capCases {
		if _, err := h.engine.StartRun(ctx, tc.req); !errors.Is(err, ErrSwarmCapExceeded) {
			t.Fatalf("%s: err = %v, want ErrSwarmCapExceeded", tc.name, err)
		}
	}

	// Unknown preset and disallowed model must reject with ErrSwarmInvalidSpec and leave DB untouched.
	if _, err := h.engine.StartRun(ctx, mcp.SwarmStartRequest{Preset: "no-such-preset", Goal: "x"}); !errors.Is(err, ErrSwarmInvalidSpec) {
		t.Fatalf("unknown preset err = %v, want ErrSwarmInvalidSpec", err)
	}
	if _, err := h.engine.StartRun(ctx, mcp.SwarmStartRequest{
		Kind: "explore",
		Goal: "x",
		Lenses: []mcp.SwarmLensSpec{{
			ID:     "bad",
			Engine: "eng-primary",
			Model:  "blocked-v1",
		}},
	}); !errors.Is(err, ErrSwarmInvalidSpec) || !errors.Is(err, config.ErrDisallowedModel) {
		t.Fatalf("disallowed model err = %v, want ErrSwarmInvalidSpec+ErrDisallowedModel", err)
	}

	afterRuns, err := h.engine.ListRuns(ctx, false, "", 100)
	if err != nil {
		t.Fatalf("ListRuns after rejections: %v", err)
	}
	if len(afterRuns) != len(beforeRuns) {
		t.Fatalf("rejected StartRuns leaked DB rows: before=%d after=%d", len(beforeRuns), len(afterRuns))
	}
}

func TestSwarmControlAddMemberPhaseAndCapGate(t *testing.T) {
	ctx := context.Background()

	phase1Started := make(chan string, 10)
	phase1Release := make(chan struct{})
	phase2Entered := make(chan struct{}, 1)
	phase2Release := make(chan struct{})

	var (
		mu          sync.Mutex
		lens1Driver *fakeSwarmDriver
	)
	var h *testSwarmHarness
	h = newTestSwarmHarness(t, func(pctx context.Context, call fakeTurnCall) (acp.SessionPromptResult, error) {
		if strings.HasSuffix(call.SessionID, "-anchor") && call.TurnSeq == 2 {
			phase2Entered <- struct{}{}
			select {
			case <-phase2Release:
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "p2 done"}, nil
			case <-pctx.Done():
				return acp.SessionPromptResult{}, pctx.Err()
			}
		}
		if strings.HasSuffix(call.SessionID, "-lens-a") {
			mu.Lock()
			lens1Driver = call.Driver
			mu.Unlock()
		}
		phase1Started <- call.SessionID
		select {
		case <-phase1Release:
		case <-pctx.Done():
			return acp.SessionPromptResult{}, pctx.Err()
		}
		if strings.HasSuffix(call.SessionID, "-lens-a") {
			if _, err := h.engine.PostEntry(pctx, call.SessionID, mcp.SwarmEntryInput{
				EntryKind:       EntryFinding,
				Severity:        "P1",
				Category:        "security",
				FilePath:        "pkg/auth.go",
				LineStart:       9,
				Title:           "Token compare",
				EvidenceSnippet: `return tok == "secret"`,
			}); err != nil {
				return acp.SessionPromptResult{}, err
			}
		}
		return acp.SessionPromptResult{StopReason: "end_turn", Text: "p1 done"}, nil
	}, func(opts *Options, _ *stubQuotaGuard) {
		p := opts.SwarmCfg.Presets["review"]
		p.MaxWorkers = 3
		opts.SwarmCfg.Presets["review"] = p
	})

	info, err := h.engine.StartRun(ctx, mcp.SwarmStartRequest{
		Preset:       "review",
		Goal:         "Test dynamic add_member gating",
		WorktreePath: h.repoDir,
		Wait:         false,
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	// Wait for initial 2 lenses + 1 anchor to start Phase 1.
	for i := 0; i < 3; i++ {
		<-phase1Started
	}

	// Steer lens-a while running.
	if _, err := h.engine.ControlRun(ctx, mcp.SwarmControlRequest{
		RunID:    info.ID,
		Action:   "steer",
		MemberID: "lens-a",
		Text:     "Focus on auth edge cases",
	}); err != nil {
		t.Fatalf("ControlRun steer: %v", err)
	}
	mu.Lock()
	drv := lens1Driver
	mu.Unlock()
	if drv == nil || len(drv.Steers()) != 1 || drv.Steers()[0] != "Focus on auth edge cases" {
		t.Fatalf("expected steer forwarded to lens-a driver, got %v", drv.Steers())
	}

	// add_member #1 succeeds (lensCount 2 -> 3 == cap 3).
	addedInfo, err := h.engine.ControlRun(ctx, mcp.SwarmControlRequest{
		RunID:  info.ID,
		Action: "add_member",
		Member: &mcp.SwarmLensSpec{ID: "lens-extra", Title: "Extra Lens", Role: "fast"},
	})
	if err != nil {
		t.Fatalf("ControlRun add_member #1: %v", err)
	}
	if len(addedInfo.Members) != 4 {
		t.Fatalf("members after add_member #1 = %d, want 4", len(addedInfo.Members))
	}
	<-phase1Started // wait for lens-extra to enter Prompt

	// add_member #2 must fail with ErrSwarmCapExceeded (already at cap 3).
	if _, err := h.engine.ControlRun(ctx, mcp.SwarmControlRequest{
		RunID:  info.ID,
		Action: "add_member",
		Member: &mcp.SwarmLensSpec{ID: "lens-over", Title: "Over Cap"},
	}); !errors.Is(err, ErrSwarmCapExceeded) {
		t.Fatalf("add_member over cap err = %v, want ErrSwarmCapExceeded", err)
	}

	// Release Phase 1 and wait until Anchor enters Phase 2 (phaseAdjudicating).
	close(phase1Release)
	<-phase2Entered

	// add_member during phaseAdjudicating must fail with ErrSwarmPhaseClosed.
	if _, err := h.engine.ControlRun(ctx, mcp.SwarmControlRequest{
		RunID:  info.ID,
		Action: "add_member",
		Member: &mcp.SwarmLensSpec{ID: "lens-late", Title: "Late Lens"},
	}); !errors.Is(err, ErrSwarmPhaseClosed) {
		t.Fatalf("add_member in phaseAdjudicating err = %v, want ErrSwarmPhaseClosed", err)
	}

	// Finish Phase 2 and verify add_member after terminal also returns ErrSwarmPhaseClosed.
	close(phase2Release)
	finalInfo, err := h.engine.WaitRun(ctx, info.ID, 30*time.Second)
	if err != nil {
		t.Fatalf("WaitRun: %v", err)
	}
	if finalInfo.Status != StatusDone {
		t.Fatalf("final status = %q, want done", finalInfo.Status)
	}
	if _, err := h.engine.ControlRun(ctx, mcp.SwarmControlRequest{
		RunID:  info.ID,
		Action: "add_member",
		Member: &mcp.SwarmLensSpec{ID: "lens-post", Title: "Post Terminal"},
	}); !errors.Is(err, ErrSwarmPhaseClosed) {
		t.Fatalf("add_member after terminal err = %v, want ErrSwarmPhaseClosed", err)
	}
}

func TestSwarmCollapsedQuotaFallback(t *testing.T) {
	ctx := context.Background()

	var (
		mu             sync.Mutex
		launchedModels []string
		launchedEngs   []string
		launchedEffs   []string
	)
	h := newTestSwarmHarness(t, func(_ context.Context, call fakeTurnCall) (acp.SessionPromptResult, error) {
		mu.Lock()
		launchedEngs = append(launchedEngs, call.EngineID)
		launchedModels = append(launchedModels, call.ModelID)
		launchedEffs = append(launchedEffs, call.Effort)
		mu.Unlock()
		return acp.SessionPromptResult{StopReason: "end_turn", Text: "fallback ok"}, nil
	}, func(_ *Options, qg *stubQuotaGuard) {
		qg.checks["eng-primary|model-fast"] = struct {
			st  quota.Status
			err error
		}{
			st:  quota.Status{Allowed: false, Bucket: "primary-bucket", Reason: "soft daily limit"},
			err: quota.ErrSoftQuotaFallback,
		}
		qg.policies["eng-primary|model-fast"] = quota.BucketPolicy{
			Bucket:         "primary-bucket",
			SoftDailyLimit: true,
			FallbackEngine: "eng-fallback",
			FallbackModel:  "model-fallback",
			FallbackEffort: "medium",
		}
	})

	info, err := h.engine.StartRun(ctx, mcp.SwarmStartRequest{
		Preset:        "review",
		Goal:          "Verify collapsed quota fallback",
		WorktreePath:  h.repoDir,
		WorkerCount:   intPtr(4),
		IncludeAnchor: boolPtr(false),
		Wait:          true,
	})
	if err != nil {
		t.Fatalf("StartRun with fallback: %v", err)
	}
	if info.Status != StatusDone {
		t.Fatalf("status = %q, want done (err=%q)", info.Status, info.ErrorSummary)
	}
	if len(info.Members) != 2 {
		t.Fatalf("collapsed lens count = %d, want FallbackMaxWorkers=2 (members=%+v)", len(info.Members), info.Members)
	}
	for _, m := range info.Members {
		if m.EngineID != "eng-fallback" || m.ModelID != "model-fallback" || m.Effort != "medium" {
			t.Fatalf("member %s not routed to fallback: engine=%q model=%q effort=%q", m.MemberID, m.EngineID, m.ModelID, m.Effort)
		}
	}
	if len(launchedEngs) != 2 {
		t.Fatalf("launched driver turns = %d, want 2", len(launchedEngs))
	}
	for i := range launchedEngs {
		if launchedEngs[i] != "eng-fallback" || launchedModels[i] != "model-fallback" || launchedEffs[i] != "medium" {
			t.Fatalf("launched[%d] = (%s, %s, %s), want (eng-fallback, model-fallback, medium)", i, launchedEngs[i], launchedModels[i], launchedEffs[i])
		}
	}
}

func TestSwarmMechanicalVerifierSymbolClusteringAndDrift(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	initTestGitRepo(t, repoDir)

	outsidePath := filepath.Join(tmp, "outside.txt")
	writeTestFile(t, outsidePath, "secret outside content\n")

	writeTestFile(t, filepath.Join(repoDir, "pkg", "router.go"), `package pkg

type Router struct {
	limit int
}

const DefaultLimit = 10

func (r *Router) Dispatch(path string) int {
	if path == "" {
		return 0
	}
	return r.limit
}
`)
	if err := os.Symlink(outsidePath, filepath.Join(repoDir, "pkg", "escape_link.txt")); err != nil {
		t.Fatalf("symlink escape_link.txt: %v", err)
	}
	runGitStrict(t, repoDir, "add", "pkg/router.go")
	runGitStrict(t, repoDir, "commit", "-m", "add router")

	preSctx := BuildSharedContext(ctx, repoDir, "")

	run := RunRow{
		ID:           "run-synth-1",
		WorktreePath: repoDir,
		Status:       StatusDone,
		Quorum:       2,
	}
	members := []MemberRow{
		{RunID: run.ID, MemberID: "m1", RoleKind: RoleLens, Status: MemberDone, InputTokens: 1000, CachedInputTokens: 600, EstCostUSD: 0.12},
		{RunID: run.ID, MemberID: "m2", RoleKind: RoleLens, Status: MemberDone, InputTokens: 1000, CachedInputTokens: 400, EstCostUSD: 0.08},
	}
	entries := []mcp.SwarmBoardEntry{
		{
			Seq: 1, RunID: run.ID, MemberID: "m1", EntryKind: EntryFinding,
			Severity: "P2", Category: "bug", FilePath: "pkg/router.go",
			LineStart: 10, LineEnd: 11, Title: "Empty path handling",
			Detail: "Returns zero without error", EvidenceSnippet: "if   path == \"\" {\n\treturn 0", Confidence: "medium",
		},
		{
			Seq: 2, RunID: run.ID, MemberID: "m2", EntryKind: EntryFinding,
			Severity: "P0", Category: "BUG", FilePath: "pkg/router.go",
			LineStart: 13, LineEnd: 13, Title: "Missing guard in Dispatch",
			Detail: "Detailed explanation of Dispatch bug", EvidenceSnippet: "return r.limit", SuggestedFix: "Validate limit > 0", Confidence: "high",
		},
		{
			Seq: 3, RunID: run.ID, MemberID: "m1", EntryKind: EntryFinding,
			Severity: "P1", Category: "config", FilePath: "pkg/router.go",
			LineStart: 7, Title: "Snippet mismatch finding",
			EvidenceSnippet: "nonexistentCodeLine()",
		},
		{
			Seq: 4, RunID: run.ID, MemberID: "m1", EntryKind: EntryFinding,
			Severity: "P1", Category: "sec", FilePath: "../outside.txt",
			LineStart: 1, Title: "Traversal attempt", EvidenceSnippet: "secret outside",
		},
		{
			Seq: 5, RunID: run.ID, MemberID: "m2", EntryKind: EntryFinding,
			Severity: "P1", Category: "sec", FilePath: outsidePath,
			LineStart: 1, Title: "Absolute outside path", EvidenceSnippet: "secret outside",
		},
		{
			Seq: 6, RunID: run.ID, MemberID: "m2", EntryKind: EntryFinding,
			Severity: "P1", Category: "sec", FilePath: "pkg/escape_link.txt",
			LineStart: 1, Title: "Symlink escape", EvidenceSnippet: "secret outside",
		},
		{
			Seq: 7, RunID: run.ID, MemberID: "m1", EntryKind: EntryNote,
			Title: "Checked router", Detail: "Reviewed all handlers.",
		},
		{
			Seq: 8, RunID: run.ID, MemberID: "m1", EntryKind: EntryQuestion,
			Title: "Is zero limit valid?",
		},
		{
			Seq: 9, RunID: run.ID, MemberID: "m2", EntryKind: EntryAnswer,
			Title: "Answer seq:8", Detail: "No, zero limit disables routing.",
		},
		{
			Seq: 10, RunID: run.ID, MemberID: "m2", EntryKind: EntryQuestion,
			Title: "Should Dispatch accept context?",
		},
	}

	// Mutate tracked file after preSctx to trigger workspace drift detection.
	writeTestFile(t, filepath.Join(repoDir, "pkg", "auth.go"), "package pkg\n// mutated during swarm\n")

	digest, verMap := SynthesizeDigest(ctx, run, members, entries, preSctx)

	if verMap[1] != VerifyVerified || verMap[2] != VerifyVerified {
		t.Fatalf("entries 1,2 statuses = (%q, %q), want verified/verified", verMap[1], verMap[2])
	}
	if verMap[3] != VerifySnippetMismatch {
		t.Fatalf("entry 3 status = %q, want %q", verMap[3], VerifySnippetMismatch)
	}
	for _, seq := range []int64{4, 5, 6} {
		if verMap[seq] != VerifyFileMissing {
			t.Fatalf("entry %d status = %q, want %q", seq, verMap[seq], VerifyFileMissing)
		}
	}
	if len(digest.ConsensusFindings) != 1 {
		t.Fatalf("ConsensusFindings len = %d, want 1: %+v", len(digest.ConsensusFindings), digest.ConsensusFindings)
	}
	cf := digest.ConsensusFindings[0]
	if cf.Symbol != "(*Router).Dispatch" || cf.AgreementCount != 2 || cf.Severity != "P0" || cf.SuggestedFix != "Validate limit > 0" {
		t.Fatalf("unexpected clustered ConsensusFinding: %+v", cf)
	}
	if len(digest.RejectedFindings) != 4 {
		t.Fatalf("RejectedFindings len = %d, want 4: %+v", len(digest.RejectedFindings), digest.RejectedFindings)
	}
	foundMismatchSym := false
	for _, rf := range digest.RejectedFindings {
		if rf.VerificationStatus == VerifySnippetMismatch && rf.Symbol == "DefaultLimit" {
			foundMismatchSym = true
		}
	}
	if !foundMismatchSym {
		t.Fatalf("expected snippet_mismatch rejected finding with ValueSpec symbol DefaultLimit, got %+v", digest.RejectedFindings)
	}
	if len(digest.Notes) != 1 {
		t.Fatalf("Notes len = %d, want 1: %v", len(digest.Notes), digest.Notes)
	}
	if len(digest.OpenQuestions) != 1 || !strings.Contains(digest.OpenQuestions[0], "Dispatch accept context") {
		t.Fatalf("OpenQuestions = %v, want only unanswered seq 10", digest.OpenQuestions)
	}
	if !digest.WorkspaceDrifted || digest.DriftWarning == "" {
		t.Fatalf("expected WorkspaceDrifted=true with non-empty DriftWarning, got drifted=%v warn=%q", digest.WorkspaceDrifted, digest.DriftWarning)
	}
	if digest.CacheHitRatio != 0.5 || digest.EstCostUSD != 0.20 {
		t.Fatalf("metrics = (cache=%.2f cost=%.2f), want (0.50, 0.20)", digest.CacheHitRatio, digest.EstCostUSD)
	}
}

func TestSwarmQuorumPartialDoneAndLifecycle(t *testing.T) {
	ctx := context.Background()

	t.Run("quorum_partial_done_and_failed", func(t *testing.T) {
		h := newTestSwarmHarness(t, func(_ context.Context, call fakeTurnCall) (acp.SessionPromptResult, error) {
			if strings.HasSuffix(call.SessionID, "-fail-1") || strings.HasSuffix(call.SessionID, "-fail-2") {
				return acp.SessionPromptResult{}, errors.New("simulated member error")
			}
			return acp.SessionPromptResult{StopReason: "end_turn", Text: "ok"}, nil
		}, nil)

		partialInfo, err := h.engine.StartRun(ctx, mcp.SwarmStartRequest{
			Kind:          "explore",
			Goal:          "Quorum partial test",
			WorktreePath:  h.repoDir,
			IncludeAnchor: boolPtr(false),
			Quorum:        2,
			Lenses: []mcp.SwarmLensSpec{
				{ID: "ok-1", Title: "OK 1"},
				{ID: "ok-2", Title: "OK 2"},
				{ID: "fail-1", Title: "Fail 1"},
			},
			Wait: true,
		})
		if err != nil {
			t.Fatalf("StartRun partial_done: %v", err)
		}
		if partialInfo.Status != StatusPartialDone {
			t.Fatalf("status = %q, want %q", partialInfo.Status, StatusPartialDone)
		}
		var partialDigest Digest
		if err := json.Unmarshal(partialInfo.Digest, &partialDigest); err != nil {
			t.Fatalf("unmarshal partial digest: %v", err)
		}
		if partialDigest.DoneCount != 2 || partialDigest.FailedCount != 1 {
			t.Fatalf("partial counts = (done=%d failed=%d), want (2, 1)", partialDigest.DoneCount, partialDigest.FailedCount)
		}

		failedInfo, err := h.engine.StartRun(ctx, mcp.SwarmStartRequest{
			Kind:          "explore",
			Goal:          "Below quorum test",
			WorktreePath:  h.repoDir,
			IncludeAnchor: boolPtr(false),
			Quorum:        2,
			Lenses: []mcp.SwarmLensSpec{
				{ID: "ok-1", Title: "OK 1"},
				{ID: "fail-1", Title: "Fail 1"},
				{ID: "fail-2", Title: "Fail 2"},
			},
			Wait: true,
		})
		if err != nil {
			t.Fatalf("StartRun failed: %v", err)
		}
		if failedInfo.Status != StatusFailed {
			t.Fatalf("below-quorum status = %q, want %q", failedInfo.Status, StatusFailed)
		}
	})

	t.Run("recover_interrupted_sweep_and_delete", func(t *testing.T) {
		h := newTestSwarmHarness(t, func(_ context.Context, _ fakeTurnCall) (acp.SessionPromptResult, error) {
			return acp.SessionPromptResult{StopReason: "end_turn", Text: "ok"}, nil
		}, func(opts *Options, _ *stubQuotaGuard) {
			opts.SwarmCfg.RetentionHours = 24
		})

		now := h.clock.Now().Unix()
		if err := h.engine.store.CreateRun(ctx, RunRow{
			ID:        "run-interrupted",
			Kind:      "explore",
			Title:     "Interrupted Run",
			Goal:      "Interrupted goal",
			Status:    StatusRunning,
			Quorum:    1,
			CreatedAt: now,
			StartedAt: &now,
		}, []MemberRow{
			{RunID: "run-interrupted", MemberID: "m1", Title: "M1", RoleKind: RoleLens, EngineID: "eng-primary", ModelID: "model-fast", Status: MemberRunning},
		}); err != nil {
			t.Fatalf("seed interrupted run: %v", err)
		}

		recovered, err := h.engine.RecoverInterrupted(ctx)
		if err != nil {
			t.Fatalf("RecoverInterrupted: %v", err)
		}
		if recovered != 1 {
			t.Fatalf("RecoverInterrupted = %d, want 1", recovered)
		}
		recInfo, err := h.engine.GetRun(ctx, "run-interrupted", false, 0, 0)
		if err != nil {
			t.Fatalf("GetRun recovered: %v", err)
		}
		if recInfo.Status != StatusFailed || !strings.Contains(recInfo.ErrorSummary, "interrupted") {
			t.Fatalf("recovered run = (%q, %q), want failed+interrupted", recInfo.Status, recInfo.ErrorSummary)
		}
		if len(recInfo.Members) != 1 || recInfo.Members[0].Status != MemberFailed {
			t.Fatalf("recovered member = %+v, want failed", recInfo.Members)
		}

		// Advance clock 25h so run-interrupted expires, create a fresh run, and sweep.
		h.clock.Advance(25 * time.Hour)
		freshInfo, err := h.engine.StartRun(ctx, mcp.SwarmStartRequest{
			Kind:          "explore",
			Goal:          "Fresh run kept after sweep",
			WorktreePath:  h.repoDir,
			WorkerCount:   intPtr(1),
			IncludeAnchor: boolPtr(false),
			Wait:          true,
		})
		if err != nil {
			t.Fatalf("StartRun fresh: %v", err)
		}
		pruned, err := h.engine.SweepExpiredRuns(ctx)
		if err != nil {
			t.Fatalf("SweepExpiredRuns: %v", err)
		}
		if pruned != 1 {
			t.Fatalf("SweepExpiredRuns = %d, want 1", pruned)
		}
		if _, err := h.engine.GetRun(ctx, "run-interrupted", false, 0, 0); !errors.Is(err, ErrSwarmNotFound) {
			t.Fatalf("expected ErrSwarmNotFound for pruned run, got %v", err)
		}
		if err := h.engine.DeleteRun(ctx, freshInfo.ID); err != nil {
			t.Fatalf("DeleteRun fresh: %v", err)
		}
		if err := h.engine.DeleteRun(ctx, freshInfo.ID); !errors.Is(err, ErrSwarmNotFound) {
			t.Fatalf("DeleteRun missing err = %v, want ErrSwarmNotFound", err)
		}
	})

	t.Run("cancel_by_origin_cancel_all_and_shutdown", func(t *testing.T) {
		started := make(chan string, 10)
		release := make(chan struct{})

		h := newTestSwarmHarness(t, func(pctx context.Context, call fakeTurnCall) (acp.SessionPromptResult, error) {
			started <- call.SessionID
			select {
			case <-release:
				return acp.SessionPromptResult{StopReason: "end_turn", Text: "released"}, nil
			case <-pctx.Done():
				return acp.SessionPromptResult{}, pctx.Err()
			}
		}, nil)

		now := h.clock.Now().Unix()
		seedTestSession(t, h.dbStore, "sess-a", h.repoDir, now)
		seedTestSession(t, h.dbStore, "sess-b", h.repoDir, now)

		runA, err := h.engine.StartRun(ctx, mcp.SwarmStartRequest{
			OriginSessionID: "sess-a",
			Kind:            "explore",
			Goal:            "Origin A run",
			WorktreePath:    h.repoDir,
			WorkerCount:     intPtr(1),
			IncludeAnchor:   boolPtr(false),
			Wait:            false,
		})
		if err != nil {
			t.Fatalf("StartRun A: %v", err)
		}
		runB, err := h.engine.StartRun(ctx, mcp.SwarmStartRequest{
			OriginSessionID: "sess-b",
			Kind:            "explore",
			Goal:            "Origin B run",
			WorktreePath:    h.repoDir,
			WorkerCount:     intPtr(1),
			IncludeAnchor:   boolPtr(false),
			Wait:            false,
		})
		if err != nil {
			t.Fatalf("StartRun B: %v", err)
		}
		<-started
		<-started
		if got := h.engine.ActiveRunCount(); got != 2 {
			t.Fatalf("ActiveRunCount = %d, want 2", got)
		}

		if n := h.engine.CancelByOriginSession(ctx, "sess-a"); n != 1 {
			t.Fatalf("CancelByOriginSession(sess-a) = %d, want 1", n)
		}
		infoA, err := h.engine.WaitRun(ctx, runA.ID, 15*time.Second)
		if err != nil {
			t.Fatalf("WaitRun A: %v", err)
		}
		if infoA.Status != StatusCanceled {
			t.Fatalf("runA status = %q, want %q", infoA.Status, StatusCanceled)
		}
		if got := h.engine.ActiveRunCount(); got != 1 {
			t.Fatalf("ActiveRunCount after canceling sess-a = %d, want 1", got)
		}

		if n := h.engine.CancelAll(ctx); n != 1 {
			t.Fatalf("CancelAll = %d, want 1", n)
		}
		infoB, err := h.engine.WaitRun(ctx, runB.ID, 15*time.Second)
		if err != nil {
			t.Fatalf("WaitRun B: %v", err)
		}
		if infoB.Status != StatusCanceled {
			t.Fatalf("runB status = %q, want %q", infoB.Status, StatusCanceled)
		}

		// Launch one more run and test Shutdown drains cleanly and blocks subsequent StartRun.
		runC, err := h.engine.StartRun(ctx, mcp.SwarmStartRequest{
			Kind:          "explore",
			Goal:          "Shutdown drain run",
			WorktreePath:  h.repoDir,
			WorkerCount:   intPtr(1),
			IncludeAnchor: boolPtr(false),
			Wait:          false,
		})
		if err != nil {
			t.Fatalf("StartRun C: %v", err)
		}
		<-started
		if err := h.engine.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		if got := h.engine.ActiveRunCount(); got != 0 {
			t.Fatalf("ActiveRunCount after Shutdown = %d, want 0", got)
		}
		infoC, err := h.engine.GetRun(ctx, runC.ID, false, 0, 0)
		if err != nil {
			t.Fatalf("GetRun C after Shutdown: %v", err)
		}
		if infoC.Status != StatusCanceled {
			t.Fatalf("runC status after Shutdown = %q, want %q", infoC.Status, StatusCanceled)
		}
		if _, err := h.engine.StartRun(ctx, mcp.SwarmStartRequest{Kind: "explore", Goal: "after shutdown"}); err == nil {
			t.Fatal("expected StartRun after Shutdown to fail")
		}
		close(release)
	})
}
