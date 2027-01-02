package swarm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/glob"
	"github.com/AttODao/ace-lab/internal/mcp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/policy"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/AttODao/ace-lab/internal/quota"
	"github.com/oklog/ulid/v2"
)

const (
	// Wall-clock caps are opt-in only: swarm workers are already bounded by
	// max_tool_steps, max_cost_usd, and the engine activity_timeout_s, so a
	// zero default leaves turns unbounded unless a caller pins a timeout.
	defaultMemberTimeout   = time.Duration(0)
	defaultAnchorTimeout   = time.Duration(0)
	defaultPhase2Timeout   = time.Duration(0)
	memberDeltaThrottle    = 120 * time.Millisecond
	defaultFallbackMaxLens = 2
	maxMemberPreviewBytes  = 512
	maxMemberSummaryBytes  = 4096
	maxMemberErrBytes      = 1024
	teardownDBTimeout      = 15 * time.Second
	// anchorPhase2MaxToolSteps is the MCP read/tool budget for the Anchor Phase 2
	// adjudication turn. Phase 2 must re-read the cited evidence for every candidate
	// finding and post one adjudication per finding, so 8 steps leave headroom for
	// verification plus posting instead of timing out mid-adjudication.
	anchorPhase2MaxToolSteps = 8
)

var _ mcp.SwarmController = (*SwarmEngine)(nil)

type runPhase int

const (
	phaseRunningMembers runPhase = iota
	phaseAdjudicating
	phaseSynthesizing
	phaseTerminal
)

// Options configures a SwarmEngine instance.
type Options struct {
	DB                   *db.Store
	Store                *Store
	ACP                  *acp.WorkerManager
	MCP                  *mcp.Server
	Policy               *policy.Broker
	ValidateWorktreePath func(path string) error
	Quota                quota.Guard
	Bus                  *notify.EventBus
	SwarmCfg             config.SwarmConfig
	Engines              config.EnginesConfig
	Routing              config.RoutingConfig
	Profiles             map[string]config.ModelBehaviorProfile
	// SettingsProvider returns the live user settings used to resolve feature-slot
	// model overrides (review / swarm_lens). Nil disables feature-slot resolution.
	SettingsProvider func() config.UserSettings
	// ProfileProvider returns the live behavior profile map. When non-nil it takes
	// precedence over Profiles for every read-only profile resolution.
	ProfileProvider     func() map[string]config.ModelBehaviorProfile
	ResolveProjectPath  func(projectID string) string
	BaseStaticPrefix    string
	StaticPrefixBuilder func(projectID, worktreePath string, profile config.ModelBehaviorProfile) string
	RuntimeDir          string
	SteerDir            string
	ACECommand          string
	IPCSock             string
	IPCToken            string
	SkillsAddDir        string
	KnowledgeDir        string
	VendorSkillsDir     string
	Clock               config.Clock
	// ChildSlotCapacity reports the currently free ACP child subprocess slots so the
	// engine can adaptively clamp an omitted default lens worker count on acp_stdio engines.
	ChildSlotCapacity func() int
}

// SwarmEngine orchestrates read-only multi-agent swarms over ACP and MCP with
// SQLite persistence, zero-token pre-hydration, collapsed quota fallback,
// warm anchor phase-2 adjudication, and deterministic digest synthesis.
type SwarmEngine struct {
	store                *Store
	acp                  *acp.WorkerManager
	mcp                  *mcp.Server
	policy               *policy.Broker
	validateWorktreePath func(path string) error
	quota                quota.Guard
	bus                  *notify.EventBus
	swarmCfg             config.SwarmConfig
	engines              config.EnginesConfig
	routing              config.RoutingConfig
	profiles             map[string]config.ModelBehaviorProfile
	settingsProvider     func() config.UserSettings
	profileProvider      func() map[string]config.ModelBehaviorProfile
	resolveProjectPath   func(projectID string) string
	baseStaticPrefix     string
	staticPrefixBuilder  func(projectID, worktreePath string, profile config.ModelBehaviorProfile) string
	runtimeDir           string
	steerDir             string
	aceCommand           string
	ipcSock              string
	ipcToken             string
	skillsAddDir         string
	knowledgeDir         string
	vendorSkillsDir      string
	clock                config.Clock
	childSlotCapacity    func() int

	mu             sync.Mutex
	shuttingDown   atomic.Bool
	active         map[string]*activeRun
	memberSessions map[string]*activeMemberRef
}

type resolvedMemberPlan struct {
	spec       mcp.SwarmLensSpec
	memberID   string
	title      string
	roleKind   string
	roleID     config.RoleID
	engineID   string
	engineSpec config.EngineSpec
	modelID    string
	effort     string
	profileID  string
	profile    config.ModelBehaviorProfile
	maxSteps   int
	rerouted   bool
	noFallback bool
	fallbacks  []acp.FallbackCandidate
}

type activeMemberRef struct {
	run             *activeRun
	runID           string
	memberID        string
	roleKind        string
	isolationMode   string
	originSessionID string
}

type activeMember struct {
	mu                       sync.Mutex
	plan                     resolvedMemberPlan
	sessionID                string
	cancel                   context.CancelFunc
	canceled                 bool
	status                   string
	phase                    string
	toolCalls                int
	postedEntries            int
	seenToolIDs              map[string]struct{}
	textPreview              string
	reasoningPreview         string
	inputTokens              int64
	cachedInputTokens        int64
	outputTokens             int64
	estCostUSD               float64
	turnStreamedInputTokens  int64
	turnStreamedCachedTokens int64
	turnStreamedOutputTokens int64
	turnStreamedCostUSD      float64
	summaryText              string
	errorSummary             string
	startedAt                *int64
	finishedAt               *int64
	lastDeltaSentAt          time.Time
}

type activeRun struct {
	id                  string
	originSessionID     string
	primaryProjectID    *string
	kind                string
	preset              string
	isolationMode       string
	title               string
	goal                string
	lang                string
	worktreePath        string
	diffRef             string
	anchorAdjudicates   bool
	isReview            bool
	quorum              int
	maxCostUSD          float64
	defaultMaxToolSteps int
	effectiveMaxCap     int
	fallbackMaxWorkers  int
	memberTimeout       time.Duration
	anchorTimeout       time.Duration
	explicitTimeout     bool
	preSctx             SharedContext
	runCtx              context.Context
	runCancel           context.CancelFunc
	doneCh              chan struct{}
	memberFinishedCh    chan struct{}
	memberWG            sync.WaitGroup

	mu                    sync.Mutex
	phase                 runPhase
	canceled              bool
	costExceeded          bool
	sharedStaticPrefixes  map[string]string
	members               map[string]*activeMember
	memberOrder           []string
	reroutedFallbackCount int
	nextAutoLensSeq       int
	pendingPhase1         int
	anchorID              string
	anchorSessionID       string
	anchorSucceeded       bool
	anchorUnpin           func()
	anchorCleanup         func()
	totalCostUSD          float64
}

// NewSwarmEngine constructs a SwarmEngine from opts.
func NewSwarmEngine(opts Options) *SwarmEngine {
	clk := opts.Clock
	if clk == nil {
		clk = config.RealClock{}
	}
	st := opts.Store
	if st == nil && opts.DB != nil {
		st = NewStore(opts.DB, clk)
	}
	defCfg := config.DefaultSwarmConfig()
	scfg := opts.SwarmCfg
	if scfg.MaxWorkersPerSwarm <= 0 {
		scfg.MaxWorkersPerSwarm = defCfg.MaxWorkersPerSwarm
	}
	if scfg.MaxReviewWorkers <= 0 {
		scfg.MaxReviewWorkers = defCfg.MaxReviewWorkers
	}
	if scfg.MaxReviewWorkers > MaxReviewWorkersHardCap {
		scfg.MaxReviewWorkers = MaxReviewWorkersHardCap
	}
	if scfg.DefaultTimeoutS < 0 {
		scfg.DefaultTimeoutS = 0
	}
	if scfg.AnchorTimeoutS < 0 {
		scfg.AnchorTimeoutS = 0
	}
	if scfg.DefaultMaxToolSteps <= 0 {
		scfg.DefaultMaxToolSteps = defCfg.DefaultMaxToolSteps
	}
	if scfg.Phase2TimeoutSec < 0 {
		scfg.Phase2TimeoutSec = 0
	}
	if scfg.DefaultMaxCostUSD <= 0 {
		scfg.DefaultMaxCostUSD = defCfg.DefaultMaxCostUSD
	}
	if scfg.RetentionHours <= 0 {
		scfg.RetentionHours = defCfg.RetentionHours
	}
	if scfg.MaxRetainedRuns <= 0 {
		scfg.MaxRetainedRuns = defCfg.MaxRetainedRuns
	}
	if opts.SwarmCfg.Presets != nil {
		scfg.Presets = make(map[string]config.SwarmPresetConfig, len(opts.SwarmCfg.Presets))
		for k, v := range opts.SwarmCfg.Presets {
			scfg.Presets[k] = v
		}
	}

	profiles := make(map[string]config.ModelBehaviorProfile, len(opts.Profiles))
	for k, v := range opts.Profiles {
		profiles[k] = cloneProfile(v)
	}

	return &SwarmEngine{
		store:                st,
		acp:                  opts.ACP,
		mcp:                  opts.MCP,
		policy:               opts.Policy,
		validateWorktreePath: opts.ValidateWorktreePath,
		quota:                opts.Quota,
		bus:                  opts.Bus,
		swarmCfg:             scfg,
		engines:              opts.Engines,
		routing:              opts.Routing,
		profiles:             profiles,
		settingsProvider:     opts.SettingsProvider,
		profileProvider:      opts.ProfileProvider,
		resolveProjectPath:   opts.ResolveProjectPath,
		baseStaticPrefix:     opts.BaseStaticPrefix,
		staticPrefixBuilder:  opts.StaticPrefixBuilder,
		runtimeDir:           strings.TrimSpace(opts.RuntimeDir),
		steerDir:             strings.TrimSpace(opts.SteerDir),
		aceCommand:           strings.TrimSpace(opts.ACECommand),
		ipcSock:              strings.TrimSpace(opts.IPCSock),
		ipcToken:             strings.TrimSpace(opts.IPCToken),
		skillsAddDir:         strings.TrimSpace(opts.SkillsAddDir),
		knowledgeDir:         strings.TrimSpace(opts.KnowledgeDir),
		vendorSkillsDir:      strings.TrimSpace(opts.VendorSkillsDir),
		clock:                clk,
		childSlotCapacity:    opts.ChildSlotCapacity,
		active:               make(map[string]*activeRun),
		memberSessions:       make(map[string]*activeMemberRef),
	}
}

func (e *SwarmEngine) isShuttingDown() bool {
	return e != nil && e.shuttingDown.Load()
}

func (ar *activeRun) currentPhase() runPhase {
	ar.mu.Lock()
	defer ar.mu.Unlock()
	return ar.phase
}

func (ar *activeRun) isCanceled() bool {
	ar.mu.Lock()
	defer ar.mu.Unlock()
	return ar.canceled
}

func (ar *activeRun) isCostExceeded() bool {
	ar.mu.Lock()
	defer ar.mu.Unlock()
	return ar.costExceeded
}

func (ar *activeRun) signalMemberDone() {
	select {
	case ar.memberFinishedCh <- struct{}{}:
	default:
	}
}

// StartRun validates req, resolves preset/members/quota fallback, pre-hydrates shared context,
// persists swarm_runs and swarm_members, launches members asynchronously, and optionally waits.
func (e *SwarmEngine) StartRun(ctx context.Context, req mcp.SwarmStartRequest) (mcp.SwarmRunInfo, error) {
	if e == nil || e.store == nil {
		return mcp.SwarmRunInfo{}, errors.New("swarm: engine store not configured")
	}
	if e.acp == nil {
		return mcp.SwarmRunInfo{}, errors.New("swarm: acp worker manager not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if e.isShuttingDown() {
		return mcp.SwarmRunInfo{}, errors.New("swarm: engine is shutting down")
	}

	goal := strings.TrimSpace(req.Goal)
	if goal == "" {
		return mcp.SwarmRunInfo{}, fmt.Errorf("%w: goal is required", ErrSwarmInvalidSpec)
	}
	if req.TimeoutSec < 0 || req.Quorum < 0 {
		return mcp.SwarmRunInfo{}, fmt.Errorf("%w: timeout_sec and quorum must be >= 0", ErrSwarmInvalidSpec)
	}
	if math.IsNaN(req.MaxCostUSD) || math.IsInf(req.MaxCostUSD, 0) || req.MaxCostUSD < 0 {
		return mcp.SwarmRunInfo{}, fmt.Errorf("%w: max_cost_usd must be finite and >= 0", ErrSwarmInvalidSpec)
	}

	presetName := strings.TrimSpace(req.Preset)
	var presetCfg config.SwarmPresetConfig
	hasPreset := false
	if presetName != "" {
		p, ok := e.swarmCfg.Presets[presetName]
		if !ok {
			return mcp.SwarmRunInfo{}, fmt.Errorf("%w: unknown preset %q", ErrSwarmInvalidSpec, presetName)
		}
		presetCfg = p
		hasPreset = true
	}

	diffRef := strings.TrimSpace(req.DiffRef)
	kind := strings.TrimSpace(req.Kind)
	if kind == "" && hasPreset {
		kind = strings.TrimSpace(presetCfg.Kind)
	}
	if kind == "" {
		if diffRef != "" {
			kind = "review"
		} else {
			kind = "custom"
		}
	}
	switch kind {
	case "explore", "plan", "review", "custom":
	default:
		return mcp.SwarmRunInfo{}, fmt.Errorf("%w: invalid kind %q", ErrSwarmInvalidSpec, kind)
	}

	isolationMode := strings.TrimSpace(req.IsolationMode)
	if isolationMode == "" && hasPreset {
		isolationMode = strings.TrimSpace(presetCfg.IsolationMode)
	}
	if isolationMode == "" {
		if kind == "review" {
			isolationMode = IsolationBlind
		} else {
			isolationMode = IsolationSharedBoard
		}
	}
	switch isolationMode {
	case IsolationBlind, IsolationSharedBoard:
	default:
		return mcp.SwarmRunInfo{}, fmt.Errorf("%w: invalid isolation_mode %q", ErrSwarmInvalidSpec, isolationMode)
	}

	includeAnchor := false
	switch {
	case req.IncludeAnchor != nil:
		includeAnchor = *req.IncludeAnchor
	case req.Anchor != nil:
		includeAnchor = true
	case req.AnchorAdjudicates != nil && *req.AnchorAdjudicates:
		includeAnchor = true
	case hasPreset && presetCfg.IncludeAnchor != nil:
		// An explicit preset include_anchor decides whether the preset anchor runs
		// next to the lenses, even when the preset declares an anchor template.
		includeAnchor = *presetCfg.IncludeAnchor
	case hasPreset && presetCfg.Anchor != nil:
		// Legacy presets without include_anchor keep shipping their anchor.
		includeAnchor = true
	}

	anchorAdjudicates := false
	if req.AnchorAdjudicates != nil {
		anchorAdjudicates = *req.AnchorAdjudicates
	} else if hasPreset {
		anchorAdjudicates = presetCfg.AnchorAdjudicates
	}
	// A disabled anchor cannot adjudicate, so drop the adjudication flag before it
	// can widen the run into a review swarm.
	if !includeAnchor {
		anchorAdjudicates = false
	}

	isReview := IsReviewSwarm(presetName, kind, diffRef, isolationMode, anchorAdjudicates)

	effectiveMaxCap := e.swarmCfg.MaxWorkersPerSwarm
	if effectiveMaxCap <= 0 {
		effectiveMaxCap = 6
	}
	if hasPreset && presetCfg.MaxWorkers > 0 && presetCfg.MaxWorkers < effectiveMaxCap {
		effectiveMaxCap = presetCfg.MaxWorkers
	}
	if isReview {
		reviewCap := e.swarmCfg.MaxReviewWorkers
		if reviewCap <= 0 || reviewCap > MaxReviewWorkersHardCap {
			reviewCap = MaxReviewWorkersHardCap
		}
		if reviewCap < effectiveMaxCap {
			effectiveMaxCap = reviewCap
		}
	}

	anchorCount := 0
	if includeAnchor {
		anchorCount = 1
	}
	if anchorCount > effectiveMaxCap {
		return mcp.SwarmRunInfo{}, fmt.Errorf("%w: anchor requires 1 slot but cap is %d", ErrSwarmCapExceeded, effectiveMaxCap)
	}

	if req.WorkerCount != nil {
		if *req.WorkerCount < 1 {
			return mcp.SwarmRunInfo{}, fmt.Errorf("%w: worker_count must be >= 1", ErrSwarmInvalidSpec)
		}
		if *req.WorkerCount+anchorCount > effectiveMaxCap {
			return mcp.SwarmRunInfo{}, fmt.Errorf("%w: total workers %d (%d lenses + %d anchor) exceeds cap %d", ErrSwarmCapExceeded, *req.WorkerCount+anchorCount, *req.WorkerCount, anchorCount, effectiveMaxCap)
		}
	}
	if len(req.Lenses)+anchorCount > effectiveMaxCap {
		return mcp.SwarmRunInfo{}, fmt.Errorf("%w: total workers %d (%d lenses + %d anchor) exceeds cap %d", ErrSwarmCapExceeded, len(req.Lenses)+anchorCount, len(req.Lenses), anchorCount, effectiveMaxCap)
	}
	if len(req.WorkerExtras)+anchorCount > effectiveMaxCap {
		return mcp.SwarmRunInfo{}, fmt.Errorf("%w: total workers %d (%d worker_extras + %d anchor) exceeds cap %d", ErrSwarmCapExceeded, len(req.WorkerExtras)+anchorCount, len(req.WorkerExtras), anchorCount, effectiveMaxCap)
	}
	if len(req.WorkerExtras) > 0 {
		seenExtraIDs := make(map[string]bool, len(req.WorkerExtras))
		for _, we := range req.WorkerExtras {
			id := strings.TrimSpace(we.ID)
			if id == "" {
				continue
			}
			if seenExtraIDs[id] {
				return mcp.SwarmRunInfo{}, fmt.Errorf("%w: duplicate worker_extras id %q", ErrSwarmInvalidSpec, id)
			}
			seenExtraIDs[id] = true
		}
		if req.Anchor != nil {
			if aid := strings.TrimSpace(req.Anchor.ID); aid != "" && seenExtraIDs[aid] {
				return mcp.SwarmRunInfo{}, fmt.Errorf("%w: anchor id %q duplicates a worker_extras id", ErrSwarmInvalidSpec, aid)
			}
		}
	}

	memberTimeout := time.Duration(0)
	switch {
	case req.TimeoutSec > 0:
		memberTimeout = time.Duration(req.TimeoutSec) * time.Second
	case hasPreset && presetCfg.TimeoutS > 0:
		memberTimeout = time.Duration(presetCfg.TimeoutS) * time.Second
	case e.swarmCfg.DefaultTimeoutS > 0:
		memberTimeout = time.Duration(e.swarmCfg.DefaultTimeoutS) * time.Second
	}

	anchorTimeout := time.Duration(0)
	if e.swarmCfg.AnchorTimeoutS > 0 {
		anchorTimeout = time.Duration(e.swarmCfg.AnchorTimeoutS) * time.Second
	}

	maxCostUSD := e.swarmCfg.DefaultMaxCostUSD
	if req.MaxCostUSD > 0 {
		maxCostUSD = req.MaxCostUSD
	} else if hasPreset && presetCfg.MaxCostUSD > 0 {
		maxCostUSD = presetCfg.MaxCostUSD
	}
	if maxCostUSD <= 0 {
		maxCostUSD = 2.50
	}

	defaultMaxSteps := e.swarmCfg.DefaultMaxToolSteps
	if defaultMaxSteps <= 0 {
		defaultMaxSteps = 25
	}

	var primaryProjectID *string
	if req.PrimaryProjectID != nil && strings.TrimSpace(*req.PrimaryProjectID) != "" {
		pid := strings.TrimSpace(*req.PrimaryProjectID)
		primaryProjectID = &pid
	}
	worktreePath := strings.TrimSpace(req.WorktreePath)
	if worktreePath == "" && primaryProjectID != nil && e.resolveProjectPath != nil {
		worktreePath = strings.TrimSpace(e.resolveProjectPath(*primaryProjectID))
	}
	if worktreePath != "" && e.validateWorktreePath != nil {
		if verr := e.validateWorktreePath(worktreePath); verr != nil {
			return mcp.SwarmRunInfo{}, fmt.Errorf("%w: invalid worktree_path: %w", ErrSwarmInvalidSpec, verr)
		}
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = procutil.TruncateUTF8Bytes(goal, 120)
	}
	var userSettings config.UserSettings
	if e.settingsProvider != nil {
		userSettings = e.settingsProvider()
	}
	lang := resolveSwarmLanguage(userSettings, title, goal)

	defaultLensWorkerCap := 0
	if req.WorkerCount == nil && len(req.Lenses) == 0 && len(req.WorkerExtras) == 0 && e.childSlotCapacity != nil &&
		e.defaultLensUsesACPStdio(kind, isReview, hasPreset, presetCfg) {
		avail := e.childSlotCapacity()
		if includeAnchor && e.anchorUsesACPStdio(kind, isReview, hasPreset, presetCfg, req.Anchor) && avail > 0 {
			// The anchor runs its own acp_stdio child session concurrently with the lenses,
			// so reserve one slot for it before clamping the default lens count.
			avail--
		}
		floor := 2
		if presetCfg.Quorum > floor {
			floor = presetCfg.Quorum
		}
		if def := defaultPresetLensCount(hasPreset, presetCfg); def < floor {
			// Never raise the clamp above the default-derived count (e.g. a 1-lens preset).
			floor = def
		}
		if avail < floor {
			avail = floor
		}
		defaultLensWorkerCap = avail
	}
	lensPlans, anchorPlan, err := e.resolveMemberPlans(
		ctx, kind, isReview, hasPreset, presetCfg, req.WorkerCount, req.Lenses, req.WorkerExtras, includeAnchor, req.Anchor, effectiveMaxCap, defaultMaxSteps, lang, defaultLensWorkerCap,
	)
	if err != nil {
		return mcp.SwarmRunInfo{}, err
	}

	fallbackMax := defaultFallbackMaxLens
	if hasPreset && presetCfg.FallbackMaxWorkers > 0 {
		fallbackMax = presetCfg.FallbackMaxWorkers
	}
	lensPlans, anchorPlan, reroutedCount, err := e.applyCollapsedQuotaFallback(ctx, lensPlans, anchorPlan, fallbackMax)
	if err != nil {
		return mcp.SwarmRunInfo{}, err
	}

	allPlans := make([]resolvedMemberPlan, 0, len(lensPlans)+1)
	allPlans = append(allPlans, lensPlans...)
	if anchorPlan != nil {
		allPlans = append(allPlans, *anchorPlan)
	}
	if len(allPlans) == 0 {
		return mcp.SwarmRunInfo{}, fmt.Errorf("%w: swarm must have at least one member", ErrSwarmInvalidSpec)
	}

	quorum := req.Quorum
	if quorum <= 0 && hasPreset && presetCfg.Quorum > 0 {
		quorum = presetCfg.Quorum
	}
	if quorum <= 0 {
		quorum = (len(allPlans) + 1) / 2
		if quorum < 1 {
			quorum = 1
		}
	}
	if quorum > len(allPlans) {
		quorum = len(allPlans)
	}

	sctx := BuildSharedContext(ctx, worktreePath, diffRef)
	sharedStaticPrefixes := make(map[string]string, len(allPlans))
	for _, p := range allPlans {
		key := strings.TrimSpace(p.profileID)
		if _, ok := sharedStaticPrefixes[key]; ok {
			continue
		}
		sharedStaticPrefixes[key] = e.buildStaticPrefixForProfile(primaryProjectID, worktreePath, goal, sctx, p.profile)
	}

	runID := ulid.Make().String()
	nowUnix := e.clock.Now().Unix()
	originSID := strings.TrimSpace(req.OriginSessionID)
	var originPtr *string
	if originSID != "" {
		o := originSID
		originPtr = &o
	}

	runRow := RunRow{
		ID:               runID,
		OriginSessionID:  originPtr,
		PrimaryProjectID: primaryProjectID,
		Kind:             kind,
		Preset:           presetName,
		IsolationMode:    isolationMode,
		Title:            title,
		Goal:             goal,
		WorktreePath:     worktreePath,
		BaseHeadSHA:      sctx.BaseHeadSHA,
		DiffRef:          diffRef,
		Status:           StatusRunning,
		Quorum:           quorum,
		MaxCostUSD:       maxCostUSD,
		CreatedAt:        nowUnix,
		StartedAt:        &nowUnix,
	}

	memberRows := make([]MemberRow, len(allPlans))
	for i, p := range allPlans {
		memberRows[i] = MemberRow{
			RunID:             runID,
			MemberID:          p.memberID,
			Title:             p.title,
			RoleKind:          p.roleKind,
			EngineID:          p.engineID,
			ModelID:           p.modelID,
			Effort:            p.effort,
			BehaviorProfileID: p.profileID,
			PromptFocus:       p.spec.PromptFocus,
			Status:            MemberQueued,
			Phase:             "phase1",
		}
	}

	if err := e.store.CreateRun(ctx, runRow, memberRows); err != nil {
		return mcp.SwarmRunInfo{}, err
	}
	pruneCtx, pruneCancel := e.newTeardownDBCtx()
	if _, perr := e.PruneExcessRuns(pruneCtx); perr != nil {
		log.Printf("swarm: prune excess runs on start %s: %v", runID, perr)
	}
	pruneCancel()

	runCtx, runCancel := context.WithCancel(context.Background())
	ar := &activeRun{
		id:                    runID,
		originSessionID:       originSID,
		primaryProjectID:      cloneStrPtr(primaryProjectID),
		kind:                  kind,
		preset:                presetName,
		isolationMode:         isolationMode,
		title:                 title,
		goal:                  goal,
		lang:                  lang,
		worktreePath:          worktreePath,
		diffRef:               diffRef,
		anchorAdjudicates:     anchorAdjudicates,
		isReview:              isReview,
		quorum:                quorum,
		maxCostUSD:            maxCostUSD,
		defaultMaxToolSteps:   defaultMaxSteps,
		effectiveMaxCap:       effectiveMaxCap,
		fallbackMaxWorkers:    fallbackMax,
		memberTimeout:         memberTimeout,
		anchorTimeout:         anchorTimeout,
		explicitTimeout:       req.TimeoutSec > 0,
		preSctx:               sctx,
		runCtx:                runCtx,
		runCancel:             runCancel,
		doneCh:                make(chan struct{}),
		memberFinishedCh:      make(chan struct{}, 1),
		phase:                 phaseRunningMembers,
		sharedStaticPrefixes:  sharedStaticPrefixes,
		members:               make(map[string]*activeMember, len(allPlans)),
		memberOrder:           make([]string, 0, len(allPlans)),
		reroutedFallbackCount: reroutedCount,
		nextAutoLensSeq:       len(lensPlans),
		pendingPhase1:         len(allPlans),
	}

	for _, p := range allPlans {
		am := &activeMember{
			plan:        p,
			sessionID:   fmt.Sprintf("swarm-%s-%s", runID, p.memberID),
			status:      MemberQueued,
			phase:       "phase1",
			seenToolIDs: make(map[string]struct{}),
		}
		ar.members[p.memberID] = am
		ar.memberOrder = append(ar.memberOrder, p.memberID)
		if p.roleKind == RoleAnchor {
			ar.anchorID = p.memberID
		}
	}

	e.mu.Lock()
	if e.shuttingDown.Load() {
		e.mu.Unlock()
		runCancel()
		return mcp.SwarmRunInfo{}, errors.New("swarm: engine is shutting down")
	}
	e.active[runID] = ar
	e.mu.Unlock()

	e.publishRunUpdated(ar, StatusRunning, false, 0)

	ar.memberWG.Add(len(allPlans))
	for _, mid := range ar.memberOrder {
		am := ar.members[mid]
		go e.executeMember(ar, am)
	}
	go e.runCoordinator(ar)

	if req.Wait {
		waitSec := req.WaitTimeoutSec
		if waitSec <= 0 {
			waitSec = mcp.DefaultSwarmWaitTimeoutSec
		}
		if waitSec > mcp.MaxSwarmWaitTimeoutSec {
			waitSec = mcp.MaxSwarmWaitTimeoutSec
		}
		return e.WaitRun(ctx, runID, time.Duration(waitSec)*time.Second)
	}
	return e.GetRun(ctx, runID, false, 0, 0)
}

func templateToLensSpec(t config.SwarmMemberTemplate) mcp.SwarmLensSpec {
	return mcp.SwarmLensSpec{
		ID:              strings.TrimSpace(t.ID),
		Title:           strings.TrimSpace(t.Title),
		Role:            string(t.Role),
		Engine:          strings.TrimSpace(t.Engine),
		Model:           strings.TrimSpace(t.Model),
		Effort:          strings.TrimSpace(t.Effort),
		BehaviorProfile: strings.TrimSpace(t.BehaviorProfile),
		PromptFocus:     strings.TrimSpace(t.PromptFocus),
		MaxToolSteps:    t.MaxToolSteps,
	}
}

func defaultLensRole(kind string) string {
	if kind == "review" {
		return string(config.RoleReviewer)
	}
	return string(config.RoleFast)
}

func (e *SwarmEngine) buildStaticPrefixForProfile(primaryProjectID *string, worktreePath, goal string, sctx SharedContext, prof config.ModelBehaviorProfile) string {
	basePrefix := e.baseStaticPrefix
	if e.staticPrefixBuilder != nil {
		pidStr := ""
		if primaryProjectID != nil {
			pidStr = *primaryProjectID
		}
		basePrefix = e.staticPrefixBuilder(pidStr, worktreePath, prof)
	}
	return BuildSharedStaticPrefix(basePrefix, goal, sctx)
}

func (e *SwarmEngine) staticPrefixForMember(ar *activeRun, profileID string, prof config.ModelBehaviorProfile) string {
	key := strings.TrimSpace(profileID)
	ar.mu.Lock()
	if pfx, ok := ar.sharedStaticPrefixes[key]; ok {
		ar.mu.Unlock()
		return pfx
	}
	ar.mu.Unlock()

	built := e.buildStaticPrefixForProfile(ar.primaryProjectID, ar.worktreePath, ar.goal, ar.preSctx, prof)

	ar.mu.Lock()
	if ar.sharedStaticPrefixes == nil {
		ar.sharedStaticPrefixes = make(map[string]string)
	}
	if existing, ok := ar.sharedStaticPrefixes[key]; ok {
		ar.mu.Unlock()
		return existing
	}
	ar.sharedStaticPrefixes[key] = built
	ar.mu.Unlock()
	return built
}

func (e *SwarmEngine) synthesisAllowRead(ar *activeRun) func(absPath string) bool {
	if e == nil || e.policy == nil || ar == nil {
		return nil
	}
	polCtx := policy.SessionContext{
		SessionID:              "swarm-" + ar.id + "-synthesizer",
		PrimaryProjectID:       cloneStrPtr(ar.primaryProjectID),
		WorktreePath:           ar.worktreePath,
		Mode:                   "ask_plan",
		EditStrategyMode:       "read_only",
		BlockShellFileMutation: true,
	}
	return func(absPath string) bool {
		return e.policy.CheckPathAccess(polCtx, absPath, policy.AccessRead) == nil
	}
}

// defaultPresetLensCount mirrors resolveMemberPlans' default-derived lens count for a run
// that omits an explicit worker_count and explicit lenses.
func defaultPresetLensCount(hasPreset bool, presetCfg config.SwarmPresetConfig) int {
	switch {
	case hasPreset && presetCfg.DefaultWorkerCount > 0:
		return presetCfg.DefaultWorkerCount
	case hasPreset && len(presetCfg.Lenses) > 0:
		return len(presetCfg.Lenses)
	default:
		return 2
	}
}

// memberEngineIsOpenAIHTTP resolves spec to its member plan and reports whether the
// resolved engine uses the in-process openai_http driver, which spawns no ACP child
// subprocesses and therefore never needs adaptive slot clamping.
func (e *SwarmEngine) memberEngineIsOpenAIHTTP(spec mcp.SwarmLensSpec, roleKind, kind string, isReview bool, explicit specExplicit) bool {
	plan, err := e.resolveSingleMember(spec, roleKind, kind, isReview, 1, explicit)
	if err != nil {
		return false
	}
	kindName := strings.TrimSpace(plan.engineSpec.Kind)
	if kindName == "" {
		kindName = strings.TrimSpace(e.engines.Engines[plan.engineID].Kind)
	}
	return kindName == acp.OpenAIHTTPDriverKind
}

// defaultLensUsesACPStdio reports whether ANY default preset lens resolves to an acp_stdio
// child subprocess engine (anything other than the in-process openai_http driver).
func (e *SwarmEngine) defaultLensUsesACPStdio(kind string, isReview, hasPreset bool, presetCfg config.SwarmPresetConfig) bool {
	if hasPreset && len(presetCfg.Lenses) > 0 {
		for _, tmpl := range presetCfg.Lenses {
			spec := templateToLensSpec(tmpl)
			if !e.memberEngineIsOpenAIHTTP(spec, RoleLens, kind, isReview, specExplicit{fromPresetTmpl: true}) {
				return true
			}
		}
		return false
	}
	spec := mcp.SwarmLensSpec{Role: defaultLensRole(kind)}
	return !e.memberEngineIsOpenAIHTTP(spec, RoleLens, kind, isReview, specExplicit{})
}

// anchorUsesACPStdio reports whether the anchor that will run next to the lenses resolves
// to an acp_stdio child subprocess engine.
func (e *SwarmEngine) anchorUsesACPStdio(kind string, isReview, hasPreset bool, presetCfg config.SwarmPresetConfig, reqAnchor *mcp.SwarmLensSpec) bool {
	var aSpec mcp.SwarmLensSpec
	var explicit specExplicit
	if hasPreset && presetCfg.Anchor != nil {
		aSpec = templateToLensSpec(*presetCfg.Anchor)
		explicit.fromPresetTmpl = true
	}
	if reqAnchor != nil {
		aSpec = overlayLensSpec(aSpec, *reqAnchor)
		explicit.engine = strings.TrimSpace(reqAnchor.Engine) != ""
		explicit.model = strings.TrimSpace(reqAnchor.Model) != ""
	}
	return !e.memberEngineIsOpenAIHTTP(aSpec, RoleAnchor, kind, isReview, explicit)
}

func (e *SwarmEngine) resolveMemberPlans(
	_ context.Context,
	kind string,
	isReview bool,
	hasPreset bool,
	presetCfg config.SwarmPresetConfig,
	workerCount *int,
	reqLenses []mcp.SwarmLensSpec,
	reqWorkerExtras []mcp.SwarmWorkerExtra,
	includeAnchor bool,
	reqAnchor *mcp.SwarmLensSpec,
	effectiveMaxCap int,
	defaultMaxSteps int,
	lang string,
	defaultLensWorkerCap int,
) ([]resolvedMemberPlan, *resolvedMemberPlan, error) {
	anchorCount := 0
	if includeAnchor {
		anchorCount = 1
	}
	if anchorCount > effectiveMaxCap {
		return nil, nil, fmt.Errorf("%w: anchor requires 1 slot but cap is %d", ErrSwarmCapExceeded, effectiveMaxCap)
	}
	maxLenses := effectiveMaxCap - anchorCount

	rawLenses := make([]mcp.SwarmLensSpec, 0)
	// rawFromPreset records, per raw lens entry, whether it was built from a preset
	// member template (presetCfg.Lenses) rather than supplied by the caller or
	// synthesized as a default.
	rawFromPreset := make([]bool, 0, len(reqLenses)+len(reqWorkerExtras))
	addRawLens := func(spec mcp.SwarmLensSpec, fromPreset bool) {
		rawLenses = append(rawLenses, spec)
		rawFromPreset = append(rawFromPreset, fromPreset)
	}
	applyWorkerCountAdjust := func() error {
		if workerCount == nil {
			return nil
		}
		if *workerCount > maxLenses {
			return fmt.Errorf("%w: total workers %d (%d lenses + %d anchor) exceeds cap %d", ErrSwarmCapExceeded, *workerCount+anchorCount, *workerCount, anchorCount, effectiveMaxCap)
		}
		if *workerCount < len(rawLenses) {
			rawLenses = rawLenses[:*workerCount]
			rawFromPreset = rawFromPreset[:*workerCount]
		} else if *workerCount > len(rawLenses) {
			for len(rawLenses) < *workerCount {
				idx := len(rawLenses)
				if hasPreset && idx < len(presetCfg.Lenses) {
					addRawLens(templateToLensSpec(presetCfg.Lenses[idx]), true)
				} else {
					addRawLens(mcp.SwarmLensSpec{Role: defaultLensRole(kind)}, false)
				}
			}
		}
		return nil
	}
	if len(reqLenses) > 0 {
		if len(reqLenses) > maxLenses {
			return nil, nil, fmt.Errorf("%w: total workers %d (%d lenses + %d anchor) exceeds cap %d", ErrSwarmCapExceeded, len(reqLenses)+anchorCount, len(reqLenses), anchorCount, effectiveMaxCap)
		}
		for _, s := range reqLenses {
			addRawLens(s, false)
		}
		for i, we := range reqWorkerExtras {
			weID := strings.TrimSpace(we.ID)
			weTitle := strings.TrimSpace(we.Title)
			weRole := strings.TrimSpace(we.Role)
			weExtra := strings.TrimSpace(we.Extra)
			matchIdx := -1
			if weID != "" {
				for j := range rawLenses {
					if strings.TrimSpace(rawLenses[j].ID) == weID {
						matchIdx = j
						break
					}
				}
			} else if i < len(reqLenses) {
				matchIdx = i
			}
			if matchIdx >= 0 {
				if weTitle != "" {
					rawLenses[matchIdx].Title = weTitle
				}
				if weRole != "" {
					rawLenses[matchIdx].Role = weRole
				}
				if weExtra != "" {
					rawLenses[matchIdx].Extra = MergePromptFocusWithExtra(rawLenses[matchIdx].Extra, weExtra)
				}
			} else {
				addRawLens(mcp.SwarmLensSpec{
					ID:    weID,
					Title: weTitle,
					Role:  weRole,
					Extra: weExtra,
				}, false)
			}
		}
		if len(rawLenses) > maxLenses {
			return nil, nil, fmt.Errorf("%w: total workers %d (%d lenses + %d anchor) exceeds cap %d", ErrSwarmCapExceeded, len(rawLenses)+anchorCount, len(rawLenses), anchorCount, effectiveMaxCap)
		}
		if err := applyWorkerCountAdjust(); err != nil {
			return nil, nil, err
		}
	} else if len(reqWorkerExtras) > 0 {
		if len(reqWorkerExtras) > maxLenses {
			return nil, nil, fmt.Errorf("%w: total workers %d (%d worker_extras + %d anchor) exceeds cap %d", ErrSwarmCapExceeded, len(reqWorkerExtras)+anchorCount, len(reqWorkerExtras), anchorCount, effectiveMaxCap)
		}
		explicitExtraIDs := make(map[string]bool, len(reqWorkerExtras))
		for _, we := range reqWorkerExtras {
			if id := strings.TrimSpace(we.ID); id != "" {
				explicitExtraIDs[id] = true
			}
		}
		usedPresetIDs := make(map[string]bool, len(reqWorkerExtras))
		for i, we := range reqWorkerExtras {
			weID := strings.TrimSpace(we.ID)
			weTitle := strings.TrimSpace(we.Title)
			weRole := strings.TrimSpace(we.Role)
			weExtra := strings.TrimSpace(we.Extra)
			var spec mcp.SwarmLensSpec
			fromPreset := false
			if hasPreset && len(presetCfg.Lenses) > 0 {
				matchedPreset := false
				if weID != "" {
					for _, tmpl := range presetCfg.Lenses {
						if strings.TrimSpace(tmpl.ID) == weID {
							spec = templateToLensSpec(tmpl)
							fromPreset = true
							matchedPreset = true
							break
						}
					}
				}
				if !matchedPreset {
					if i < len(presetCfg.Lenses) {
						spec = templateToLensSpec(presetCfg.Lenses[i])
					} else {
						spec = templateToLensSpec(presetCfg.Lenses[i%len(presetCfg.Lenses)])
						spec.ID = ""
						spec.Title = ""
					}
					if spec.ID != "" && (explicitExtraIDs[spec.ID] || usedPresetIDs[spec.ID]) {
						spec.ID = ""
						spec.Title = ""
					}
					fromPreset = true
				}
			} else {
				spec = mcp.SwarmLensSpec{Role: defaultLensRole(kind)}
			}
			if weID != "" {
				spec.ID = weID
			}
			if spec.ID != "" {
				usedPresetIDs[spec.ID] = true
			}
			if weTitle != "" {
				spec.Title = weTitle
			}
			if weRole != "" {
				spec.Role = weRole
			}
			if weExtra != "" {
				spec.Extra = MergePromptFocusWithExtra(spec.Extra, weExtra)
			}
			addRawLens(spec, fromPreset)
		}
		if err := applyWorkerCountAdjust(); err != nil {
			return nil, nil, err
		}
	} else {
		targetCount := 0
		switch {
		case workerCount != nil:
			targetCount = *workerCount
		case hasPreset && presetCfg.DefaultWorkerCount > 0:
			targetCount = presetCfg.DefaultWorkerCount
		case hasPreset && len(presetCfg.Lenses) > 0:
			targetCount = len(presetCfg.Lenses)
		default:
			targetCount = 2
		}
		if workerCount != nil && targetCount > maxLenses {
			return nil, nil, fmt.Errorf("%w: total workers %d (%d lenses + %d anchor) exceeds cap %d", ErrSwarmCapExceeded, targetCount+anchorCount, targetCount, anchorCount, effectiveMaxCap)
		}
		if workerCount == nil && targetCount > maxLenses {
			targetCount = maxLenses
		}
		if workerCount == nil && defaultLensWorkerCap > 0 && targetCount > defaultLensWorkerCap {
			targetCount = defaultLensWorkerCap
		}
		if targetCount <= 0 && !includeAnchor {
			targetCount = 1
		}
		for i := 0; i < targetCount; i++ {
			if hasPreset && i < len(presetCfg.Lenses) {
				addRawLens(templateToLensSpec(presetCfg.Lenses[i]), true)
			} else if hasPreset && len(presetCfg.Lenses) > 0 {
				cp := templateToLensSpec(presetCfg.Lenses[i%len(presetCfg.Lenses)])
				cp.ID = ""
				cp.Title = ""
				addRawLens(cp, true)
			} else {
				addRawLens(mcp.SwarmLensSpec{Role: defaultLensRole(kind)}, false)
			}
		}
	}

	seenIDs := make(map[string]bool, len(rawLenses)+1)
	autoSeq := 0
	nextAutoID := func(prefix string) string {
		for {
			autoSeq++
			cand := fmt.Sprintf("%s-%d", prefix, autoSeq)
			if !seenIDs[cand] {
				return cand
			}
		}
	}

	lensPlans := make([]resolvedMemberPlan, 0, len(rawLenses))
	for i, spec := range rawLenses {
		id := strings.TrimSpace(spec.ID)
		if id != "" {
			if seenIDs[id] {
				return nil, nil, fmt.Errorf("%w: duplicate member id %q", ErrSwarmInvalidSpec, id)
			}
		} else {
			id = nextAutoID("lens")
		}
		seenIDs[id] = true
		spec.ID = id
		if strings.TrimSpace(spec.Title) == "" {
			spec.Title = id
		}
		// Only specs supplied by the caller count as explicit; preset-derived
		// template specs remain eligible for feature-slot overrides.
		var explicit specExplicit
		if i < len(reqLenses) {
			explicit.engine = strings.TrimSpace(reqLenses[i].Engine) != ""
			explicit.model = strings.TrimSpace(reqLenses[i].Model) != ""
		}
		explicit.fromPresetTmpl = i < len(rawFromPreset) && rawFromPreset[i]
		if i < len(reqLenses) && !explicit.any() && hasPreset && len(presetCfg.Lenses) > 0 {
			var inheritedRoleTmpl bool
			spec, inheritedRoleTmpl = e.inheritPresetLensDefaults(spec, presetCfg.Lenses[i%len(presetCfg.Lenses)])
			if inheritedRoleTmpl {
				explicit.fromPresetTmpl = true
			}
		}
		plan, err := e.resolveSingleMember(spec, RoleLens, kind, isReview, defaultMaxSteps, explicit)
		if err != nil {
			return nil, nil, err
		}
		lensPlans = append(lensPlans, plan)
	}

	var anchorPlan *resolvedMemberPlan
	if includeAnchor {
		var aSpec mcp.SwarmLensSpec
		if hasPreset && presetCfg.Anchor != nil {
			aSpec = templateToLensSpec(*presetCfg.Anchor)
		}
		var anchorExplicit specExplicit
		anchorExplicit.fromPresetTmpl = hasPreset && presetCfg.Anchor != nil
		reqAnchorTitleExplicit := false
		if reqAnchor != nil {
			aSpec = overlayLensSpec(aSpec, *reqAnchor)
			anchorExplicit.engine = strings.TrimSpace(reqAnchor.Engine) != ""
			anchorExplicit.model = strings.TrimSpace(reqAnchor.Model) != ""
			reqAnchorTitleExplicit = strings.TrimSpace(reqAnchor.Title) != ""
		}
		id := strings.TrimSpace(aSpec.ID)
		if id == "" {
			id = "anchor"
			if seenIDs[id] {
				id = nextAutoID("anchor")
			}
		} else if seenIDs[id] {
			return nil, nil, fmt.Errorf("%w: duplicate anchor id %q", ErrSwarmInvalidSpec, id)
		}
		seenIDs[id] = true
		aSpec.ID = id
		if strings.TrimSpace(aSpec.Title) == "" {
			aSpec.Title = "Anchor"
		}
		if lang == "ja" && !reqAnchorTitleExplicit && strings.TrimSpace(aSpec.Title) == "Anchor" {
			aSpec.Title = "アンカー"
		}
		plan, err := e.resolveSingleMember(aSpec, RoleAnchor, kind, isReview, defaultMaxSteps, anchorExplicit)
		if err != nil {
			return nil, nil, err
		}
		anchorPlan = &plan
	}

	totalMembers := len(lensPlans)
	if anchorPlan != nil {
		totalMembers++
	}
	if totalMembers > effectiveMaxCap {
		return nil, nil, fmt.Errorf("%w: total workers %d exceeds cap %d", ErrSwarmCapExceeded, totalMembers, effectiveMaxCap)
	}

	return lensPlans, anchorPlan, nil
}

func overlayLensSpec(base, ov mcp.SwarmLensSpec) mcp.SwarmLensSpec {
	out := base
	if s := strings.TrimSpace(ov.ID); s != "" {
		out.ID = s
	}
	if s := strings.TrimSpace(ov.Title); s != "" {
		out.Title = s
	}
	if s := strings.TrimSpace(ov.Role); s != "" {
		out.Role = s
	}
	if s := strings.TrimSpace(ov.Engine); s != "" {
		out.Engine = s
	}
	if s := strings.TrimSpace(ov.Model); s != "" {
		out.Model = s
	}
	if s := strings.TrimSpace(ov.Effort); s != "" {
		out.Effort = s
	}
	if s := strings.TrimSpace(ov.BehaviorProfile); s != "" {
		out.BehaviorProfile = s
	}
	if s := strings.TrimSpace(ov.PromptFocus); s != "" {
		out.PromptFocus = s
	}
	if s := strings.TrimSpace(ov.Extra); s != "" {
		out.Extra = MergePromptFocusWithExtra(out.Extra, s)
	}
	if ov.MaxToolSteps > 0 {
		out.MaxToolSteps = ov.MaxToolSteps
	}
	return out
}

func (e *SwarmEngine) lookupRoleBinding(roleName, roleKind, kind string) (config.RoleID, config.RoleBinding, bool) {
	if r := strings.TrimSpace(roleName); r != "" {
		if rb, ok := e.routing.Roles[config.RoleID(r)]; ok {
			return config.RoleID(r), rb, true
		}
		if rb, ok := e.routing.OptionalProfiles[r]; ok {
			return config.RoleID(r), rb, true
		}
		return config.RoleID(r), config.RoleBinding{}, false
	}
	var order []config.RoleID
	if roleKind == RoleAnchor {
		if kind == "review" {
			order = []config.RoleID{config.RoleReviewer, config.RoleArchitect, config.RoleImplementer, config.RoleFast}
		} else {
			order = []config.RoleID{config.RoleArchitect, config.RoleReviewer, config.RoleImplementer, config.RoleFast}
		}
	} else {
		if kind == "review" {
			order = []config.RoleID{config.RoleReviewer, config.RoleFast, config.RoleImplementer, config.RoleArchitect}
		} else {
			order = []config.RoleID{config.RoleFast, config.RoleReviewer, config.RoleImplementer, config.RoleArchitect}
		}
	}
	for _, r := range order {
		if rb, ok := e.routing.Roles[r]; ok {
			return r, rb, true
		}
	}
	return config.RoleReviewer, config.RoleBinding{}, false
}

// specExplicit records whether the caller supplied Engine/Model directly in the
// request (StartRunRequest/AddMember) instead of inheriting preset template defaults,
// and whether the spec came from a preset member template. Feature-slot overrides only
// apply when neither field was explicitly requested.
type specExplicit struct {
	engine bool
	model  bool
	// fromPresetTmpl marks a member whose binding already came from a preset member
	// template (either a preset lens/anchor template or a role-bound custom template),
	// which must not be replaced by the slot baseline a second time.
	fromPresetTmpl bool
}

func (s specExplicit) any() bool {
	return s.engine || s.model
}

// isEmptyOrStandardRole reports whether roleName is empty or names a standard routing
// role. Members using one of these roles carry no provider binding of their own, so
// preset lens defaults and feature-slot baselines may still apply to them.
func (e *SwarmEngine) isEmptyOrStandardRole(roleName string) bool {
	trimmed := strings.TrimSpace(roleName)
	if trimmed == "" {
		return true
	}
	_, ok := e.routing.Roles[config.RoleID(trimmed)]
	return ok
}

// isExplicitOptionalProfile reports whether roleName names a configured optional
// profile (a non-standard, named profile). Such a role is a deliberate request for
// that profile's own engine/model and must be honored verbatim.
func (e *SwarmEngine) isExplicitOptionalProfile(roleName string) bool {
	trimmed := strings.TrimSpace(roleName)
	if trimmed == "" {
		return false
	}
	if _, ok := e.routing.Roles[config.RoleID(trimmed)]; ok {
		return false
	}
	_, ok := e.routing.OptionalProfiles[trimmed]
	return ok
}

// inheritPresetLensDefaults fills unset engine/model/role/profile/effort on a custom
// lens from a preset member template. It only runs for lenses that carry no explicit
// optional profile role, so callers can pin a standard capability role and still
// inherit preset engine/model defaults.
//
// Templates carrying an engine and a model are inherited wholesale (a template with
// only one of the two is never partially inherited). Role-bound templates (no engine
// and no model) are inherited only when the lens is also unbound; the returned bool
// reports that case so the caller can record specExplicit.fromPresetTmpl.
func (e *SwarmEngine) inheritPresetLensDefaults(spec mcp.SwarmLensSpec, tmpl config.SwarmMemberTemplate) (mcp.SwarmLensSpec, bool) {
	if !e.isEmptyOrStandardRole(spec.Role) {
		return spec, false
	}
	tmplEngine := strings.TrimSpace(tmpl.Engine)
	tmplModel := strings.TrimSpace(tmpl.Model)
	switch {
	case tmplEngine != "" && tmplModel != "":
		spec.Engine = tmplEngine
		spec.Model = tmplModel
		if strings.TrimSpace(spec.Role) == "" {
			spec.Role = string(tmpl.Role)
		}
		if strings.TrimSpace(spec.BehaviorProfile) == "" {
			spec.BehaviorProfile = strings.TrimSpace(tmpl.BehaviorProfile)
		}
		if strings.TrimSpace(spec.Effort) == "" {
			spec.Effort = strings.TrimSpace(tmpl.Effort)
		}
		return spec, false
	case tmplEngine == "" && tmplModel == "" && strings.TrimSpace(spec.Role) == "" && tmpl.Role != "":
		spec.Role = string(tmpl.Role)
		if strings.TrimSpace(spec.BehaviorProfile) == "" {
			spec.BehaviorProfile = strings.TrimSpace(tmpl.BehaviorProfile)
		}
		if strings.TrimSpace(spec.Effort) == "" {
			spec.Effort = strings.TrimSpace(tmpl.Effort)
		}
		return spec, true
	}
	return spec, false
}

func (e *SwarmEngine) resolveSingleMember(spec mcp.SwarmLensSpec, roleKind, kind string, isReview bool, defaultMaxSteps int, explicit specExplicit) (resolvedMemberPlan, error) {
	spec.PromptFocus = MergePromptFocusWithExtra(spec.PromptFocus, spec.Extra)
	spec.Extra = ""

	roleID, rb, hasBinding := e.lookupRoleBinding(spec.Role, roleKind, kind)
	if strings.TrimSpace(spec.Role) != "" && !hasBinding && strings.TrimSpace(spec.Engine) == "" && strings.TrimSpace(spec.Model) == "" {
		return resolvedMemberPlan{}, fmt.Errorf("%w: unknown role %q", ErrSwarmInvalidSpec, spec.Role)
	}

	specEngine := strings.TrimSpace(spec.Engine)
	specModel := strings.TrimSpace(spec.Model)
	rbEngine := strings.TrimSpace(rb.Engine)
	rbModel := strings.TrimSpace(rb.Model)
	// A named optional profile carries its own engine/model and must not fall back to
	// the swarm_lens/swarm_anchor baselines when the caller requested it by name.
	fromOptionalProfile := e.isExplicitOptionalProfile(spec.Role)

	engineID := firstNonEmptyStr(spec.Engine, rb.Engine)
	modelID := firstNonEmptyStr(spec.Model, rb.Model)
	var profileID, effort string
	if (specEngine != "" || specModel != "") && (engineID != rbEngine || modelID != rbModel) {
		// The member targets a different engine/model than its role binding: the
		// binding's behavior profile and default effort belong to another provider
		// and must never leak across.
		profileID = spec.BehaviorProfile
		effort = spec.Effort
	} else {
		profileID = firstNonEmptyStr(spec.BehaviorProfile, rb.BehaviorProfile)
		effort = firstNonEmptyStr(spec.Effort, rb.DefaultEffort)
	}

	var (
		noFallback bool
		fallbacks  []acp.FallbackCandidate
	)
	if e.settingsProvider != nil {
		settings := e.settingsProvider()
		bundle := e.featureBundle()
		switch slot := featureSlotForMember(roleKind, isReview); slot {
		case config.FeatureSlotReview:
			// A review anchor always honors the user's review feature slot, taking
			// precedence over preset anchor defaults and caller-supplied
			// engine/model/effort so the configured review model always adjudicates.
			reviewOverridden := false
			if eff, _, overridden, _, ok := config.ResolveFeatureBinding(bundle, settings, config.FeatureSlotReview); ok && overridden {
				reviewOverridden = true
				engineID = eff.Engine
				modelID = eff.Model
				profileID = eff.BehaviorProfile
				// The review override owns the effort: neither the caller's nor the
				// role binding's effort may survive the remap.
				effort = resolveSlotEffort(bundle, config.FeatureSlotReview, "", eff, settings)
			}
			if reviewOverridden || !explicit.any() {
				noFallback, fallbacks = e.resolveSlotFallbacks(bundle, settings, config.FeatureSlotReview, engineID, modelID, effort)
			}
		case config.FeatureSlotSwarmLens, config.FeatureSlotSwarmAnchor:
			applied := false
			if !explicit.any() {
				if eff, _, overridden, _, ok := config.ResolveFeatureBinding(bundle, settings, slot); ok {
					// Baseline resolution applies to any member that carries no
					// engine/model of its own, whether its role is empty or a generic
					// capability role like reviewer/architect/fast, as long as the
					// binding was not already derived from a preset template and the
					// member is not a named optional profile.
					useBaseline := !explicit.fromPresetTmpl && !fromOptionalProfile &&
						specEngine == "" && specModel == "" &&
						strings.TrimSpace(eff.Engine) != "" && strings.TrimSpace(eff.Model) != ""
					if overridden {
						engineID = eff.Engine
						modelID = eff.Model
						profileID = eff.BehaviorProfile
						effort = resolveSlotEffort(bundle, slot, strings.TrimSpace(spec.Effort), eff, settings)
						applied = true
					} else if useBaseline {
						engineID = eff.Engine
						modelID = eff.Model
						profileID = eff.BehaviorProfile
						// Empty settings keep any stale or rejected
						// FeatureModels[slot].Effort from leaking onto the baseline.
						effort = resolveSlotEffort(bundle, slot, strings.TrimSpace(spec.Effort), eff, config.UserSettings{})
						// Left unapplied so review-lens remapping below can still run.
					}
				}
				noFallback, fallbacks = e.resolveSlotFallbacks(bundle, settings, slot, engineID, modelID, effort)
			}
			if !applied && isReview {
				// Review lenses that resolve to the baseline reviewer binding (role
				// defaults or the baseline reviewer model itself) follow the review
				// feature slot; distinct lens models stay untouched.
				if eff, baseline, overridden, _, ok := config.ResolveFeatureBinding(bundle, settings, config.FeatureSlotReview); ok && overridden {
					if baseline.Model != "" && modelID == baseline.Model && (baseline.Engine == "" || engineID == baseline.Engine) {
						engineID = eff.Engine
						modelID = eff.Model
						profileID = eff.BehaviorProfile
						effort = resolveSlotEffort(bundle, config.FeatureSlotReview, strings.TrimSpace(spec.Effort), eff, settings)
						// The binding was just remapped to the review slot, so the review
						// slot's fallback chain applies regardless of explicit flags.
						noFallback, fallbacks = e.resolveSlotFallbacks(bundle, settings, config.FeatureSlotReview, engineID, modelID, effort)
					}
				}
			}
		}
	}

	if (engineID == "" || profileID == "" || effort == "") && modelID != "" {
		matched := false
		for _, cat := range e.routing.Models {
			if cat.Model == modelID && (engineID == "" || cat.Engine == engineID) {
				if engineID == "" {
					engineID = strings.TrimSpace(cat.Engine)
				}
				if profileID == "" {
					profileID = strings.TrimSpace(cat.BehaviorProfile)
				}
				if effort == "" {
					effort = strings.TrimSpace(cat.DefaultEffort)
				}
				matched = true
				break
			}
		}
		if !matched {
			// Read-only review models live in a wider catalog than routing.Models.
			if cat, ok := e.featureBundle().FindReviewModelCatalogEntry(modelID, engineID); ok {
				if engineID == "" {
					engineID = strings.TrimSpace(cat.Engine)
				}
				if profileID == "" {
					profileID = strings.TrimSpace(cat.BehaviorProfile)
				}
				if effort == "" {
					effort = strings.TrimSpace(cat.DefaultEffort)
				}
			}
		}
	}

	if engineID == "" {
		return resolvedMemberPlan{}, fmt.Errorf("%w: member %q engine could not be resolved", ErrSwarmInvalidSpec, spec.ID)
	}
	engSpec, ok := e.engines.Engines[engineID]
	if !ok {
		return resolvedMemberPlan{}, fmt.Errorf("%w: member %q references undefined engine %q", ErrSwarmInvalidSpec, spec.ID, engineID)
	}
	if modelID == "" {
		return resolvedMemberPlan{}, fmt.Errorf("%w: member %q model could not be resolved", ErrSwarmInvalidSpec, spec.ID)
	}
	if err := checkDisallowedModel(modelID, e.routing.DisallowModels); err != nil {
		return resolvedMemberPlan{}, err
	}
	if effort != "" && !config.IsValidEffortLevel(effort) {
		return resolvedMemberPlan{}, fmt.Errorf("%w: member %q invalid effort %q", ErrSwarmInvalidSpec, spec.ID, effort)
	}

	prof, resolvedProfID, err := e.resolveReadOnlyProfile(profileID, modelID)
	if err != nil {
		return resolvedMemberPlan{}, err
	}

	maxSteps := spec.MaxToolSteps
	if maxSteps <= 0 {
		maxSteps = defaultMaxSteps
	}

	return resolvedMemberPlan{
		spec:       spec,
		memberID:   spec.ID,
		title:      spec.Title,
		roleKind:   roleKind,
		roleID:     roleID,
		engineID:   engineID,
		engineSpec: engSpec,
		modelID:    modelID,
		effort:     effort,
		profileID:  resolvedProfID,
		profile:    prof,
		maxSteps:   maxSteps,
		noFallback: noFallback,
		fallbacks:  fallbacks,
	}, nil
}

func checkDisallowedModel(model string, disallowPatterns []string) error {
	for _, pat := range disallowPatterns {
		matched, err := glob.MatchGlobstar(pat, model)
		if err != nil {
			return fmt.Errorf("%w: invalid disallow_models pattern %q: %v", ErrSwarmInvalidSpec, pat, err)
		}
		if matched {
			return fmt.Errorf("%w: %w: model %q matches disallow pattern %q", ErrSwarmInvalidSpec, config.ErrDisallowedModel, model, pat)
		}
	}
	return nil
}

func (e *SwarmEngine) resolveReadOnlyProfile(profileID, modelID string) (config.ModelBehaviorProfile, string, error) {
	var prof config.ModelBehaviorProfile
	resolvedID := strings.TrimSpace(profileID)
	profiles := e.currentProfiles()
	if resolvedID != "" {
		p, ok := profiles[resolvedID]
		if !ok {
			return config.ModelBehaviorProfile{}, "", fmt.Errorf("%w: unknown behavior_profile %q", ErrSwarmInvalidSpec, resolvedID)
		}
		prof = cloneProfile(p)
	} else {
		ids := make([]string, 0, len(profiles))
		for id := range profiles {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		var wildcardID string
		for _, id := range ids {
			p := profiles[id]
			specificMatch := false
			wildcardMatch := false
			for _, pat := range p.MatchPatterns {
				ok, err := glob.MatchGlobstar(pat, modelID)
				if err != nil || !ok {
					continue
				}
				trimmedPat := strings.TrimSpace(pat)
				if trimmedPat == "*" || trimmedPat == "**" {
					wildcardMatch = true
				} else {
					specificMatch = true
					break
				}
			}
			if specificMatch {
				prof = cloneProfile(p)
				resolvedID = id
				break
			}
			if wildcardMatch && wildcardID == "" {
				wildcardID = id
			}
		}
		if resolvedID == "" && wildcardID != "" {
			prof = cloneProfile(profiles[wildcardID])
			resolvedID = wildcardID
		}
		if resolvedID == "" {
			prof = config.ModelBehaviorProfile{
				ProfileID: "swarm-readonly-default",
				ToolPreset: config.ToolPresetConfig{
					Preset:             "standard",
					ToolOutputMaxLines: 200,
				},
			}
			resolvedID = prof.ProfileID
		}
	}
	prof.EditStrategy.Mode = "read_only"
	prof.EditStrategy.MaxSingleEditLines = 0
	prof.EditStrategy.BlockShellFileMutation = true
	return prof, resolvedID, nil
}

// currentProfiles returns the live behavior profile map, preferring ProfileProvider.
func (e *SwarmEngine) currentProfiles() map[string]config.ModelBehaviorProfile {
	if e.profileProvider != nil {
		if live := e.profileProvider(); live != nil {
			return live
		}
	}
	return e.profiles
}

// featureBundle exposes the engine's live configuration as a config.Bundle so that
// feature-slot resolution shares the daemon's single source of truth.
func (e *SwarmEngine) featureBundle() *config.Bundle {
	return &config.Bundle{
		Daemon:   config.DaemonConfig{Swarm: e.swarmCfg},
		Engines:  e.engines,
		Routing:  e.routing,
		Profiles: e.currentProfiles(),
	}
}

// resolveSlotFallbacks converts a feature slot's resolved fallback chain into ACP
// fallback candidates for a swarm member. It reports the slot's explicit NoFallback
// policy alongside the chain, skipping fallback targets that duplicate the member's
// primary binding, reference unknown engines, or resolve to an invalid profile.
func (e *SwarmEngine) resolveSlotFallbacks(bundle *config.Bundle, settings config.UserSettings, slot, engineID, modelID, effort string) (bool, []acp.FallbackCandidate) {
	slotRes, ok := config.ResolveFeatureSlot(bundle, settings, slot)
	if !ok {
		return false, nil
	}
	if slotRes.NoFallback {
		return true, nil
	}
	var fallbacks []acp.FallbackCandidate
	for _, fb := range slotRes.ValidFallbacks() {
		fbEng := strings.TrimSpace(fb.Engine)
		fbMod := strings.TrimSpace(fb.Model)
		fbEff := strings.TrimSpace(fb.DefaultEffort)
		if fbEng == "" || fbMod == "" {
			continue
		}
		if fbEng == engineID && fbMod == modelID && fbEff == effort {
			continue
		}
		fbEngSpec, eok := e.engines.Engines[fbEng]
		if !eok {
			continue
		}
		fbProf, _, perr := e.resolveReadOnlyProfile(fb.BehaviorProfile, fbMod)
		if perr != nil {
			continue
		}
		fallbacks = append(fallbacks, acp.FallbackCandidate{
			EngineID:   fbEng,
			EngineSpec: fbEngSpec,
			ModelID:    fbMod,
			Effort:     fbEff,
			Profile:    fbProf,
		})
		if len(fallbacks) >= config.MaxFeatureModelFallbacks {
			break
		}
	}
	return false, fallbacks
}

// featureSlotForMember maps a swarm member to the feature slot that may override it.
// Only review anchors (on any review swarm, whatever the preset or kind), other
// anchors, and swarm lenses are user-configurable.
func featureSlotForMember(roleKind string, isReview bool) string {
	switch roleKind {
	case RoleAnchor:
		if isReview {
			return config.FeatureSlotReview
		}
		return config.FeatureSlotSwarmAnchor
	case RoleLens:
		return config.FeatureSlotSwarmLens
	}
	return ""
}

// resolveSlotEffort picks the effort for a feature-slot override: the explicit
// override effort wins, then the preset effort when the target model supports it,
// then the target model's catalog default effort.
func resolveSlotEffort(bundle *config.Bundle, slot, presetEffort string, eff config.RoleBinding, settings config.UserSettings) string {
	if ov, has := settings.FeatureModels[slot]; has {
		if e := strings.TrimSpace(ov.Effort); e != "" && config.IsValidEffortLevel(e) {
			return e
		}
	}
	cat, hasCat := bundle.FindModelCatalogEntry(eff.Engine, eff.Model)
	if config.FeatureSlotAllowsReadOnly(slot) {
		if reviewCat, ok := bundle.FindReviewModelCatalogEntry(eff.Model, eff.Engine); ok {
			cat, hasCat = reviewCat, true
		}
	}
	if preset := strings.TrimSpace(presetEffort); preset != "" && config.IsValidEffortLevel(preset) {
		if !hasCat || len(cat.Efforts) == 0 || containsStringValue(cat.Efforts, preset) {
			return preset
		}
	}
	if hasCat {
		if d := strings.TrimSpace(cat.DefaultEffort); d != "" && config.IsValidEffortLevel(d) {
			return d
		}
	}
	if effEffort := strings.TrimSpace(eff.DefaultEffort); effEffort != "" && config.IsValidEffortLevel(effEffort) {
		return effEffort
	}
	return ""
}

func containsStringValue(vals []string, target string) bool {
	for _, v := range vals {
		if strings.TrimSpace(v) == target {
			return true
		}
	}
	return false
}

func (e *SwarmEngine) resolveFallbackReadOnlyProfile(fbEngine, fbModel string) (config.ModelBehaviorProfile, string, string, error) {
	var catProfileID string
	var catEffort string
	for _, cat := range e.routing.Models {
		if cat.Model == fbModel && strings.TrimSpace(cat.Engine) == fbEngine {
			catProfileID = strings.TrimSpace(cat.BehaviorProfile)
			catEffort = strings.TrimSpace(cat.DefaultEffort)
			break
		}
	}
	if catProfileID == "" && catEffort == "" {
		for _, cat := range e.routing.Models {
			if cat.Model == fbModel && strings.TrimSpace(cat.Engine) == "" {
				catProfileID = strings.TrimSpace(cat.BehaviorProfile)
				catEffort = strings.TrimSpace(cat.DefaultEffort)
				break
			}
		}
	}
	prof, profID, err := e.resolveReadOnlyProfile(catProfileID, fbModel)
	if err != nil {
		return config.ModelBehaviorProfile{}, "", "", err
	}
	return prof, profID, catEffort, nil
}

func (e *SwarmEngine) applyCollapsedQuotaFallback(
	ctx context.Context,
	lenses []resolvedMemberPlan,
	anchor *resolvedMemberPlan,
	fallbackMax int,
) ([]resolvedMemberPlan, *resolvedMemberPlan, int, error) {
	if e.quota == nil {
		return lenses, anchor, 0, nil
	}
	if fallbackMax <= 0 {
		fallbackMax = defaultFallbackMaxLens
	}

	type bucketKey struct {
		engine string
		model  string
	}
	type probeResult struct {
		// blocked reports that the bucket cannot be used as-is (exhausted, soft-limited, or not allowed).
		blocked bool
		// waitable reports a blocked bucket whose policy opts into waiting on exhaustion recovery downstream.
		waitable bool
		// cause carries the underlying quota error used to aggregate dropped-bucket diagnostics.
		cause         error
		needsFallback bool
		fbEngine      string
		fbModel       string
		fbEffort      string
		fbProfileID   string
		fbProfile     config.ModelBehaviorProfile
		remainingFBs  []acp.FallbackCandidate
	}
	cache := make(map[bucketKey]probeResult)
	insp, hasInsp := e.quota.(quota.BucketPolicyInspector)

	probeRaw := func(eng, mod string) (blocked bool, waitable bool, cause error) {
		st, err := e.quota.CheckBeforeTurn(ctx, eng, mod)
		blocked = errors.Is(err, quota.ErrSoftQuotaFallback) || quota.IsWaitableExhaustion(err) || !st.Allowed
		if blocked {
			cause = err
			if cause == nil {
				cause = fmt.Errorf("%w: %s", quota.ErrQuotaExhausted, firstNonEmptyStr(st.Reason, "bucket not allowed"))
			}
			if hasInsp {
				if pol, found := insp.InspectBucketPolicy(eng, mod); found {
					if pol.WaitOnExhaustion && quota.IsWaitableExhaustion(err) {
						waitable = true
					}
				}
			}
		}
		return blocked, waitable, cause
	}

	probe := func(p resolvedMemberPlan) (probeResult, error) {
		eng, mod := p.engineID, p.modelID
		if p.noFallback {
			blocked, waitable, cause := probeRaw(eng, mod)
			return probeResult{blocked: blocked, waitable: waitable, cause: cause}, nil
		}
		if len(p.fallbacks) > 0 {
			blocked, _, cause := probeRaw(eng, mod)
			if !blocked {
				return probeResult{}, nil
			}
			for fi, fb := range p.fallbacks {
				fbBlocked, fbWaitable, fbCause := probeRaw(fb.EngineID, fb.ModelID)
				if !fbBlocked || fbWaitable {
					var rem []acp.FallbackCandidate
					if fi+1 < len(p.fallbacks) {
						rem = append([]acp.FallbackCandidate(nil), p.fallbacks[fi+1:]...)
					}
					return probeResult{
						blocked:       true,
						cause:         cause,
						needsFallback: true,
						fbEngine:      fb.EngineID,
						fbModel:       fb.ModelID,
						fbEffort:      fb.Effort,
						fbProfileID:   fb.Profile.ProfileID,
						fbProfile:     fb.Profile,
						remainingFBs:  rem,
					}, nil
				}
				if fbCause != nil {
					cause = fbCause
				}
			}
			return probeResult{blocked: true, cause: cause}, nil
		}

		k := bucketKey{engine: eng, model: mod}
		if pr, ok := cache[k]; ok {
			return pr, nil
		}
		st, err := e.quota.CheckBeforeTurn(ctx, eng, mod)
		blocked := errors.Is(err, quota.ErrSoftQuotaFallback) || quota.IsWaitableExhaustion(err) || !st.Allowed
		pr := probeResult{blocked: blocked}
		if blocked {
			pr.cause = err
			if pr.cause == nil {
				pr.cause = fmt.Errorf("%w: %s", quota.ErrQuotaExhausted, firstNonEmptyStr(st.Reason, "bucket not allowed"))
			}
		}
		if blocked && hasInsp {
			if pol, found := insp.InspectBucketPolicy(eng, mod); found {
				if pol.WaitOnExhaustion && quota.IsWaitableExhaustion(err) {
					// The bucket policy waits for exhaustion recovery downstream: keep the member.
					pr.waitable = true
					cache[k] = pr
					return pr, nil
				}
				fbEng := strings.TrimSpace(pol.FallbackEngine)
				fbMod := strings.TrimSpace(pol.FallbackModel)
				if fbEng != "" && fbMod != "" {
					if _, ok := e.engines.Engines[fbEng]; !ok {
						return probeResult{}, fmt.Errorf("%w: quota fallback engine %q is undefined", ErrSwarmInvalidSpec, fbEng)
					}
					if derr := checkDisallowedModel(fbMod, e.routing.DisallowModels); derr != nil {
						return probeResult{}, derr
					}
					fbProf, fbProfID, catEffort, perr := e.resolveFallbackReadOnlyProfile(fbEng, fbMod)
					if perr != nil {
						return probeResult{}, perr
					}
					fbEff := strings.TrimSpace(pol.FallbackEffort)
					if fbEff == "" {
						fbEff = catEffort
					}
					if fbEff != "" && !config.IsValidEffortLevel(fbEff) {
						return probeResult{}, fmt.Errorf("%w: quota fallback invalid effort %q", ErrSwarmInvalidSpec, fbEff)
					}
					pr.needsFallback = true
					pr.fbEngine = fbEng
					pr.fbModel = fbMod
					pr.fbEffort = fbEff
					pr.fbProfileID = fbProfID
					pr.fbProfile = fbProf
				}
			}
		}
		cache[k] = pr
		return pr, nil
	}

	// Probe every lens before deciding the budget: the collapse cap is a budget for the whole
	// swarm, so it can only be applied once we know whether any lens actually collapsed.
	probes := make([]probeResult, len(lenses))
	collapsed := false
	for i, p := range lenses {
		pr, err := probe(p)
		if err != nil {
			return nil, nil, 0, err
		}
		probes[i] = pr
		if pr.needsFallback || (pr.blocked && !pr.waitable) {
			collapsed = true
		}
	}

	// totalCap is the hard ceiling on returned lenses: healthy lenses and rerouted fallback lenses
	// share the same budget, so a quota collapse can never inflate len(outLenses) past fallbackMax.
	totalCap := len(lenses)
	if collapsed {
		totalCap = min(len(lenses), fallbackMax)
	}

	outLenses := make([]resolvedMemberPlan, 0, totalCap)
	reroutedCount := 0
	var droppedCause error
	// Pass 1: healthy and wait-on-exhaustion lenses keep their slot first, in original lens order.
	for i, p := range lenses {
		if len(outLenses) >= totalCap {
			break
		}
		pr := probes[i]
		if pr.needsFallback || (pr.blocked && !pr.waitable) {
			continue
		}
		outLenses = append(outLenses, p)
	}
	// Pass 2: rerouted fallback lenses fill whatever budget is left, in original lens order.
	for i, p := range lenses {
		if len(outLenses) >= totalCap {
			break
		}
		pr := probes[i]
		switch {
		case pr.needsFallback:
			reroutedCount++
			p.engineID = pr.fbEngine
			p.engineSpec = e.engines.Engines[pr.fbEngine]
			p.modelID = pr.fbModel
			if pr.fbEffort != "" {
				p.effort = pr.fbEffort
			} else if len(p.fallbacks) > 0 {
				p.effort = ""
			}
			p.profileID = pr.fbProfileID
			p.profile = cloneProfile(pr.fbProfile)
			p.fallbacks = pr.remainingFBs
			p.rerouted = true
		case pr.blocked && !pr.waitable:
			// No fallback configured and the policy does not wait: never silently run an exhausted bucket.
			if droppedCause == nil {
				droppedCause = pr.cause
			}
			continue
		default:
			continue
		}
		outLenses = append(outLenses, p)
	}

	if anchor != nil {
		pr, err := probe(*anchor)
		if err != nil {
			return nil, nil, 0, err
		}
		switch {
		case pr.needsFallback:
			reroutedCount++
			cp := *anchor
			cp.engineID = pr.fbEngine
			cp.engineSpec = e.engines.Engines[pr.fbEngine]
			cp.modelID = pr.fbModel
			if pr.fbEffort != "" {
				cp.effort = pr.fbEffort
			} else if len(cp.fallbacks) > 0 {
				cp.effort = ""
			}
			cp.profileID = pr.fbProfileID
			cp.profile = cloneProfile(pr.fbProfile)
			cp.fallbacks = pr.remainingFBs
			cp.rerouted = true
			anchor = &cp
		case pr.blocked && !pr.waitable:
			if droppedCause == nil {
				droppedCause = pr.cause
			}
			anchor = nil
		}
	}

	if len(outLenses) == 0 && anchor == nil && droppedCause != nil {
		return nil, nil, 0, fmt.Errorf("%w: all swarm lenses blocked by quota: %w", quota.ErrQuotaExhausted, droppedCause)
	}

	return outLenses, anchor, reroutedCount, nil
}

// hasActionablePhase1Findings reports whether d carries at least one consensus finding
// whose severity is not merely informational. Empty/omitted and unknown severities are
// treated as actionable so a finding posted without a severity label still triggers
// Phase 2 anchor adjudication. It returns false only when every consensus finding is
// severity "info" (or ConsensusFindings is empty).
func hasActionablePhase1Findings(d Digest) bool {
	for _, f := range d.ConsensusFindings {
		if strings.ToLower(strings.TrimSpace(f.Severity)) != "info" {
			return true
		}
	}
	return false
}

func (e *SwarmEngine) runCoordinator(ar *activeRun) {
	defer func() {
		e.releaseAnchorSession(ar)
		ar.runCancel()
	}()

	for {
		ar.mu.Lock()
		if ar.pendingPhase1 == 0 {
			ar.phase = phaseAdjudicating
			ar.mu.Unlock()
			break
		}
		ar.mu.Unlock()

		select {
		case <-ar.memberFinishedCh:
		case <-ar.runCtx.Done():
			ar.mu.Lock()
			ar.phase = phaseAdjudicating
			cancels, sids := ar.collectRunningMembersLocked()
			ar.mu.Unlock()
			for _, c := range cancels {
				c()
			}
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			e.stopMemberSessionsConcurrently(stopCtx, sids)
			stopCancel()
			goto waitPhase1Done
		}
	}

waitPhase1Done:
	ar.memberWG.Wait()

	// Stage (a): pre-Phase-2 status update plus Phase 1 entry listing and verification
	// persistence. Each teardown stage allocates its own fresh context so an already-expired
	// context from an earlier stage can never fail later persistence.
	stageCtx, stageCancel := e.newTeardownDBCtx()

	if err := e.store.UpdateRunStatus(stageCtx, ar.id, StatusAdjudicating, "", nil, nil); err != nil {
		log.Printf("swarm: update run %s to adjudicating: %v", ar.id, err)
	}
	e.publishRunUpdated(ar, StatusAdjudicating, false, ar.currentTotalCost())

	allowRead := e.synthesisAllowRead(ar)

	phase1Entries, err := e.listAllEntries(stageCtx, ar.id)
	if err != nil {
		log.Printf("swarm: list phase1 entries for %s: %v", ar.id, err)
	}
	runSnap, memberRows := ar.snapshotRows(StatusAdjudicating, false)
	var (
		phase1Digest     Digest
		p1VerMap         map[int64]string
		havePhase1Digest bool
	)
	if ar.anchorAdjudicates {
		// Lens-only runs skip this Stage (a) synthesis entirely and synthesize once at
		// Stage (c); anchor runs keep the Phase 1 digest for short-circuit reuse.
		phase1Digest, p1VerMap = SynthesizeDigestWithPolicy(stageCtx, runSnap, memberRows, phase1Entries, ar.preSctx, allowRead)
		havePhase1Digest = true
		e.persistEntryVerifications(stageCtx, phase1Entries, p1VerMap)
	}
	stageCancel()

	phase1Findings := make([]mcp.SwarmBoardEntry, 0)
	for _, entry := range phase1Entries {
		if entry.EntryKind != EntryFinding {
			continue
		}
		if st, ok := p1VerMap[entry.Seq]; ok {
			entry.VerificationStatus = st
		}
		phase1Findings = append(phase1Findings, entry)
	}

	ar.mu.Lock()
	anchorReady := ar.anchorAdjudicates && ar.anchorSucceeded && ar.anchorSessionID != ""
	canceled := ar.canceled
	costExceeded := ar.costExceeded
	ar.mu.Unlock()

	anchorAdjudicated := false
	phase2Attempted := false
	if anchorReady && len(phase1Findings) > 0 && hasActionablePhase1Findings(phase1Digest) && ar.runCtx.Err() == nil && !canceled && !costExceeded {
		phase2Attempted = true
		anchorAdjudicated = e.runAnchorAdjudication(ar, phase1Findings)
	}
	e.releaseAnchorSession(ar)

	// Expose why the anchor's Phase 2 adjudication did not run (or did not complete) instead
	// of silently dropping the diagnostic when Phase 1 still produced findings.
	anchorSkipReason := ""
	if ar.anchorAdjudicates && !anchorAdjudicated {
		switch {
		case len(phase1Findings) == 0:
			anchorSkipReason = "no_findings"
		case !hasActionablePhase1Findings(phase1Digest):
			anchorSkipReason = "no_actionable_findings"
		default:
			anchorSkipReason = e.anchorAdjudicationSkipReason(ar)
		}
	}

	ar.mu.Lock()
	ar.phase = phaseSynthesizing
	ar.mu.Unlock()

	// Stage (c): post-Phase-2 synthesizing status update, digest synthesis, entry verification
	// persistence, and the final run update, each on its own fresh teardown context.
	finalCtx, finalCancel := e.newTeardownDBCtx()
	defer finalCancel()

	if err := e.store.UpdateRunStatus(finalCtx, ar.id, StatusSynthesizing, "", nil, nil); err != nil {
		log.Printf("swarm: update run %s to synthesizing: %v", ar.id, err)
	}
	e.publishRunUpdated(ar, StatusSynthesizing, anchorAdjudicated, ar.currentTotalCost())

	allEntries, err := e.listAllEntries(finalCtx, ar.id)
	if err != nil {
		log.Printf("swarm: list final entries for %s: %v", ar.id, err)
	}
	finalRunSnap, finalMembers := ar.snapshotRows(StatusSynthesizing, anchorAdjudicated)

	doneCount := 0
	for _, m := range finalMembers {
		if m.Status == MemberDone {
			doneCount++
		}
	}
	var finalStatus string
	switch {
	case ar.isCanceled():
		finalStatus = StatusCanceled
	case len(finalMembers) > 0 && doneCount == len(finalMembers):
		finalStatus = StatusDone
	case ar.quorum > 0 && doneCount >= ar.quorum:
		finalStatus = StatusPartialDone
	default:
		finalStatus = StatusFailed
	}

	finalRunSnap.Status = finalStatus
	var digest Digest
	var finalVerMap map[int64]string
	if havePhase1Digest && !phase2Attempted && len(allEntries) == len(phase1Entries) {
		digest = phase1Digest
		finalVerMap = p1VerMap
		// The reused Phase 1 digest was synthesized before the final run state was known,
		// so refresh every state-dependent field (including cost) to avoid leaking a stale
		// "adjudicating" summary.
		digest.EstCostUSD = ar.currentTotalCost()
	} else {
		// Any Phase 2 attempt (even one that failed or timed out without posting entries)
		// requires a full Stage (c) synthesis so Phase 2 cost, member status/failure count,
		// and post-Phase-2 workspace drift are accurately reflected.
		digest, finalVerMap = SynthesizeDigestWithPolicy(finalCtx, finalRunSnap, finalMembers, allEntries, ar.preSctx, allowRead)
	}
	digest.Status = finalStatus
	digest.AnchorAdjudicated = anchorAdjudicated
	digest.AnchorSkipReason = anchorSkipReason
	digest.Summary = buildDigestSummary(digest)
	e.persistEntryVerifications(finalCtx, allEntries, finalVerMap)

	digestJSON := "{}"
	if b, merr := json.Marshal(digest); merr != nil {
		log.Printf("swarm: marshal digest for %s: %v", ar.id, merr)
	} else {
		digestJSON = string(b)
	}

	errSummary := buildRunErrorSummary(ar, finalStatus, finalMembers)
	if err := e.store.UpdateRunFinal(finalCtx, ar.id, finalStatus, digest.EstCostUSD, anchorAdjudicated, digestJSON, errSummary, e.clock.Now().Unix()); err != nil {
		log.Printf("swarm: update run final for %s: %v", ar.id, err)
	}

	pruneCtx, pruneCancel := e.newTeardownDBCtx()
	if _, perr := e.pruneExcessRunsExcluding(pruneCtx, ar.id); perr != nil {
		log.Printf("swarm: prune excess runs after %s: %v", ar.id, perr)
	}
	pruneCancel()

	e.mu.Lock()
	ar.mu.Lock()
	ar.phase = phaseTerminal
	ar.mu.Unlock()
	delete(e.active, ar.id)
	e.mu.Unlock()

	close(ar.doneCh)
	e.publishRunUpdated(ar, finalStatus, anchorAdjudicated, digest.EstCostUSD)
}

// explicitSeqRefRe matches ONLY explicit "seq:<N>" board-entry references (seq:12, SEQ: 12).
// It is a strict subset of synthesize.go's seqRefRe: it never matches seq1/seq2 identifiers,
// seq=12/seq 12 forms that synthesize.go ignores, or bare "#12" prose, so PR, issue, or line
// numbers mentioned in adjudication detail text are not mistaken for finding seq citations.
var explicitSeqRefRe = regexp.MustCompile(`(?i)(?:^|[^a-zA-Z0-9_])seq\s*:\s*(\d+)\b`)

// extractExplicitSeqRefsOnly parses explicit "seq:<N>" references from text.
func extractExplicitSeqRefsOnly(text string) []int64 {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	matches := explicitSeqRefRe.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil
	}
	out := make([]int64, 0, len(matches))
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		v, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil || v <= 0 {
			continue
		}
		out = append(out, v)
	}
	return out
}

// countAdjudicatedPhase1Findings returns how many distinct Phase 1 finding seqs are cited by
// Phase 2 adjudication entries the anchor posted after the Phase 1 candidate findings. It is
// used to recover adjudication work already posted before a Phase 2 deadline fired.
// Callers must NOT hold am.mu while calling this function: it queries SQLite.
func (e *SwarmEngine) countAdjudicatedPhase1Findings(ar *activeRun, maxPhase1Seq int64, memberID string, findingSeqSet map[int64]bool) int {
	if e.store == nil || len(findingSeqSet) == 0 {
		return 0
	}
	qctx, qcancel := e.newTeardownDBCtx()
	entries, lerr := e.listAllEntries(qctx, ar.id)
	qcancel()
	if lerr != nil {
		log.Printf("swarm: list entries for phase2 partial adjudication %s/%s: %v", ar.id, memberID, lerr)
		return 0
	}
	covered := make(map[int64]bool, len(findingSeqSet))
	for _, entry := range entries {
		if entry.EntryKind != EntryAdjudication || entry.Seq <= maxPhase1Seq || entry.MemberID != memberID {
			continue
		}
		for _, ref := range extractExplicitSeqRefsOnly(entry.Title + " " + entry.Detail) {
			if findingSeqSet[ref] {
				covered[ref] = true
			}
		}
	}
	return len(covered)
}

// anchorAdjudicationSkipReason derives a concise, scrubbed reason explaining why the anchor's
// Phase 2 adjudication was skipped even though Phase 1 produced findings. It returns "" when
// no specific cause is known (for example when adjudication was never applicable).
func (e *SwarmEngine) anchorAdjudicationSkipReason(ar *activeRun) string {
	ar.mu.Lock()
	am := ar.members[ar.anchorID]
	anchorSID := ar.anchorSessionID
	canceled := ar.canceled
	costExceeded := ar.costExceeded
	ar.mu.Unlock()
	runCtxErr := ar.runCtx.Err()
	if am == nil {
		return ""
	}
	am.mu.Lock()
	status := am.status
	phase := am.phase
	errSummary := strings.TrimSpace(am.errorSummary)
	am.mu.Unlock()
	switch {
	case status == MemberTimedOut:
		return "anchor timed out in phase1; adjudication skipped"
	case status == MemberFailed:
		return "anchor failed in phase1; adjudication skipped"
	case phase == "phase1_only" && errSummary != "":
		if strings.HasPrefix(errSummary, "phase2 adjudication timed out") {
			// Preserve concise partial-progress detail while keeping the plain
			// "phase2 adjudication timed out" reason when nothing was adjudicated.
			if strings.HasPrefix(errSummary, "phase2 adjudication timed out (partial:") {
				if idx := strings.Index(errSummary, "): "); idx > 0 {
					return strings.TrimSpace(errSummary[:idx+1])
				}
			}
			return "phase2 adjudication timed out"
		}
		return "phase2 adjudication failed"
	case canceled || status == MemberCanceled:
		return "swarm canceled; adjudication skipped"
	case costExceeded:
		return "swarm cost cap reached; adjudication skipped"
	case runCtxErr != nil:
		return "swarm run context ended; adjudication skipped"
	case anchorSID == "":
		return "anchor session unavailable; adjudication skipped"
	}
	return ""
}

func (e *SwarmEngine) runAnchorAdjudication(ar *activeRun, findings []mcp.SwarmBoardEntry) bool {
	ar.mu.Lock()
	am := ar.members[ar.anchorID]
	anchorSID := ar.anchorSessionID
	ar.mu.Unlock()
	if am == nil || anchorSID == "" {
		return false
	}

	// maxPhase1Seq bounds the seq range of the Phase 1 candidate findings so Phase 2
	// adjudications posted after the deadline can be matched back to those findings.
	var maxPhase1Seq int64
	findingSeqSet := make(map[int64]bool, len(findings))
	for _, f := range findings {
		findingSeqSet[f.Seq] = true
		if f.Seq > maxPhase1Seq {
			maxPhase1Seq = f.Seq
		}
	}

	am.mu.Lock()
	am.status = MemberAdjudicating
	am.phase = "adjudicating"
	am.turnStreamedInputTokens = 0
	am.turnStreamedCachedTokens = 0
	am.turnStreamedOutputTokens = 0
	am.turnStreamedCostUSD = 0
	preToolCalls := am.toolCalls
	preInputTokens := am.inputTokens
	preOutputTokens := am.outputTokens
	prePostedEntries := am.postedEntries
	rowStart := am.toRowLocked(ar.id)
	am.mu.Unlock()
	// A dedicated fresh teardown context for the pre-turn progress write: reusing a context
	// that may already be expired would silently drop the adjudicating state.
	preCtx, preCancel := e.newTeardownDBCtx()
	if err := e.store.UpdateMemberProgress(preCtx, ar.id, am.plan.memberID, rowStart); err != nil {
		log.Printf("swarm: update anchor adjudicating %s/%s: %v", ar.id, am.plan.memberID, err)
	}
	preCancel()
	e.publishMemberDelta(ar, am, true)

	p2Timeout := time.Duration(e.swarmCfg.Phase2TimeoutSec) * time.Second
	if p2Timeout < 0 {
		p2Timeout = 0
	}
	p2WarnMargin, p2WrapUpMargin := swarmDeadlineMargins(p2Timeout)

	if e.mcp != nil {
		if !e.mcp.AdvanceTurn(anchorSID, 2) {
			log.Printf("swarm: advance anchor mcp turn 2 failed: session %s not registered", anchorSID)
		}
		if !e.mcp.SetSessionToolStepLimit(anchorSID, anchorPhase2MaxToolSteps) {
			log.Printf("swarm: set anchor mcp tool step limit failed: session %s not registered", anchorSID)
		}
	}

	p2Ctx, p2Cancel := context.WithCancel(ar.runCtx)
	defer p2Cancel()

	am.mu.Lock()
	am.cancel = p2Cancel
	am.mu.Unlock()

	adjPrompt := BuildAdjudicationPromptWithLanguage(findings, ar.lang)
	// Soft-deadline wrap-up: install the MCP deadline and one mid-turn wrap-up steer
	// only after RunTurn acquires its subprocess permit and starts execution.
	var (
		p2SteerMu       sync.Mutex
		stopWrapUpSteer func()
	)
	stopP2Steer := func() {
		p2SteerMu.Lock()
		fn := stopWrapUpSteer
		stopWrapUpSteer = nil
		p2SteerMu.Unlock()
		if fn != nil {
			fn()
		}
	}

	res, err := e.acp.RunTurn(p2Ctx, acp.TurnRequest{
		SessionID:            anchorSID,
		TurnSeq:              2,
		UserPrompt:           adjPrompt,
		MaxToolStepsOverride: anchorPhase2MaxToolSteps,
		WrapUpMarginOverride: p2WrapUpMargin,
		TurnTimeout:          p2Timeout,
		OnTurnExecutionStart: func(deadline time.Time) {
			if p2WrapUpMargin > 0 && !deadline.IsZero() && e.mcp != nil {
				if !e.mcp.SetSessionTurnDeadline(anchorSID, deadline, p2WarnMargin, p2WrapUpMargin) {
					log.Printf("swarm: set anchor mcp turn deadline failed: session %s not registered", anchorSID)
				}
			}
			stopP2Steer()
			nextStop := e.startSoftDeadlineSteer(am.plan.engineSpec, p2Ctx, anchorSID, 2, p2Timeout, p2WrapUpMargin)
			p2SteerMu.Lock()
			stopWrapUpSteer = nextStop
			p2SteerMu.Unlock()
		},
	})
	stopP2Steer()

	nowUnix := e.clock.Now().Unix()
	am.mu.Lock()
	am.cancel = nil
	if preToolCalls+res.ToolCalls > am.toolCalls {
		am.toolCalls = preToolCalls + res.ToolCalls
	}
	var remCost float64
	if res.Trace != nil && res.Trace.Usage != nil {
		u := res.Trace.Usage
		if remIn := u.InputTokens - am.turnStreamedInputTokens; remIn > 0 {
			am.inputTokens += remIn
		}
		if remCached := u.CachedReadTokens - am.turnStreamedCachedTokens; remCached > 0 {
			am.cachedInputTokens += remCached
		}
		if remOut := u.OutputTokens - am.turnStreamedOutputTokens; remOut > 0 {
			am.outputTokens += remOut
		}
		turnCost := e.estimateUsageCost(am.plan.engineID, am.plan.modelID, u)
		if rem := turnCost - am.turnStreamedCostUSD; rem > 0 {
			remCost = rem
			am.estCostUSD += remCost
		}
	}
	am.status = MemberDone
	turnFailure := acp.ClassifyEngineTurnFailure(acp.EngineFailureInput{
		Err:           err,
		ResponseText:  res.AssistantText,
		ToolCalls:     res.ToolCalls,
		InputTokens:   int(am.inputTokens - preInputTokens),
		OutputTokens:  int(am.outputTokens - preOutputTokens),
		HasBoardPosts: am.postedEntries > prePostedEntries,
	})
	adjudicated := !turnFailure.Failed
	if adjudicated {
		am.phase = "done"
		if txt := strings.TrimSpace(res.AssistantText); txt != "" {
			am.summaryText = procutil.TruncateUTF8Bytes(txt, maxMemberSummaryBytes)
		}
	} else {
		// Keep the anchor's Phase 1 findings intact (status stays done, phase1_only) but
		// record why Phase 2 did not complete instead of silently masking the failure.
		am.phase = "phase1_only"
		scrubbed := turnFailure.Summary()
		timedOut := p2Ctx.Err() == context.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded)
		// A Phase 2 deadline often fires during the wrap-up summary AFTER the anchor already
		// posted its adjudications. Recover the posted work from the board instead of
		// discarding a completed adjudication.
		covered := 0
		if timedOut && am.postedEntries > prePostedEntries {
			// countAdjudicatedPhase1Findings performs a SQLite query, so release am.mu
			// around it to keep the anchor member lock free of database I/O.
			memberID := am.plan.memberID
			am.mu.Unlock()
			covered = e.countAdjudicatedPhase1Findings(ar, maxPhase1Seq, memberID, findingSeqSet)
			am.mu.Lock()
		}
		switch {
		case timedOut && len(findingSeqSet) > 0 && covered >= len(findingSeqSet):
			// Every Phase 1 finding was adjudicated, so Phase 2 is effectively complete.
			adjudicated = true
			am.phase = "done"
			am.errorSummary = ""
			if strings.TrimSpace(am.summaryText) == "" {
				am.summaryText = "Phase 2 adjudicated all findings before final summary wrap-up."
			}
		case timedOut && covered > 0:
			am.errorSummary = procutil.TruncateUTF8Bytes(
				fmt.Sprintf("phase2 adjudication timed out (partial: %d/%d findings adjudicated): %s", covered, len(findingSeqSet), scrubbed),
				maxMemberErrBytes,
			)
		case timedOut:
			am.errorSummary = procutil.TruncateUTF8Bytes("phase2 adjudication timed out: "+scrubbed, maxMemberErrBytes)
		default:
			am.errorSummary = procutil.TruncateUTF8Bytes("phase2 adjudication failed: "+scrubbed, maxMemberErrBytes)
		}
	}
	am.finishedAt = &nowUnix
	rowEnd := am.toRowLocked(ar.id)
	am.mu.Unlock()

	if remCost > 0 {
		if _, exceeded := ar.addCost(remCost); exceeded {
			ar.runCancel()
		}
	}
	// Separate fresh teardown context AFTER the turn returns so a long Phase 2 turn (which can
	// outlive any earlier teardown context) still persists the final anchor state.
	postCtx, postCancel := e.newTeardownDBCtx()
	if uerr := e.store.UpdateMemberProgress(postCtx, ar.id, am.plan.memberID, rowEnd); uerr != nil {
		log.Printf("swarm: update anchor post-phase2 %s/%s: %v", ar.id, am.plan.memberID, uerr)
	}
	postCancel()
	e.publishMemberDelta(ar, am, true)
	return adjudicated
}

// startSoftDeadlineSteer launches a single cancellable goroutine that sends exactly one
// mid-turn wrap-up steer once the soft-deadline wrap-up window opens. The returned stop
// function must be called when the turn returns; it marks the steer as ended, cancels the
// steer context, closes the done channel and joins the goroutine so neither goroutines nor
// timers leak. Engines without mid-turn steering support (and openai_http engines) are
// skipped and get a no-op stop function.
func (e *SwarmEngine) startSoftDeadlineSteer(engineSpec config.EngineSpec, turnCtx context.Context, sessionID string, expectedTurnSeq int, turnTimeout, wrapUpMargin time.Duration) func() {
	if e.acp == nil || sessionID == "" || wrapUpMargin <= 0 || turnTimeout <= wrapUpMargin {
		return func() {}
	}
	if !engineSpec.SupportsMidTurnSteer || engineSpec.Kind == acp.OpenAIHTTPDriverKind {
		return func() {}
	}
	// Register the timer before the turn starts so the wrap-up window is measured from turn start.
	// A FakeClock timer must be registered eagerly so fake-clock tests stay deterministic, while
	// RealClock gets an owned *time.Timer that the goroutine stops on cleanup instead of leaking
	// a runtime timer until it fires.
	var (
		timerC    <-chan time.Time
		realTimer *time.Timer
	)
	if _, isReal := e.clock.(config.RealClock); isReal || e.clock == nil {
		realTimer = time.NewTimer(turnTimeout - wrapUpMargin)
		timerC = realTimer.C
	} else {
		timerC = e.clock.After(turnTimeout - wrapUpMargin)
	}
	done := make(chan struct{})
	// steerCtx lets the stop function abort an in-flight steer so a stale Phase 1 wrap-up steer
	// cannot race into the Phase 2 anchor turn.
	steerCtx, steerCancel := context.WithCancel(turnCtx)
	var ended atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	steerText := fmt.Sprintf(
		"Time budget wrap-up (%ds remaining before deadline): stop reading additional files, immediately post all remaining verified findings via ace_swarm_post, and output your concise final summary now.",
		int(wrapUpMargin.Seconds()),
	)
	go func() {
		defer wg.Done()
		defer func() {
			if realTimer != nil {
				realTimer.Stop()
			}
		}()
		select {
		case <-timerC:
			if ended.Load() || steerCtx.Err() != nil {
				return
			}
			if _, serr := e.acp.SteerActiveTurn(steerCtx, sessionID, expectedTurnSeq, steerText); serr != nil &&
				!errors.Is(serr, acp.ErrSessionNotFound) &&
				!errors.Is(serr, context.Canceled) &&
				!errors.Is(serr, context.DeadlineExceeded) {
				log.Printf("swarm: soft-deadline wrap-up steer %s: %v", sessionID, serr)
			}
		case <-done:
		case <-steerCtx.Done():
		}
	}()
	return func() {
		ended.Store(true)
		steerCancel()
		close(done)
		wg.Wait()
	}
}

func (e *SwarmEngine) releaseAnchorSession(ar *activeRun) {
	ar.mu.Lock()
	unpin := ar.anchorUnpin
	cleanup := ar.anchorCleanup
	ar.anchorUnpin = nil
	ar.anchorCleanup = nil
	ar.mu.Unlock()

	if unpin != nil {
		unpin()
	}
	if cleanup != nil {
		cleanup()
	}
}

// resolveSwarmLanguage selects the human-facing output language ("ja", "en", or "")
// from configured AgentLanguage, UILanguage, or Hiragana/Katakana presence in title/goal.
func resolveSwarmLanguage(settings config.UserSettings, title, goal string) string {
	switch lang := strings.ToLower(strings.TrimSpace(settings.AgentLanguage)); lang {
	case "ja", "en":
		return lang
	}
	switch lang := strings.ToLower(strings.TrimSpace(settings.UILanguage)); lang {
	case "ja", "en":
		return lang
	}
	if containsJapaneseKana(title) || containsJapaneseKana(goal) {
		return "ja"
	}
	return ""
}

func containsJapaneseKana(s string) bool {
	for _, r := range s {
		if r >= 0x3040 && r <= 0x30FF {
			return true
		}
	}
	return false
}

// BuildAdjudicationPrompt renders the concise Phase 2 adjudication prompt for a warm Anchor
// containing neutralized candidate findings from Phase 1.
func BuildAdjudicationPrompt(findings []mcp.SwarmBoardEntry) string {
	return BuildAdjudicationPromptWithLanguage(findings, "")
}

// BuildAdjudicationPromptWithLanguage renders the Phase 2 adjudication prompt for a warm Anchor
// with an optional human-facing output language ("ja", "en", or "" for unspecified).
func BuildAdjudicationPromptWithLanguage(findings []mcp.SwarmBoardEntry, lang string) string {
	var b strings.Builder
	b.WriteString(swarmDataBoundaryPrompt)
	b.WriteString("\n\n<adjudication-task>\n")
	b.WriteString("You are the Anchor performing Phase 2 adjudication over Phase 1 candidate findings.\n")
	b.WriteString("For each candidate finding below, verify whether it is a genuine defect or a false positive.\n")
	b.WriteString("Post one ace_swarm_post call per adjudicated finding with entry_kind=\"adjudication\", citing its seq:<N> in title/detail, and clearly stating Confirmed or Refuted (false positive) with brief evidence.\n")
	b.WriteString("Pace the turn to finish reliably within phase2_timeout_s: batch the verification reads for several findings into minimal tool calls instead of one read per finding, prioritize P0/P1 findings first so the highest-severity verdicts are posted even if a deadline nears, and keep each adjudication concise (1-3 sentences per finding).\n")
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "ja":
		b.WriteString("Language: keep seq:<N> and the verdict marker (Confirmed or Refuted) verbatim for mechanical synthesis, while writing the explanation and evidence commentary in natural Japanese.\n")
	case "en":
		b.WriteString("Language: keep seq:<N> and the verdict marker (Confirmed or Refuted) verbatim, and write the explanation and evidence commentary in clear, concise English.\n")
	}
	b.WriteString("</adjudication-task>\n\n<candidate-findings>\n")
	for _, f := range findings {
		fmt.Fprintf(&b, "- seq:%d member=%s severity=%s category=%s verification=%s file=%s:%d-%d symbol=%s\n",
			f.Seq,
			SanitizeSingleLineField(f.MemberID),
			SanitizeSingleLineField(f.Severity),
			SanitizeSingleLineField(f.Category),
			SanitizeSingleLineField(f.VerificationStatus),
			SanitizeSingleLineField(f.FilePath),
			f.LineStart, f.LineEnd,
			SanitizeSingleLineField(f.Symbol),
		)
		if t := SanitizeSingleLineField(f.Title); t != "" {
			fmt.Fprintf(&b, "  title: %s\n", t)
		}
		if d := SanitizeSingleLineField(procutil.TruncateUTF8Bytes(strings.TrimSpace(f.Detail), 512)); d != "" {
			fmt.Fprintf(&b, "  detail: %s\n", d)
		}
		if s := SanitizeSingleLineField(procutil.TruncateUTF8Bytes(strings.TrimSpace(f.EvidenceSnippet), 256)); s != "" {
			fmt.Fprintf(&b, "  snippet: %s\n", s)
		}
	}
	b.WriteString("</candidate-findings>")
	return b.String()
}

func (e *SwarmEngine) listAllEntries(ctx context.Context, runID string) ([]mcp.SwarmBoardEntry, error) {
	var all []mcp.SwarmBoardEntry
	var since int64
	for {
		page, nextSeq, err := e.store.ListEntries(ctx, runID, since, mcp.MaxSwarmBoardLimit)
		if err != nil {
			return all, err
		}
		if len(page) == 0 {
			break
		}
		all = append(all, page...)
		if nextSeq <= since || len(page) < mcp.MaxSwarmBoardLimit {
			break
		}
		since = nextSeq
	}
	return all, nil
}

func (e *SwarmEngine) persistEntryVerifications(ctx context.Context, entries []mcp.SwarmBoardEntry, verMap map[int64]string) {
	if len(verMap) == 0 {
		return
	}
	curBySeq := make(map[int64]string, len(entries))
	for _, entry := range entries {
		curBySeq[entry.Seq] = entry.VerificationStatus
	}
	for seq, status := range verMap {
		if status == "" || curBySeq[seq] == status {
			continue
		}
		if err := e.store.UpdateEntryVerification(ctx, seq, status); err != nil {
			log.Printf("swarm: update entry verification seq=%d status=%s: %v", seq, status, err)
		}
	}
}

func (ar *activeRun) collectRunningMembersLocked() ([]context.CancelFunc, []string) {
	var cancels []context.CancelFunc
	var sids []string
	for _, mid := range ar.memberOrder {
		am := ar.members[mid]
		if am == nil {
			continue
		}
		am.mu.Lock()
		if am.cancel != nil {
			cancels = append(cancels, am.cancel)
		}
		if am.status == MemberRunning || am.status == MemberAdjudicating || am.status == MemberQueued {
			sids = append(sids, am.sessionID)
		}
		am.mu.Unlock()
	}
	return cancels, sids
}

func (ar *activeRun) addCost(delta float64) (total float64, exceeded bool) {
	if delta <= 0 || math.IsNaN(delta) || math.IsInf(delta, 0) {
		return ar.currentTotalCost(), ar.isCostExceeded()
	}
	ar.mu.Lock()
	ar.totalCostUSD += delta
	total = ar.totalCostUSD
	if ar.maxCostUSD > 0 && ar.totalCostUSD >= ar.maxCostUSD && !ar.costExceeded {
		ar.costExceeded = true
		exceeded = true
	}
	ar.mu.Unlock()
	return total, exceeded
}

func (ar *activeRun) currentTotalCost() float64 {
	ar.mu.Lock()
	defer ar.mu.Unlock()
	return ar.totalCostUSD
}

func (am *activeMember) toRowLocked(runID string) MemberRow {
	return MemberRow{
		RunID:             runID,
		MemberID:          am.plan.memberID,
		Title:             am.plan.title,
		RoleKind:          am.plan.roleKind,
		EngineID:          am.plan.engineID,
		ModelID:           am.plan.modelID,
		Effort:            am.plan.effort,
		BehaviorProfileID: am.plan.profileID,
		PromptFocus:       am.plan.spec.PromptFocus,
		Status:            am.status,
		Phase:             am.phase,
		ToolCalls:         am.toolCalls,
		InputTokens:       am.inputTokens,
		CachedInputTokens: am.cachedInputTokens,
		OutputTokens:      am.outputTokens,
		EstCostUSD:        am.estCostUSD,
		SummaryText:       am.summaryText,
		ErrorSummary:      am.errorSummary,
		StartedAt:         cloneInt64Ptr(am.startedAt),
		FinishedAt:        cloneInt64Ptr(am.finishedAt),
	}
}

func (ar *activeRun) snapshotRows(status string, anchorAdj bool) (RunRow, []MemberRow) {
	ar.mu.Lock()
	order := append([]string(nil), ar.memberOrder...)
	memMap := make(map[string]*activeMember, len(ar.members))
	for k, v := range ar.members {
		memMap[k] = v
	}
	totalCost := ar.totalCostUSD
	ar.mu.Unlock()

	var originPtr *string
	if ar.originSessionID != "" {
		o := ar.originSessionID
		originPtr = &o
	}
	runRow := RunRow{
		ID:                ar.id,
		OriginSessionID:   originPtr,
		PrimaryProjectID:  cloneStrPtr(ar.primaryProjectID),
		Kind:              ar.kind,
		Preset:            ar.preset,
		IsolationMode:     ar.isolationMode,
		Title:             ar.title,
		Goal:              ar.goal,
		WorktreePath:      ar.worktreePath,
		BaseHeadSHA:       ar.preSctx.BaseHeadSHA,
		DiffRef:           ar.diffRef,
		Status:            status,
		Quorum:            ar.quorum,
		MaxCostUSD:        ar.maxCostUSD,
		EstCostUSD:        totalCost,
		AnchorAdjudicated: anchorAdj,
	}

	rows := make([]MemberRow, 0, len(order))
	for _, mid := range order {
		am := memMap[mid]
		if am == nil {
			continue
		}
		am.mu.Lock()
		rows = append(rows, am.toRowLocked(ar.id))
		am.mu.Unlock()
	}
	return runRow, rows
}

func buildRunErrorSummary(ar *activeRun, finalStatus string, members []MemberRow) string {
	switch finalStatus {
	case StatusCanceled:
		return "swarm run canceled"
	case StatusDone:
		return ""
	case StatusPartialDone:
		if ar.isCostExceeded() {
			return fmt.Sprintf("swarm cost cap %.2f USD reached; completed with partial quorum", ar.maxCostUSD)
		}
		return ""
	default:
		if ar.isCostExceeded() {
			return fmt.Sprintf("swarm cost cap %.2f USD reached before quorum", ar.maxCostUSD)
		}
		var errs []string
		for _, m := range members {
			if m.ErrorSummary != "" {
				errs = append(errs, fmt.Sprintf("%s: %s", m.MemberID, m.ErrorSummary))
			}
		}
		if len(errs) == 0 {
			return "swarm failed to reach quorum"
		}
		return procutil.TruncateUTF8Bytes(strings.Join(errs, "; "), maxMemberErrBytes)
	}
}

func (e *SwarmEngine) executeMember(ar *activeRun, am *activeMember) {
	defer func() {
		ar.mu.Lock()
		if ar.pendingPhase1 > 0 {
			ar.pendingPhase1--
		}
		if ar.pendingPhase1 == 0 {
			ar.signalMemberDone()
		}
		ar.mu.Unlock()
		ar.memberWG.Done()
	}()

	memberTimeout := ar.memberTimeout
	if am.plan.roleKind == RoleAnchor {
		memberTimeout = ar.anchorTimeout
	} else if !ar.explicitTimeout && isACPStdioEngine(am.plan.engineSpec) && ar.anchorTimeout > memberTimeout {
		// Lenses on the built-in acp_stdio driver run long analysis turns; when the
		// caller did not pin an explicit timeout, inherit the anchor budget.
		memberTimeout = ar.anchorTimeout
	}
	memberCtx, memberCancel := context.WithCancel(ar.runCtx)
	defer memberCancel()

	// Soft-deadline wiring: warn/wrap-up margins are installed inside OnTurnExecutionStart
	// once RunTurn acquires its subprocess permit so queued turns never burn their timeout.
	warnMargin, wrapUpMargin := swarmDeadlineMargins(memberTimeout)

	memberSID := am.sessionID

	am.mu.Lock()
	am.status = MemberQueued
	am.phase = "phase1"
	am.turnStreamedInputTokens = 0
	am.turnStreamedCachedTokens = 0
	am.turnStreamedOutputTokens = 0
	am.turnStreamedCostUSD = 0
	am.cancel = memberCancel
	alreadyCanceled := am.canceled
	am.mu.Unlock()
	if alreadyCanceled {
		memberCancel()
	}

	e.mu.Lock()
	e.memberSessions[memberSID] = &activeMemberRef{
		run:             ar,
		runID:           ar.id,
		memberID:        am.plan.memberID,
		roleKind:        am.plan.roleKind,
		isolationMode:   ar.isolationMode,
		originSessionID: ar.originSessionID,
	}
	e.mu.Unlock()

	var cleanupOnce sync.Once
	cleanupSession := func() {
		cleanupOnce.Do(func() {
			e.mu.Lock()
			delete(e.memberSessions, memberSID)
			e.mu.Unlock()

			cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer ccancel()
			if derr := e.acp.DeleteSession(cctx, memberSID); derr != nil && !errors.Is(derr, acp.ErrSessionNotFound) {
				log.Printf("swarm: delete member acp session %s: %v", memberSID, derr)
			}
			if e.mcp != nil {
				e.mcp.UnregisterSession(memberSID)
			}
		})
	}
	handedOffToPhase2 := false
	var anchorUnpin func()
	defer func() {
		if !handedOffToPhase2 {
			if anchorUnpin != nil {
				anchorUnpin()
			}
			cleanupSession()
		}
	}()

	anchorWarmPhase2 := am.plan.roleKind == RoleAnchor && ar.anchorAdjudicates
	prof := cloneProfile(am.plan.profile)
	prof.EditStrategy.Mode = "read_only"
	prof.EditStrategy.MaxSingleEditLines = 0
	prof.EditStrategy.BlockShellFileMutation = true
	// Swarm workers must route every tool call through MCP, never native engine tools.
	prof.EnginePassthrough.DisableNativeTools = true
	memberStaticPrefix := e.staticPrefixForMember(ar, am.plan.profileID, prof)

	polCtx := policy.SessionContext{
		SessionID:              memberSID,
		PrimaryProjectID:       cloneStrPtr(ar.primaryProjectID),
		WorktreePath:           ar.worktreePath,
		Mode:                   "ask_plan",
		EditStrategyMode:       "read_only",
		BlockShellFileMutation: true,
	}

	token := e.ipcToken
	var setupErr error
	if e.mcp != nil {
		tok, terr := mcp.GenerateIPCToken()
		if terr != nil {
			setupErr = fmt.Errorf("swarm: generate ipc token: %w", terr)
		} else {
			token = tok
			runIDCopy := ar.id
			memberIDCopy := am.plan.memberID
			mcpState := &mcp.SessionState{
				Policy:                polCtx,
				Profile:               prof,
				IsSwarmWorker:         true,
				SwarmIsolationMode:    ar.isolationMode,
				SwarmBoardReadable:    anchorWarmPhase2,
				EphemeralNoSessionRow: true,
				EnforceMaxToolSteps:   am.plan.engineSpec.Kind != acp.OpenAIHTTPDriverKind,
				MaxToolSteps:          am.plan.maxSteps,
				OnBlobSpilled: func(sha string) error {
					bctx, bcancel := context.WithTimeout(context.Background(), teardownDBTimeout)
					defer bcancel()
					return e.store.AppendMemberSpilledBlob(bctx, runIDCopy, memberIDCopy, sha)
				},
			}
			if rerr := e.mcp.RegisterSession(memberSID, token, mcpState); rerr != nil {
				setupErr = fmt.Errorf("swarm: register mcp session %s: %w", memberSID, rerr)
			} else if !e.mcp.AdvanceTurn(memberSID, 1) {
				setupErr = fmt.Errorf("swarm: advance mcp turn for %s failed", memberSID)
			}
		}
	}

	if setupErr == nil {
		var memberFallbacks []acp.FallbackCandidate
		if !am.plan.noFallback && len(am.plan.fallbacks) > 0 {
			memberFallbacks = make([]acp.FallbackCandidate, 0, len(am.plan.fallbacks))
			for _, fb := range am.plan.fallbacks {
				fbCopy := fb
				fbCopy.Profile = cloneProfile(fb.Profile)
				fbCopy.Profile.EditStrategy.Mode = "read_only"
				fbCopy.Profile.EditStrategy.MaxSingleEditLines = 0
				fbCopy.Profile.EditStrategy.BlockShellFileMutation = true
				fbCopy.Profile.EnginePassthrough.DisableNativeTools = true
				fbCopy.StaticPrefix = e.staticPrefixForMember(ar, fbCopy.Profile.ProfileID, fbCopy.Profile)
				memberFallbacks = append(memberFallbacks, fbCopy)
			}
		}
		sessCfg := acp.SessionConfig{
			SessionID:       memberSID,
			EngineID:        am.plan.engineID,
			EngineSpec:      am.plan.engineSpec,
			ModelID:         am.plan.modelID,
			RoleID:          am.plan.roleID,
			Profile:         prof,
			WorktreePath:    ar.worktreePath,
			StaticPrefix:    memberStaticPrefix,
			ACECommand:      e.aceCommand,
			IPCSock:         e.ipcSock,
			IPCToken:        token,
			RuntimeDir:      e.runtimeDir,
			SteerDir:        e.steerDir,
			SkillsAddDir:    e.skillsAddDir,
			KnowledgeDir:    e.knowledgeDir,
			VendorSkillsDir: e.vendorSkillsDir,
			Mode:            "ask_plan",
			Effort:          am.plan.effort,
			UnattendedMode:  false,
			Ephemeral:       true,
			PinOnTurnEnd:    anchorWarmPhase2,
			SubprocessDepth: 1,
			MaxToolSteps:    am.plan.maxSteps,
			WrapUpMargin:    wrapUpMargin,
			MaxCostUSD:      ar.maxCostUSD,
			PolicyContext:   polCtx,
			Fallbacks:       memberFallbacks,
			Visibility: &mcp.ToolVisibilityContext{
				Profile:               prof,
				IsSwarmWorker:         true,
				SwarmIsolationMode:    ar.isolationMode,
				SwarmBoardReadable:    anchorWarmPhase2,
				EphemeralNoSessionRow: true,
			},
			Callbacks: acp.WorkerCallbacks{
				OnUpdate: func(ev acp.UpdateEvent) {
					e.handleMemberUpdate(ar, am, ev)
				},
			},
		}
		if rerr := e.acp.RegisterSession(sessCfg); rerr != nil {
			setupErr = fmt.Errorf("swarm: register acp session %s: %w", memberSID, rerr)
		}
	}

	var (
		res     acp.TurnResult
		turnErr error
	)
	if setupErr != nil {
		turnErr = setupErr
	} else {
		prompt := BuildMemberAssignmentPromptWithDetails(am.plan.spec, am.plan.roleKind, ar.isolationMode, am.plan.maxSteps, memberTimeout, ar.lang, ar.anchorAdjudicates)
		var (
			startOnce       sync.Once
			steerMu         sync.Mutex
			stopWrapUpSteer func()
		)
		stopSteer := func() {
			steerMu.Lock()
			fn := stopWrapUpSteer
			stopWrapUpSteer = nil
			steerMu.Unlock()
			if fn != nil {
				fn()
			}
		}
		res, turnErr = e.acp.RunTurn(memberCtx, acp.TurnRequest{
			SessionID:   memberSID,
			TurnSeq:     1,
			UserPrompt:  prompt,
			TurnTimeout: memberTimeout,
			OnTurnExecutionStart: func(deadline time.Time) {
				startOnce.Do(func() {
					nowUnix := e.clock.Now().Unix()
					am.mu.Lock()
					am.status = MemberRunning
					am.startedAt = &nowUnix
					startRow := am.toRowLocked(ar.id)
					am.mu.Unlock()

					dbStartCtx, dbStartCancel := context.WithTimeout(context.Background(), teardownDBTimeout)
					if uerr := e.store.UpdateMemberProgress(dbStartCtx, ar.id, am.plan.memberID, startRow); uerr != nil {
						log.Printf("swarm: update member start %s/%s: %v", ar.id, am.plan.memberID, uerr)
					}
					dbStartCancel()
					e.publishMemberDelta(ar, am, true)
				})
				if wrapUpMargin > 0 && !deadline.IsZero() && e.mcp != nil {
					if !e.mcp.SetSessionTurnDeadline(memberSID, deadline, warnMargin, wrapUpMargin) {
						log.Printf("swarm: set mcp turn deadline for %s failed", memberSID)
					}
				}
				stopSteer()
				nextStop := e.startSoftDeadlineSteer(am.plan.engineSpec, memberCtx, memberSID, 1, memberTimeout, wrapUpMargin)
				steerMu.Lock()
				stopWrapUpSteer = nextStop
				steerMu.Unlock()
			},
		})
		stopSteer()
	}

	finUnix := e.clock.Now().Unix()
	var remCost float64
	am.mu.Lock()
	am.cancel = nil
	if res.ToolCalls > am.toolCalls {
		am.toolCalls = res.ToolCalls
	}
	if res.Trace != nil && res.Trace.Usage != nil {
		u := res.Trace.Usage
		if remIn := u.InputTokens - am.turnStreamedInputTokens; remIn > 0 {
			am.inputTokens += remIn
		}
		if remCached := u.CachedReadTokens - am.turnStreamedCachedTokens; remCached > 0 {
			am.cachedInputTokens += remCached
		}
		if remOut := u.OutputTokens - am.turnStreamedOutputTokens; remOut > 0 {
			am.outputTokens += remOut
		}
		turnCost := e.estimateUsageCost(am.plan.engineID, am.plan.modelID, u)
		if rem := turnCost - am.turnStreamedCostUSD; rem > 0 {
			remCost = rem
			am.estCostUSD += remCost
		}
	}
	turnInputTokens, turnOutputTokens := int(am.inputTokens), int(am.outputTokens)
	if res.Trace != nil && res.Trace.Usage != nil {
		turnInputTokens = int(res.Trace.Usage.InputTokens)
		turnOutputTokens = int(res.Trace.Usage.OutputTokens)
	}
	turnFailure := acp.ClassifyEngineTurnFailure(acp.EngineFailureInput{
		Err:           turnErr,
		ResponseText:  res.AssistantText,
		ToolCalls:     res.ToolCalls,
		InputTokens:   turnInputTokens,
		OutputTokens:  turnOutputTokens,
		HasBoardPosts: am.postedEntries > 0,
	})
	if !turnFailure.Failed {
		am.status = MemberDone
		if anchorWarmPhase2 {
			am.phase = "phase1_done"
		} else {
			am.phase = "done"
		}
		am.summaryText = procutil.TruncateUTF8Bytes(strings.TrimSpace(res.AssistantText), maxMemberSummaryBytes)
		am.finishedAt = &finUnix
	} else if turnErr != nil {
		switch {
		case errors.Is(turnErr, context.DeadlineExceeded):
			am.status = MemberTimedOut
		case am.canceled || ar.isCanceled() || errors.Is(turnErr, context.Canceled):
			am.status = MemberCanceled
		default:
			am.status = MemberFailed
		}
		am.errorSummary = procutil.TruncateUTF8Bytes(turnFailure.Summary(), maxMemberErrBytes)
		am.finishedAt = &finUnix
	} else {
		// An inline provider banner or an empty completion without a transport error means
		// the member produced no usable result, so it must never be reported as done.
		am.status = MemberFailed
		am.errorSummary = procutil.TruncateUTF8Bytes(turnFailure.Summary(), maxMemberErrBytes)
		am.finishedAt = &finUnix
	}
	endRow := am.toRowLocked(ar.id)
	am.mu.Unlock()

	if remCost > 0 {
		if _, exceeded := ar.addCost(remCost); exceeded {
			ar.runCancel()
		}
	}

	if !turnFailure.Failed && anchorWarmPhase2 && ar.runCtx.Err() == nil && !ar.isCanceled() && !ar.isCostExceeded() {
		if unpin, ok := e.acp.PinSessionDriver(memberSID); ok && unpin != nil {
			anchorUnpin = unpin
		}
		ar.mu.Lock()
		if ar.phase == phaseRunningMembers && !ar.canceled && !ar.costExceeded {
			ar.anchorSucceeded = true
			ar.anchorSessionID = memberSID
			ar.anchorUnpin = anchorUnpin
			ar.anchorCleanup = cleanupSession
			handedOffToPhase2 = true
		}
		ar.mu.Unlock()
	}

	dbEndCtx, dbEndCancel := context.WithTimeout(context.Background(), teardownDBTimeout)
	if uerr := e.store.UpdateMemberProgress(dbEndCtx, ar.id, am.plan.memberID, endRow); uerr != nil {
		log.Printf("swarm: update member end %s/%s: %v", ar.id, am.plan.memberID, uerr)
	}
	dbEndCancel()
	e.publishMemberDelta(ar, am, true)
}

func (e *SwarmEngine) handleMemberUpdate(ar *activeRun, am *activeMember, ev acp.UpdateEvent) {
	if ev.Kind == "fake_ready" {
		return
	}
	var deltaCost float64
	am.mu.Lock()
	switch ev.Kind {
	case "tool_call":
		id := strings.TrimSpace(ev.ToolCallID)
		if id != "" {
			if _, seen := am.seenToolIDs[id]; !seen {
				am.seenToolIDs[id] = struct{}{}
				am.toolCalls++
			}
		} else {
			am.toolCalls++
		}
	case "agent_message_chunk", "text_delta", "assistant_delta", "delta":
		if ev.Text != "" {
			am.textPreview = procutil.TruncateUTF8Bytes(am.textPreview+ev.Text, maxMemberPreviewBytes)
		}
	case "agent_thought_chunk":
		if ev.Reasoning != "" {
			am.reasoningPreview = procutil.TruncateUTF8Bytes(am.reasoningPreview+ev.Reasoning, maxMemberPreviewBytes)
		}
	case "usage_update":
		if ev.Usage != nil {
			// Live cumulative usage frames: track per-turn high-water marks so each streamed
			// delta is added exactly once and never double-counted at turn end.
			if ev.Usage.InputTokens > am.turnStreamedInputTokens {
				deltaIn := ev.Usage.InputTokens - am.turnStreamedInputTokens
				am.turnStreamedInputTokens = ev.Usage.InputTokens
				am.inputTokens += deltaIn
			}
			if ev.Usage.CachedReadTokens > am.turnStreamedCachedTokens {
				deltaCached := ev.Usage.CachedReadTokens - am.turnStreamedCachedTokens
				am.turnStreamedCachedTokens = ev.Usage.CachedReadTokens
				am.cachedInputTokens += deltaCached
			}
			if ev.Usage.OutputTokens > am.turnStreamedOutputTokens {
				deltaOut := ev.Usage.OutputTokens - am.turnStreamedOutputTokens
				am.turnStreamedOutputTokens = ev.Usage.OutputTokens
				am.outputTokens += deltaOut
			}
			cumCost := e.estimateUsageCost(am.plan.engineID, am.plan.modelID, ev.Usage)
			if rem := cumCost - am.turnStreamedCostUSD; rem > 0 {
				deltaCost = rem
				am.turnStreamedCostUSD = cumCost
				am.estCostUSD += rem
			}
		} else if ev.UsageUsed > am.turnStreamedInputTokens {
			deltaIn := ev.UsageUsed - am.turnStreamedInputTokens
			am.turnStreamedInputTokens = ev.UsageUsed
			am.inputTokens += deltaIn
			deltaCost = e.estimateUsageCost(am.plan.engineID, am.plan.modelID, &acp.SessionPromptUsage{InputTokens: deltaIn})
			am.turnStreamedCostUSD += deltaCost
			am.estCostUSD += deltaCost
		}
	}
	am.mu.Unlock()

	if deltaCost > 0 {
		if _, exceeded := ar.addCost(deltaCost); exceeded {
			ar.runCancel()
		}
	}
	e.publishMemberDelta(ar, am, false)
}

func (e *SwarmEngine) estimateUsageCost(engineID, modelID string, u *acp.SessionPromptUsage) float64 {
	if u == nil || e.quota == nil {
		return 0
	}
	insp, ok := e.quota.(quota.BucketPolicyInspector)
	if !ok {
		return 0
	}
	pol, found := insp.InspectBucketPolicy(engineID, modelID)
	if !found {
		return 0
	}
	_, cost := quota.EstimateCostUSD(
		u.InputTokens, u.CachedReadTokens, u.OutputTokens, u.TotalTokens,
		pol.PricingInputPerM, pol.PricingCachedInputPerM, pol.PricingOutputPerM,
	)
	return cost
}

func (e *SwarmEngine) publishMemberDelta(ar *activeRun, am *activeMember, force bool) {
	if e.bus == nil {
		return
	}
	now := e.clock.Now()
	am.mu.Lock()
	if !force && !am.lastDeltaSentAt.IsZero() && now.Sub(am.lastDeltaSentAt) < memberDeltaThrottle {
		am.mu.Unlock()
		return
	}
	am.lastDeltaSentAt = now
	payload := MemberDeltaPayload{
		RunID:             ar.id,
		MemberID:          am.plan.memberID,
		Phase:             am.phase,
		Status:            am.status,
		ToolCalls:         am.toolCalls,
		TextPreview:       am.textPreview,
		ReasoningPreview:  am.reasoningPreview,
		InputTokens:       am.inputTokens,
		CachedInputTokens: am.cachedInputTokens,
		OutputTokens:      am.outputTokens,
		EstCostUSD:        am.estCostUSD,
		TSMS:              now.UnixMilli(),
	}
	am.mu.Unlock()

	raw, err := json.Marshal(payload)
	if err != nil {
		log.Printf("swarm: marshal member delta %s/%s: %v", ar.id, payload.MemberID, err)
		return
	}
	e.bus.PublishEphemeral(notify.Event{
		Seq:       0,
		SessionID: ar.originSessionID,
		Layer:     1,
		Kind:      "swarm_member_delta",
		Summary:   fmt.Sprintf("swarm %s member %s: %s", ar.id, payload.MemberID, payload.Status),
		Payload:   string(raw),
		CreatedAt: now.Unix(),
	})
}

func (e *SwarmEngine) publishRunUpdated(ar *activeRun, status string, anchorAdj bool, estCostUSD float64) {
	if e.bus == nil {
		return
	}
	now := e.clock.Now()
	payload := map[string]any{
		"run_id":             ar.id,
		"kind":               ar.kind,
		"preset":             ar.preset,
		"title":              ar.title,
		"status":             status,
		"anchor_adjudicated": anchorAdj,
		"est_cost_usd":       estCostUSD,
		"ts_ms":              now.UnixMilli(),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		log.Printf("swarm: marshal swarm_updated %s: %v", ar.id, err)
		return
	}
	e.bus.PublishEphemeral(notify.Event{
		Seq:       0,
		SessionID: ar.originSessionID,
		Layer:     1,
		Kind:      "swarm_updated",
		Summary:   fmt.Sprintf("swarm %s: %s", ar.id, status),
		Payload:   string(raw),
		CreatedAt: now.Unix(),
	})
}

// ControlRun executes steer, add_member, cancel_member, or cancel on an active swarm run.
func (e *SwarmEngine) ControlRun(ctx context.Context, req mcp.SwarmControlRequest) (mcp.SwarmRunInfo, error) {
	if e == nil || e.store == nil {
		return mcp.SwarmRunInfo{}, errors.New("swarm: engine store not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runID := strings.TrimSpace(req.RunID)
	if runID == "" {
		return mcp.SwarmRunInfo{}, fmt.Errorf("%w: run_id is required", ErrSwarmInvalidSpec)
	}
	action := strings.TrimSpace(req.Action)

	e.mu.Lock()
	ar := e.active[runID]
	e.mu.Unlock()

	if ar == nil {
		info, err := e.store.GetRun(ctx, runID, false, 0, 0)
		if err != nil {
			return mcp.SwarmRunInfo{}, err
		}
		if action == "cancel" {
			return info, nil
		}
		return mcp.SwarmRunInfo{}, fmt.Errorf("%w: run %s is already terminal (%s)", ErrSwarmPhaseClosed, runID, info.Status)
	}

	switch action {
	case "steer":
		text := strings.TrimSpace(req.Text)
		if text == "" {
			return mcp.SwarmRunInfo{}, fmt.Errorf("%w: steer text is required", ErrSwarmInvalidSpec)
		}
		targetMID := strings.TrimSpace(req.MemberID)
		var targetSIDs []string
		ar.mu.Lock()
		if targetMID != "" {
			am := ar.members[targetMID]
			if am == nil {
				ar.mu.Unlock()
				return mcp.SwarmRunInfo{}, fmt.Errorf("%w: %s/%s", ErrSwarmMemberNotFound, runID, targetMID)
			}
			targetSIDs = append(targetSIDs, am.sessionID)
		} else {
			for _, mid := range ar.memberOrder {
				am := ar.members[mid]
				if am == nil {
					continue
				}
				am.mu.Lock()
				active := am.status == MemberRunning || am.status == MemberAdjudicating
				am.mu.Unlock()
				if active {
					targetSIDs = append(targetSIDs, am.sessionID)
				}
			}
		}
		ar.mu.Unlock()
		for _, sid := range targetSIDs {
			if _, serr := e.acp.Steer(ctx, sid, text); serr != nil && !errors.Is(serr, acp.ErrSessionNotFound) {
				return mcp.SwarmRunInfo{}, serr
			}
		}
		return e.GetRun(ctx, runID, false, 0, 0)

	case "add_member":
		return e.controlAddMember(ctx, ar, req.Member)

	case "cancel_member":
		targetMID := strings.TrimSpace(req.MemberID)
		if targetMID == "" {
			return mcp.SwarmRunInfo{}, fmt.Errorf("%w: member_id is required for cancel_member", ErrSwarmInvalidSpec)
		}
		ar.mu.Lock()
		am := ar.members[targetMID]
		if am == nil {
			ar.mu.Unlock()
			return mcp.SwarmRunInfo{}, fmt.Errorf("%w: %s/%s", ErrSwarmMemberNotFound, runID, targetMID)
		}
		am.mu.Lock()
		am.canceled = true
		cancelFn := am.cancel
		sid := am.sessionID
		am.mu.Unlock()
		ar.mu.Unlock()

		if cancelFn != nil {
			cancelFn()
		}
		if serr := e.acp.StopSession(ctx, sid); serr != nil && !errors.Is(serr, acp.ErrSessionNotFound) {
			return mcp.SwarmRunInfo{}, serr
		}
		return e.GetRun(ctx, runID, false, 0, 0)

	case "cancel":
		e.cancelActiveRun(ctx, ar)
		select {
		case <-ar.doneCh:
		case <-ctx.Done():
		}
		return e.GetRun(ctx, runID, false, 0, 0)

	default:
		return mcp.SwarmRunInfo{}, fmt.Errorf("%w: unsupported action %q", ErrSwarmInvalidSpec, action)
	}
}

func (e *SwarmEngine) controlAddMember(ctx context.Context, ar *activeRun, rawSpec *mcp.SwarmLensSpec) (mcp.SwarmRunInfo, error) {
	if rawSpec == nil {
		return mcp.SwarmRunInfo{}, fmt.Errorf("%w: member spec is required for add_member", ErrSwarmInvalidSpec)
	}
	spec := *rawSpec
	spec.ID = strings.TrimSpace(spec.ID)
	spec.Title = strings.TrimSpace(spec.Title)

	ar.mu.Lock()
	if e.isShuttingDown() || ar.canceled || ar.costExceeded || ar.runCtx.Err() != nil || ar.pendingPhase1 <= 0 || ar.phase != phaseRunningMembers {
		ar.mu.Unlock()
		return mcp.SwarmRunInfo{}, fmt.Errorf("%w: cannot add member to closing or non-phase1 run", ErrSwarmPhaseClosed)
	}
	if len(ar.members) >= ar.effectiveMaxCap {
		ar.mu.Unlock()
		return mcp.SwarmRunInfo{}, fmt.Errorf("%w: member count %d at cap %d", ErrSwarmCapExceeded, len(ar.members), ar.effectiveMaxCap)
	}
	if spec.ID != "" && ar.members[spec.ID] != nil {
		ar.mu.Unlock()
		return mcp.SwarmRunInfo{}, fmt.Errorf("%w: duplicate member id %q", ErrSwarmInvalidSpec, spec.ID)
	}
	ar.mu.Unlock()

	tempSpec := spec
	if tempSpec.ID == "" {
		tempSpec.ID = "lens-pending"
	}
	explicit := specExplicit{
		engine: strings.TrimSpace(spec.Engine) != "",
		model:  strings.TrimSpace(spec.Model) != "",
	}
	if !explicit.any() && ar.preset != "" {
		// Members added mid-run resolve the run's preset lens template the same way
		// the initial wave does.
		if presetCfg, ok := e.swarmCfg.Presets[ar.preset]; ok && len(presetCfg.Lenses) > 0 {
			var inheritedRoleTmpl bool
			tempSpec, inheritedRoleTmpl = e.inheritPresetLensDefaults(tempSpec, presetCfg.Lenses[0])
			if inheritedRoleTmpl {
				explicit.fromPresetTmpl = true
			}
		}
	}
	plan, err := e.resolveSingleMember(tempSpec, RoleLens, ar.kind, ar.isReview, ar.defaultMaxToolSteps, explicit)
	if err != nil {
		return mcp.SwarmRunInfo{}, err
	}
	if e.quota != nil {
		fbLenses, _, _, fbErr := e.applyCollapsedQuotaFallback(ctx, []resolvedMemberPlan{plan}, nil, 1)
		if fbErr != nil {
			return mcp.SwarmRunInfo{}, fbErr
		}
		if len(fbLenses) > 0 {
			plan = fbLenses[0]
		}
	}

	ar.mu.Lock()
	if e.isShuttingDown() || ar.canceled || ar.costExceeded || ar.runCtx.Err() != nil || ar.pendingPhase1 <= 0 || ar.phase != phaseRunningMembers {
		ar.mu.Unlock()
		return mcp.SwarmRunInfo{}, fmt.Errorf("%w: cannot add member to closing or non-phase1 run", ErrSwarmPhaseClosed)
	}
	if len(ar.members) >= ar.effectiveMaxCap {
		ar.mu.Unlock()
		return mcp.SwarmRunInfo{}, fmt.Errorf("%w: member count %d at cap %d", ErrSwarmCapExceeded, len(ar.members), ar.effectiveMaxCap)
	}
	if plan.rerouted && ar.fallbackMaxWorkers > 0 && ar.reroutedFallbackCount >= ar.fallbackMaxWorkers {
		ar.mu.Unlock()
		return mcp.SwarmRunInfo{}, fmt.Errorf("%w: fallback worker count %d at cap %d", ErrSwarmCapExceeded, ar.reroutedFallbackCount, ar.fallbackMaxWorkers)
	}
	memberID := spec.ID
	if memberID == "" {
		for {
			ar.nextAutoLensSeq++
			cand := fmt.Sprintf("lens-%d", ar.nextAutoLensSeq)
			if ar.members[cand] == nil {
				memberID = cand
				break
			}
		}
	} else if ar.members[memberID] != nil {
		ar.mu.Unlock()
		return mcp.SwarmRunInfo{}, fmt.Errorf("%w: duplicate member id %q", ErrSwarmInvalidSpec, memberID)
	}
	plan.memberID = memberID
	plan.spec.ID = memberID
	if plan.title == "" || plan.title == "lens-pending" {
		plan.title = memberID
		plan.spec.Title = memberID
	}

	am := &activeMember{
		plan:        plan,
		sessionID:   fmt.Sprintf("swarm-%s-%s", ar.id, memberID),
		status:      MemberQueued,
		phase:       "phase1",
		seenToolIDs: make(map[string]struct{}),
	}
	ar.members[memberID] = am
	ar.memberOrder = append(ar.memberOrder, memberID)
	if plan.rerouted {
		ar.reroutedFallbackCount++
	}
	ar.pendingPhase1++
	ar.memberWG.Add(1)
	ar.mu.Unlock()

	row := MemberRow{
		RunID:             ar.id,
		MemberID:          plan.memberID,
		Title:             plan.title,
		RoleKind:          RoleLens,
		EngineID:          plan.engineID,
		ModelID:           plan.modelID,
		Effort:            plan.effort,
		BehaviorProfileID: plan.profileID,
		PromptFocus:       plan.spec.PromptFocus,
		Status:            MemberQueued,
		Phase:             "phase1",
	}
	if ierr := e.store.InsertMember(ctx, row); ierr != nil {
		ar.mu.Lock()
		delete(ar.members, memberID)
		for i, id := range ar.memberOrder {
			if id == memberID {
				ar.memberOrder = append(ar.memberOrder[:i], ar.memberOrder[i+1:]...)
				break
			}
		}
		if plan.rerouted && ar.reroutedFallbackCount > 0 {
			ar.reroutedFallbackCount--
		}
		if ar.pendingPhase1 > 0 {
			ar.pendingPhase1--
		}
		if ar.pendingPhase1 == 0 {
			ar.signalMemberDone()
		}
		ar.mu.Unlock()
		ar.memberWG.Done()
		return mcp.SwarmRunInfo{}, ierr
	}

	go e.executeMember(ar, am)
	e.publishRunUpdated(ar, StatusRunning, false, ar.currentTotalCost())
	return e.GetRun(ctx, ar.id, false, 0, 0)
}

func (e *SwarmEngine) stopMemberSessionsConcurrently(ctx context.Context, sids []string) {
	if e.acp == nil || len(sids) == 0 {
		return
	}
	var wg sync.WaitGroup
	for _, sid := range sids {
		sid := sid
		wg.Add(1)
		go func() {
			defer wg.Done()
			if serr := e.acp.StopSession(ctx, sid); serr != nil && !errors.Is(serr, acp.ErrSessionNotFound) {
				log.Printf("swarm: stop member session %s on cancel: %v", sid, serr)
			}
		}()
	}
	wg.Wait()
}

func (e *SwarmEngine) cancelActiveRun(ctx context.Context, ar *activeRun) {
	if ar == nil {
		return
	}
	ar.mu.Lock()
	ar.canceled = true
	cancels, sids := ar.collectRunningMembersLocked()
	ar.mu.Unlock()

	ar.runCancel()
	for _, c := range cancels {
		c()
	}
	if e.acp != nil && len(sids) > 0 {
		stopCtx := ctx
		if stopCtx == nil || stopCtx.Err() != nil {
			var stopCancel context.CancelFunc
			stopCtx, stopCancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer stopCancel()
		}
		e.stopMemberSessionsConcurrently(stopCtx, sids)
	}
}

// PostEntry persists a structured swarm board entry from an active member session and broadcasts swarm_entry.
func (e *SwarmEngine) PostEntry(ctx context.Context, sessionID string, entry mcp.SwarmEntryInput) (mcp.SwarmBoardEntry, error) {
	if e == nil || e.store == nil {
		return mcp.SwarmBoardEntry{}, errors.New("swarm: engine store not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	sid := strings.TrimSpace(sessionID)
	e.mu.Lock()
	ref := e.memberSessions[sid]
	e.mu.Unlock()
	if ref == nil {
		return mcp.SwarmBoardEntry{}, fmt.Errorf("swarm: unknown active member session %q", sid)
	}

	entry.RunID = ref.runID
	entry.MemberID = ref.memberID
	posted, err := e.store.InsertEntry(ctx, entry, VerifyUnverified, e.clock.Now().Unix())
	if err != nil {
		return mcp.SwarmBoardEntry{}, err
	}
	// Track per-member board output so turn-failure classification can distinguish a member
	// that posted verified findings from one that died without producing anything.
	ref.run.mu.Lock()
	am := ref.run.members[ref.memberID]
	ref.run.mu.Unlock()
	if am != nil {
		am.mu.Lock()
		am.postedEntries++
		am.mu.Unlock()
	}

	if e.bus != nil {
		raw, merr := json.Marshal(posted)
		if merr != nil {
			log.Printf("swarm: marshal swarm_entry %s/%d: %v", posted.RunID, posted.Seq, merr)
		} else {
			summary := procutil.TruncateUTF8Bytes(
				fmt.Sprintf("[%s] %s: %s", posted.MemberID, posted.EntryKind, firstNonEmptyStr(posted.Title, posted.Detail)),
				db.MaxEventSummaryBytes,
			)
			e.bus.PublishEphemeral(notify.Event{
				Seq:       0,
				SessionID: ref.originSessionID,
				Layer:     1,
				Kind:      "swarm_entry",
				Summary:   summary,
				Payload:   string(raw),
				CreatedAt: posted.CreatedAt,
			})
		}
	}
	return posted, nil
}

// ReadBoard reads swarm board entries after sinceSeq for an active member session,
// enforcing blind isolation mode except for the Anchor during phaseAdjudicating.
func (e *SwarmEngine) ReadBoard(ctx context.Context, sessionID string, sinceSeq int64, limit int) ([]mcp.SwarmBoardEntry, int64, error) {
	if e == nil || e.store == nil {
		return nil, sinceSeq, errors.New("swarm: engine store not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	sid := strings.TrimSpace(sessionID)
	e.mu.Lock()
	ref := e.memberSessions[sid]
	e.mu.Unlock()
	if ref == nil {
		return nil, sinceSeq, fmt.Errorf("swarm: unknown active member session %q", sid)
	}

	phase := ref.run.currentPhase()
	if ref.isolationMode == IsolationBlind && (ref.roleKind != RoleAnchor || phase != phaseAdjudicating) {
		return nil, sinceSeq, errors.New("swarm: board reading is forbidden in blind isolation mode")
	}
	return e.store.ListEntries(ctx, ref.runID, sinceSeq, limit)
}

// WaitRun blocks until runID completes, ctx is canceled, or timeout expires, then returns the run snapshot.
func (e *SwarmEngine) WaitRun(ctx context.Context, runID string, timeout time.Duration) (mcp.SwarmRunInfo, error) {
	if e == nil || e.store == nil {
		return mcp.SwarmRunInfo{}, errors.New("swarm: engine store not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	maxDur := time.Duration(mcp.MaxSwarmWaitTimeoutSec) * time.Second
	if timeout > maxDur {
		timeout = maxDur
	}

	e.mu.Lock()
	ar := e.active[runID]
	e.mu.Unlock()

	if ar != nil {
		select {
		case <-ar.doneCh:
		case <-ctx.Done():
			return mcp.SwarmRunInfo{}, ctx.Err()
		case <-e.clock.After(timeout):
		}
	}
	return e.GetRun(ctx, runID, false, 0, 0)
}

// GetRun returns the persisted SwarmRunInfo snapshot for runID.
func (e *SwarmEngine) GetRun(ctx context.Context, runID string, includeEntries bool, sinceSeq int64, limit int) (mcp.SwarmRunInfo, error) {
	if e == nil || e.store == nil {
		return mcp.SwarmRunInfo{}, errors.New("swarm: engine store not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return e.store.GetRun(ctx, runID, includeEntries, sinceSeq, limit)
}

// ListRuns returns summarized swarm runs ordered newest-first.
func (e *SwarmEngine) ListRuns(ctx context.Context, activeOnly bool, originSessionID string, limit int) ([]mcp.SwarmRunSummary, error) {
	if e == nil || e.store == nil {
		return nil, errors.New("swarm: engine store not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return e.store.ListRuns(ctx, activeOnly, originSessionID, limit)
}

// RecoverInterrupted marks non-terminal runs/members from prior daemon processes as failed.
func (e *SwarmEngine) RecoverInterrupted(ctx context.Context) (int, error) {
	if e == nil || e.store == nil {
		return 0, errors.New("swarm: engine store not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return e.store.RecoverInterrupted(ctx, e.clock.Now().Unix())
}

func (e *SwarmEngine) cancelAndWaitRuns(ctx context.Context, runs []*activeRun) error {
	if len(runs) == 0 {
		return nil
	}
	var wg sync.WaitGroup
	for _, ar := range runs {
		ar := ar
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.cancelActiveRun(ctx, ar)
		}()
	}
	wg.Wait()
	for _, ar := range runs {
		select {
		case <-ar.doneCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// Shutdown prevents new runs, cancels all active runs, and waits for them to finish cleanly.
func (e *SwarmEngine) Shutdown(ctx context.Context) error {
	if e == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	e.mu.Lock()
	e.shuttingDown.Store(true)
	runs := make([]*activeRun, 0, len(e.active))
	for _, ar := range e.active {
		runs = append(runs, ar)
	}
	e.mu.Unlock()

	return e.cancelAndWaitRuns(ctx, runs)
}

// CancelAll cancels every currently active swarm run, waits for them to settle
// (bounded by ctx), and returns the number canceled.
func (e *SwarmEngine) CancelAll(ctx context.Context) int {
	if e == nil {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	e.mu.Lock()
	runs := make([]*activeRun, 0, len(e.active))
	for _, ar := range e.active {
		runs = append(runs, ar)
	}
	e.mu.Unlock()

	if err := e.cancelAndWaitRuns(ctx, runs); err != nil {
		log.Printf("swarm: CancelAll drain interrupted: %v", err)
	}
	return len(runs)
}

// CancelByOriginSession cancels all active swarm runs belonging to originSID, waits
// for them to settle (bounded by ctx), and returns the count.
func (e *SwarmEngine) CancelByOriginSession(ctx context.Context, originSID string) int {
	if e == nil {
		return 0
	}
	target := strings.TrimSpace(originSID)
	if target == "" {
		return 0
	}
	if ctx == nil {
		ctx = context.Background()
	}
	e.mu.Lock()
	var matched []*activeRun
	for _, ar := range e.active {
		if ar.originSessionID == target {
			matched = append(matched, ar)
		}
	}
	e.mu.Unlock()

	if err := e.cancelAndWaitRuns(ctx, matched); err != nil {
		log.Printf("swarm: CancelByOriginSession(%s) drain interrupted: %v", target, err)
	}
	return len(matched)
}

// ActiveRunCount returns the number of currently active in-memory swarm runs.
func (e *SwarmEngine) ActiveRunCount() int {
	if e == nil {
		return 0
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.active)
}

// SweepExpiredRuns deletes terminal swarm runs older than configured RetentionHours.
func (e *SwarmEngine) SweepExpiredRuns(ctx context.Context) (int64, error) {
	return e.SweepExpiredRunsWithTTL(ctx, 0)
}

// SweepExpiredRunsWithTTL deletes terminal swarm runs older than retentionSec
// (falling back to configured swarmCfg.RetentionHours / DefaultRetentionHours when retentionSec <= 0).
func (e *SwarmEngine) SweepExpiredRunsWithTTL(ctx context.Context, retentionSec int64) (int64, error) {
	if e == nil || e.store == nil {
		return 0, errors.New("swarm: engine store not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if retentionSec <= 0 {
		retHours := e.swarmCfg.RetentionHours
		if retHours <= 0 {
			retHours = DefaultRetentionHours
		}
		retentionSec = int64(retHours) * 3600
	}
	cutoffUnix := e.clock.Now().Unix() - retentionSec
	return e.store.PruneExpiredRuns(ctx, cutoffUnix)
}

// PruneExcessRuns deletes terminal swarm runs beyond the effective configured retention count.
func (e *SwarmEngine) PruneExcessRuns(ctx context.Context) (int64, error) {
	return e.PruneExcessRunsWithLimit(ctx, 0)
}

func (e *SwarmEngine) pruneExcessRunsExcluding(ctx context.Context, excludeRunID string) (int64, error) {
	return e.pruneExcessRunsWithLimitAndExclude(ctx, 0, excludeRunID)
}

// PruneExcessRunsWithLimit deletes terminal swarm runs beyond maxRuns (falling back to
// EffectiveSwarmMaxRetainedRuns or DefaultSwarmMaxRetainedRunsFor when maxRuns <= 0).
func (e *SwarmEngine) PruneExcessRunsWithLimit(ctx context.Context, maxRuns int) (int64, error) {
	return e.pruneExcessRunsWithLimitAndExclude(ctx, maxRuns, "")
}

func (e *SwarmEngine) pruneExcessRunsWithLimitAndExclude(ctx context.Context, maxRuns int, excludeRunID string) (int64, error) {
	if e == nil || e.store == nil {
		return 0, errors.New("swarm: engine store not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if maxRuns <= 0 {
		if e.settingsProvider != nil {
			maxRuns = config.EffectiveSwarmMaxRetainedRuns(e.settingsProvider(), e.swarmCfg)
		} else {
			maxRuns = config.DefaultSwarmMaxRetainedRunsFor(e.swarmCfg)
		}
	}
	return e.store.PruneExcessRunsExcluding(ctx, maxRuns, excludeRunID)
}

// DeleteRun cancels runID if active, waits for it to settle, and deletes it from SQLite.
func (e *SwarmEngine) DeleteRun(ctx context.Context, runID string) error {
	if e == nil || e.store == nil {
		return errors.New("swarm: engine store not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	e.mu.Lock()
	ar := e.active[runID]
	e.mu.Unlock()
	if ar != nil {
		e.cancelActiveRun(ctx, ar)
		select {
		case <-ar.doneCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return e.store.DeleteRun(ctx, runID)
}

func contextWithClockTimeout(parent context.Context, clock config.Clock, d time.Duration) (context.Context, context.CancelFunc, *atomic.Bool) {
	timedOut := &atomic.Bool{}
	if d <= 0 {
		ctx, cancel := context.WithCancel(parent)
		return ctx, cancel, timedOut
	}
	if _, isReal := clock.(config.RealClock); isReal || clock == nil {
		ctx, cancel := context.WithTimeout(parent, d)
		return ctx, cancel, timedOut
	}
	ctx, cancel := context.WithCancel(parent)
	ch := clock.After(d)
	go func() {
		select {
		case <-ch:
			timedOut.Store(true)
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel, timedOut
}

// newTeardownDBCtx returns a brand-new context bounded by teardownDBTimeout for a single short
// persistence stage. Callers must always defer or invoke the returned cancel. Every teardown
// stage (pre-Phase-2, anchor adjudication pre/post turn, and the final synthesis writes) must
// allocate its own context: sharing one context across stages lets a slow earlier stage (for
// example a long Phase 2 turn) expire it, silently failing every later persistence write.
func (e *SwarmEngine) newTeardownDBCtx() (context.Context, context.CancelFunc) {
	ctx, cancel, _ := contextWithClockTimeout(context.Background(), e.clock, teardownDBTimeout)
	return ctx, cancel
}

// swarmDeadlineMargins derives the soft-deadline warning and wrap-up margins for a turn
// timeout d. Very short timeouts (under 10s) get no soft margins because the whole turn is
// already inside any meaningful margin. Mid-length timeouts scale proportionally, while
// long timeouts clamp to absolute windows so warnings neither fire too early nor too late.
// Long-reasoning turns (d >= 360s, such as xhigh anchors) receive wider wrap-up and warning
// margins for adequate wrap-up headroom. The warning margin is always strictly greater than
// the wrap-up margin.
// isACPStdioEngine reports whether an engine speaks the built-in acp_stdio driver
// (an empty Kind defaults to that driver).
func isACPStdioEngine(spec config.EngineSpec) bool {
	k := strings.TrimSpace(spec.Kind)
	return k == "" || k == acp.DefaultDriverKind
}

func swarmDeadlineMargins(d time.Duration) (warnMargin, wrapUpMargin time.Duration) {
	switch {
	case d < 10*time.Second:
		return 0, 0
	case d < 60*time.Second:
		return d / 2, d / 4
	case d < 360*time.Second:
		wrapUpMargin = clampDuration(d/5, 30*time.Second, 60*time.Second)
		warnMargin = clampDuration(d/3, 50*time.Second, 100*time.Second)
	default:
		wrapUpMargin = clampDuration(d/5, 60*time.Second, 90*time.Second)
		warnMargin = clampDuration(d/3, 100*time.Second, 150*time.Second)
	}
	if warnMargin <= wrapUpMargin {
		warnMargin = wrapUpMargin + wrapUpMargin/2
	}
	return warnMargin, wrapUpMargin
}

func clampDuration(v, lo, hi time.Duration) time.Duration {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func cloneProfile(p config.ModelBehaviorProfile) config.ModelBehaviorProfile {
	cp := p
	if p.MatchPatterns != nil {
		cp.MatchPatterns = append([]string(nil), p.MatchPatterns...)
	}
	if p.WorkflowPolicy.Middleware != nil {
		cp.WorkflowPolicy.Middleware = append([]string(nil), p.WorkflowPolicy.Middleware...)
	}
	return cp
}

func cloneStrPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
