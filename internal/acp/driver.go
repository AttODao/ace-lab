package acp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/oklog/ulid/v2"
)

// LeaderLock holds the exclusive non-blocking flock on <runtimeDir>/leader.lock.
type LeaderLock struct {
	file *os.File
	path string
}

// AcquireLeaderLock acquires LOCK_EX|LOCK_NB on <runtimeDir>/leader.lock.
func AcquireLeaderLock(runtimeDir string) (*LeaderLock, error) {
	if strings.TrimSpace(runtimeDir) == "" {
		return nil, errors.New("acp: runtimeDir required for leader.lock")
	}
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		return nil, fmt.Errorf("acp: mkdir runtime dir: %w", err)
	}
	lockPath := filepath.Join(runtimeDir, "leader.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("acp: open leader.lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		cerr := f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errors.Join(fmt.Errorf("%w: %s", ErrLeaderLockHeld, lockPath), cerr)
		}
		return nil, errors.Join(fmt.Errorf("acp: flock leader.lock: %w", err), cerr)
	}
	return &LeaderLock{file: f, path: lockPath}, nil
}

// Release unlocks and closes the leader lockfile (leaving the file on disk to avoid inode races).
func (l *LeaderLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	uerr := syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	cerr := l.file.Close()
	l.file = nil
	return errors.Join(uerr, cerr)
}

// DefaultDriverKind is the built-in stdio JSON-RPC 2.0 ACP engine driver kind.
const DefaultDriverKind = "acp_stdio"

// DriverSessionParams carries session creation, resume, or fork parameters to an EngineDriver.
type DriverSessionParams struct {
	SessionID         string
	ProviderSessionID string // populated on LoadSession / ForkSession
	ModelID           string
	Mode              string
	Effort            string
	WorktreePath      string
	StaticPrefix      string
	MCPServers        []MCPServerSpec
	Profile           config.ModelBehaviorProfile
	Callbacks         WorkerCallbacks
}

// EffortUpdater is an optional interface implemented by EngineDrivers that support
// updating reasoning/thinking effort on a live warm session without restarting it.
type EffortUpdater interface {
	SetEffort(ctx context.Context, providerSessionID, effort string) error
}

// EffortInspector is an optional interface implemented by EngineDrivers that report
// the live reasoning/thinking effort active on a warm provider session.
type EffortInspector interface {
	CurrentEffort(acpSessionID string) string
}

// UnattendedSetter is an optional interface implemented by EngineDrivers that support
// propagating live unattended mode changes to warm workers without restarting them.
type UnattendedSetter interface {
	SetUnattended(bool)
}

// SystemPromptAppendInspector is an optional interface implemented by EngineDrivers that can
// report whether the live engine session actually advertised the ACP systemPrompt.append
// capability. Drivers that do not implement it are treated as "not confirmed", which makes the
// manager deliver StaticPrefix in-band on the first turn of a fresh session.
type SystemPromptAppendInspector interface {
	SystemPromptAppendConfirmed() bool
}

// DriverLimits carries clock and teardown/watchdog timing bounds for driver instantiation.
type DriverLimits struct {
	Clock           config.Clock
	CancelGrace     time.Duration
	SIGTERMGrace    time.Duration
	ActivityTimeout time.Duration
}

// EngineDriver abstracts an engine session runtime (ACP stdio subprocess or direct HTTP/local provider).
type EngineDriver interface {
	PID() int // OS PID for subprocess drivers; 0 for in-process/HTTP drivers
	LastUsed() time.Time
	Touch()
	NewSession(ctx context.Context, p DriverSessionParams) (providerSID string, err error)
	LoadSession(ctx context.Context, p DriverSessionParams) (providerSID string, err error)
	ForkSession(ctx context.Context, p DriverSessionParams) (providerSID string, err error)
	Prompt(ctx context.Context, providerSID string, blocks []PromptContentBlock) (SessionPromptResult, error)
	Steer(ctx context.Context, providerSID, text string) (delivered bool, err error)
	CancelSession(providerSID string) error
	Close() // <= 2.0s bounded teardown
}

// DriverFactory instantiates a live EngineDriver for a session configuration and timing limits.
type DriverFactory func(ctx context.Context, cfg SessionConfig, limits DriverLimits) (EngineDriver, error)

type acpStdioDriver struct {
	cfg         SessionConfig
	dialect     config.ACPDialectConfig
	worker      *Worker
	caps        AgentCapabilities
	driverDir   string
	mu          sync.Mutex
	effort      string
	sessConfigs map[string][]SessionConfigOption
	sessModels  map[string]*SessionModelsState
}

func newACPStdioDriver(ctx context.Context, cfg SessionConfig, limits DriverLimits) (EngineDriver, error) {
	if strings.TrimSpace(cfg.SteerDir) == "" && strings.TrimSpace(cfg.RuntimeDir) != "" {
		cfg.SteerDir = filepath.Join(cfg.RuntimeDir, "steer")
	}
	dialect := cfg.EngineSpec.EffectiveACPDialect()
	args := append([]string(nil), cfg.EngineSpec.Args...)
	var driverDir string
	if strings.TrimSpace(cfg.RuntimeDir) != "" {
		driverDir = filepath.Join(cfg.RuntimeDir, "drivers", ulid.Make().String())
		if err := os.MkdirAll(driverDir, 0o700); err != nil {
			return nil, fmt.Errorf("acp: mkdir driver runtime dir: %w", err)
		}
	}
	cleanupDriverDir := func() error {
		if driverDir == "" {
			return nil
		}
		if err := os.RemoveAll(driverDir); err != nil {
			return fmt.Errorf("acp: remove driver runtime dir %s: %w", driverDir, err)
		}
		return nil
	}

	addDir, herr := writeAddDirHooksInDir(driverDir, cfg.HookBinary, cfg.HookArgsPrefix, cfg.EngineSpec)
	if herr != nil {
		return nil, errors.Join(herr, cleanupDriverDir())
	}
	if addDir != "" && dialect.AddDirFlag != "" {
		args = append(args, dialect.AddDirFlag, addDir)
	}
	if skillsAddDir := strings.TrimSpace(cfg.SkillsAddDir); skillsAddDir != "" && dialect.AddDirFlag != "" {
		if addDir == "" || filepath.Clean(skillsAddDir) != filepath.Clean(addDir) {
			skillsRel := filepath.FromSlash(dialect.SkillsRelDir)
			if info, serr := os.Stat(filepath.Join(skillsAddDir, skillsRel)); serr == nil && info.IsDir() {
				args = append(args, dialect.AddDirFlag, skillsAddDir)
			}
		}
	}

	defaultPTPath := ""
	if driverDir != "" {
		defaultPTPath = filepath.Join(driverDir, "passthrough.json")
	}
	pt, perr := renderPassthroughWithDefaultPath(cfg.EngineSpec, cfg.Profile, defaultPTPath, cfg.Effort)
	if perr != nil {
		return nil, errors.Join(perr, cleanupDriverDir())
	}

	env := make([]EnvPair, 0, len(cfg.EngineSpec.Env)+len(pt.Env)+len(cfg.ExtraEnv)+4)
	for k, v := range cfg.EngineSpec.Env {
		env = append(env, EnvPair{Name: k, Value: v})
	}
	env = append(env, WorkerIPCEnv(cfg.IPCSock, cfg.IPCToken, cfg.SessionID, cfg.SteerDir)...)
	env = append(env, pt.Env...)
	env = append(env, cfg.ExtraEnv...)

	d := &acpStdioDriver{
		cfg:         cfg,
		dialect:     dialect,
		driverDir:   driverDir,
		effort:      strings.TrimSpace(cfg.Effort),
		sessConfigs: make(map[string][]SessionConfigOption),
		sessModels:  make(map[string]*SessionModelsState),
	}

	origOnUpdate := cfg.Callbacks.OnUpdate
	workerCallbacks := cfg.Callbacks
	if cfg.UnattendedMode {
		workerCallbacks.Unattended = true
	}
	workerCallbacks.OnUpdate = func(ev UpdateEvent) {
		if ev.Kind == "config_option_update" && len(ev.ConfigOptions) > 0 && strings.TrimSpace(ev.SessionID) != "" {
			d.mu.Lock()
			d.sessConfigs[ev.SessionID] = cloneSessionConfigOptions(ev.ConfigOptions)
			d.mu.Unlock()
		}
		if origOnUpdate != nil {
			origOnUpdate(ev)
		}
	}

	w, serr := SpawnWorker(WorkerConfig{
		Command:         cfg.EngineSpec.Command,
		Args:            args,
		Cwd:             cfg.WorktreePath,
		Env:             env,
		Clock:           limits.Clock,
		CancelGrace:     limits.CancelGrace,
		SIGTERMGrace:    limits.SIGTERMGrace,
		ActivityTimeout: limits.ActivityTimeout,
		Callbacks:       workerCallbacks,
	})
	if serr != nil {
		return nil, errors.Join(serr, cleanupDriverDir())
	}

	caps, ierr := w.InitializeForNamespace(ctx, dialect.SystemPromptMetaNamespace)
	if ierr != nil {
		w.KillWorkerGroup()
		return nil, errors.Join(ierr, cleanupDriverDir())
	}

	d.worker = w
	d.caps = caps
	return d, nil
}

var _ EffortUpdater = (*acpStdioDriver)(nil)
var _ EffortInspector = (*acpStdioDriver)(nil)
var _ UnattendedSetter = (*acpStdioDriver)(nil)
var _ driverHealthChecker = (*acpStdioDriver)(nil)

func (d *acpStdioDriver) PID() int            { return d.worker.PID() }
func (d *acpStdioDriver) LastUsed() time.Time { return d.worker.LastUsed() }
func (d *acpStdioDriver) Touch()              { d.worker.Touch() }
func (d *acpStdioDriver) NotifyActivity()     { d.worker.NotifyActivity() }
func (d *acpStdioDriver) Alive() bool         { return d != nil && d.worker != nil && !d.worker.isClosed() }
func (d *acpStdioDriver) SetUnattended(v bool) {
	if d == nil || d.worker == nil {
		return
	}
	d.worker.SetUnattended(v)
}
func (d *acpStdioDriver) Close() {
	d.worker.KillWorkerGroup()
	if d.driverDir != "" {
		if err := os.RemoveAll(d.driverDir); err != nil {
			return
		}
	}
}

func (d *acpStdioDriver) includeSystemPromptAppend() bool {
	return d.cfg.EngineSpec.SupportsSystemPromptAppend || d.caps.SystemPromptAppend
}

// SystemPromptAppendConfirmed reports whether the engine advertised systemPrompt.append during
// the ACP initialize handshake of this driver (used by the turn loop to fall back to in-band
// StaticPrefix delivery on engines such as agy-acp that never advertise it).
func (d *acpStdioDriver) SystemPromptAppendConfirmed() bool {
	if d == nil {
		return false
	}
	return d.caps.SystemPromptAppend
}

// systemPromptMetaNamespace returns the engine's resolved ACP dialect metadata namespace.
// An empty namespace falls back to defaultSystemPromptMetaNamespace (declared in protocol.go).
func (d *acpStdioDriver) systemPromptMetaNamespace() string {
	ns := strings.TrimSpace(d.dialect.SystemPromptMetaNamespace)
	if ns == "" {
		ns = defaultSystemPromptMetaNamespace
	}
	return ns
}

// sessionNew issues session/new with the frozen prefix append nested under the engine's
// resolved ACP dialect metadata namespace.
func (d *acpStdioDriver) sessionNew(ctx context.Context, cwd string, servers []MCPServerSpec, staticPrefix string) (string, error) {
	params := SessionNewParams{
		Cwd:        cwd,
		MCPServers: CanonicalizeMCPServers(servers),
	}
	if d.includeSystemPromptAppend() && staticPrefix != "" {
		params.Meta = BuildSystemPromptMetaWithNamespace(staticPrefix, d.systemPromptMetaNamespace())
	}
	var res SessionIDResult
	if err := d.worker.Call(ctx, "session/new", params, &res); err != nil {
		return "", err
	}
	if strings.TrimSpace(res.SessionID) == "" {
		return "", fmt.Errorf("%w: session/new returned empty sessionId", ErrInvalidWireFrame)
	}
	d.worker.recordSessionMeta(res.SessionID, res)
	d.worker.SetACPSessionID(res.SessionID)
	return res.SessionID, nil
}

// sessionLoad issues session/load with the engine's resolved ACP dialect metadata namespace.
func (d *acpStdioDriver) sessionLoad(ctx context.Context, acpSessionID, cwd string, servers []MCPServerSpec, staticPrefix string) (string, error) {
	params := SessionLoadParams{
		SessionID:  acpSessionID,
		Cwd:        cwd,
		MCPServers: CanonicalizeMCPServers(servers),
	}
	if d.includeSystemPromptAppend() && staticPrefix != "" {
		params.Meta = BuildSystemPromptMetaWithNamespace(staticPrefix, d.systemPromptMetaNamespace())
	}
	var res SessionIDResult
	if err := d.worker.Call(ctx, "session/load", params, &res); err != nil {
		return "", err
	}
	sid := res.SessionID
	if sid == "" {
		sid = acpSessionID
	}
	d.worker.recordSessionMeta(sid, res)
	d.worker.SetACPSessionID(sid)
	return sid, nil
}

func resolveACPMode(aceMode string, availableModes []string) (string, bool) {
	hasMode := func(id string) bool {
		for _, m := range availableModes {
			if m == id {
				return true
			}
		}
		return false
	}
	switch strings.TrimSpace(aceMode) {
	case "ask_plan":
		if hasMode("plan") {
			return "plan", true
		}
		return "", false
	case "act":
		if hasMode("accept-edits") {
			return "accept-edits", true
		}
		if hasMode("default") {
			return "default", true
		}
		return "", false
	default:
		return "", false
	}
}

func findThoughtConfigOption(opts []SessionConfigOption) (SessionConfigOption, bool) {
	for _, opt := range opts {
		if opt.Category == "thought_level" {
			return opt, true
		}
	}
	for _, opt := range opts {
		switch opt.ID {
		case "thought_level", "reasoning_effort", "effort":
			return opt, true
		}
	}
	return SessionConfigOption{}, false
}

var canonicalEffortLadder = []string{"low", "medium", "high", "xhigh", "max"}

func effortLadderIndex(level string) int {
	norm := strings.ToLower(strings.TrimSpace(level))
	for i, v := range canonicalEffortLadder {
		if v == norm {
			return i
		}
	}
	return -1
}

// EscalateEffortLevel steps one rung up the canonical effort ladder
// ("low" -> "medium" -> "high" -> "xhigh" -> "max"), clamped at "max".
func EscalateEffortLevel(current string) string {
	idx := effortLadderIndex(current)
	if idx < 0 {
		return "high"
	}
	if idx+1 >= len(canonicalEffortLadder) {
		return canonicalEffortLadder[len(canonicalEffortLadder)-1]
	}
	return canonicalEffortLadder[idx+1]
}

func stripModelEffortSuffix(modelID string) string {
	trimmed := strings.TrimSpace(modelID)
	for _, suffix := range []string{"-max", "-xhigh", "-high", "-medium", "-low"} {
		if strings.HasSuffix(trimmed, suffix) {
			return strings.TrimSuffix(trimmed, suffix)
		}
	}
	return trimmed
}

func hasAvailableModel(models []SessionModelInfo, targetID string) bool {
	for _, m := range models {
		if m.ModelID == targetID {
			return true
		}
	}
	return false
}

// clampEffortToSession maps target onto an effort value actually advertised by the live session.
// When a thought_level config option with non-empty Options is advertised, it returns target if
// advertised or else the highest advertised canonical rung <= target. Otherwise, when available
// models are advertised, it checks <baseModel>-<candidate> stepping down from target. It never
// returns an unadvertised value.
func clampEffortToSession(target string, opts []SessionConfigOption, models *SessionModelsState, currentModelID string) (clamped string, ok bool) {
	t := strings.TrimSpace(target)
	if t == "" {
		return "", false
	}
	targetIdx := effortLadderIndex(t)

	if opt, found := findThoughtConfigOption(opts); found && len(opt.Options) > 0 {
		for _, v := range opt.Options {
			if strings.EqualFold(strings.TrimSpace(v.Value), t) {
				return v.Value, true
			}
		}
		if targetIdx >= 0 {
			for i := targetIdx; i >= 0; i-- {
				cand := canonicalEffortLadder[i]
				for _, v := range opt.Options {
					if strings.EqualFold(strings.TrimSpace(v.Value), cand) {
						return v.Value, true
					}
				}
			}
		}
		return "", false
	}

	if models != nil && len(models.AvailableModels) > 0 {
		curModel := strings.TrimSpace(currentModelID)
		if curModel == "" {
			curModel = strings.TrimSpace(models.CurrentModelID)
		}
		baseModel := stripModelEffortSuffix(curModel)
		if baseModel == "" {
			return "", false
		}
		if hasAvailableModel(models.AvailableModels, baseModel+"-"+t) {
			return t, true
		}
		if targetIdx >= 0 {
			for i := targetIdx; i >= 0; i-- {
				cand := canonicalEffortLadder[i]
				if hasAvailableModel(models.AvailableModels, baseModel+"-"+cand) {
					return cand, true
				}
			}
		}
		return "", false
	}

	return "", false
}

func (d *acpStdioDriver) currentEffort() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.effort
}

// CurrentEffort returns the active reasoning/thinking effort reported for acpSessionID
// from live config options or model suffix, falling back to the driver's tracked effort.
func (d *acpStdioDriver) CurrentEffort(acpSessionID string) string {
	if d == nil {
		return ""
	}
	sid := strings.TrimSpace(acpSessionID)
	d.mu.Lock()
	defer d.mu.Unlock()
	if sid != "" {
		if opt, found := findThoughtConfigOption(d.sessConfigs[sid]); found {
			if cur := strings.TrimSpace(opt.CurrentValue); cur != "" {
				return cur
			}
		}
		if m := d.sessModels[sid]; m != nil {
			curModel := strings.TrimSpace(m.CurrentModelID)
			if curModel != "" {
				base := stripModelEffortSuffix(curModel)
				if base != curModel && len(curModel) > len(base)+1 {
					return strings.TrimPrefix(curModel[len(base):], "-")
				}
			}
		}
	}
	return strings.TrimSpace(d.effort)
}

func (d *acpStdioDriver) cacheSessionMeta(providerSessionID string) {
	if strings.TrimSpace(providerSessionID) == "" || d.worker == nil {
		return
	}
	meta, ok := d.worker.sessionMetaSnapshot(providerSessionID)
	if !ok {
		return
	}
	d.mu.Lock()
	if d.sessConfigs == nil {
		d.sessConfigs = make(map[string][]SessionConfigOption)
	}
	if d.sessModels == nil {
		d.sessModels = make(map[string]*SessionModelsState)
	}
	if len(meta.configOptions) > 0 {
		d.sessConfigs[providerSessionID] = cloneSessionConfigOptions(meta.configOptions)
	} else {
		delete(d.sessConfigs, providerSessionID)
	}
	if meta.models != nil {
		d.sessModels[providerSessionID] = cloneSessionModelsState(meta.models)
	} else {
		delete(d.sessModels, providerSessionID)
	}
	d.mu.Unlock()
}

func isInvalidParamsRPCError(err error) bool {
	var rpcErr *RPCError
	return errors.As(err, &rpcErr) && rpcErr.Code == -32602
}

func findOptionValue(options []SessionConfigOptionValue, target string) (string, bool) {
	t := strings.TrimSpace(target)
	for _, v := range options {
		if strings.EqualFold(strings.TrimSpace(v.Value), t) {
			return v.Value, true
		}
	}
	return "", false
}

func pruneRejectedOptionValues(options []SessionConfigOptionValue, rejected map[string]bool) []SessionConfigOptionValue {
	if len(options) == 0 || len(rejected) == 0 {
		return options
	}
	filtered := make([]SessionConfigOptionValue, 0, len(options))
	for _, v := range options {
		if rejected[strings.ToLower(strings.TrimSpace(v.Value))] {
			continue
		}
		filtered = append(filtered, v)
	}
	return filtered
}

func (d *acpStdioDriver) pruneSessionOptionValuesLocked(providerSessionID, optID string, rejected map[string]bool) {
	if len(rejected) == 0 {
		return
	}
	cur := d.sessConfigs[providerSessionID]
	for i := range cur {
		if cur[i].ID == optID {
			cur[i].Options = pruneRejectedOptionValues(cur[i].Options, rejected)
			break
		}
	}
	d.sessConfigs[providerSessionID] = cur
}

func (d *acpStdioDriver) recordAppliedEffort(providerSessionID, optID, applied string, res SessionSetConfigOptionResult, rejected map[string]bool) {
	d.mu.Lock()
	if d.sessConfigs == nil {
		d.sessConfigs = make(map[string][]SessionConfigOption)
	}
	d.effort = applied
	if len(res.ConfigOptions) > 0 {
		d.sessConfigs[providerSessionID] = cloneSessionConfigOptions(res.ConfigOptions)
	} else {
		cur := d.sessConfigs[providerSessionID]
		for i := range cur {
			if cur[i].ID == optID {
				cur[i].CurrentValue = applied
				cur[i].Options = pruneRejectedOptionValues(cur[i].Options, rejected)
				break
			}
		}
		d.sessConfigs[providerSessionID] = cur
	}
	d.mu.Unlock()
}

func (d *acpStdioDriver) SetEffort(ctx context.Context, providerSessionID, effort string) error {
	effort = strings.TrimSpace(effort)
	if effort == "" || strings.TrimSpace(providerSessionID) == "" {
		return nil
	}

	d.mu.Lock()
	opts := cloneSessionConfigOptions(d.sessConfigs[providerSessionID])
	models := cloneSessionModelsState(d.sessModels[providerSessionID])
	d.mu.Unlock()

	curModel := ""
	if models != nil {
		curModel = strings.TrimSpace(models.CurrentModelID)
	}

	if opt, found := findThoughtConfigOption(opts); found && len(opt.Options) > 0 {
		clamped, ok := clampEffortToSession(effort, opts, models, curModel)
		if !ok {
			if effortLadderIndex(effort) < 0 {
				return &RPCError{
					Code:    -32602,
					Message: fmt.Sprintf("invalid effort value %q for config option %q", effort, opt.ID),
				}
			}
			return nil
		}
		if opt.CurrentValue == clamped {
			d.mu.Lock()
			d.effort = clamped
			d.mu.Unlock()
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		res, err := d.worker.SessionSetConfigOption(ctx, providerSessionID, opt.ID, clamped)
		if err == nil {
			d.recordAppliedEffort(providerSessionID, opt.ID, clamped, res, nil)
			return nil
		}
		clampedIdx := effortLadderIndex(clamped)
		if !isInvalidParamsRPCError(err) || clampedIdx < 0 {
			return err
		}

		rejected := map[string]bool{strings.ToLower(strings.TrimSpace(clamped)): true}
		for i := clampedIdx - 1; i >= 0; i-- {
			rung := canonicalEffortLadder[i]

			d.mu.Lock()
			latestOpts := cloneSessionConfigOptions(d.sessConfigs[providerSessionID])
			d.mu.Unlock()

			curOpt := opt
			if latestOpt, latestFound := findThoughtConfigOption(latestOpts); latestFound && len(latestOpt.Options) > 0 {
				curOpt = latestOpt
			} else if len(latestOpts) > 0 {
				d.mu.Lock()
				d.effort = strings.TrimSpace(latestOpt.CurrentValue)
				d.mu.Unlock()
				return nil
			}

			stale := false
			for _, v := range curOpt.Options {
				if rejected[strings.ToLower(strings.TrimSpace(v.Value))] {
					stale = true
					break
				}
			}

			cand, advertised := findOptionValue(curOpt.Options, rung)
			if !advertised {
				if !stale {
					continue
				}
				cand = rung
			}

			if strings.EqualFold(strings.TrimSpace(curOpt.CurrentValue), strings.TrimSpace(cand)) {
				d.mu.Lock()
				d.effort = cand
				d.pruneSessionOptionValuesLocked(providerSessionID, curOpt.ID, rejected)
				d.mu.Unlock()
				return nil
			}

			if err := ctx.Err(); err != nil {
				return err
			}
			stepRes, stepErr := d.worker.SessionSetConfigOption(ctx, providerSessionID, curOpt.ID, cand)
			if stepErr == nil {
				d.recordAppliedEffort(providerSessionID, curOpt.ID, cand, stepRes, rejected)
				return nil
			}
			if !isInvalidParamsRPCError(stepErr) {
				return stepErr
			}
			rejected[strings.ToLower(strings.TrimSpace(cand))] = true
		}
		d.mu.Lock()
		finalOpt := opt
		if latestOpt, latestFound := findThoughtConfigOption(d.sessConfigs[providerSessionID]); latestFound {
			finalOpt = latestOpt
		}
		d.effort = strings.TrimSpace(finalOpt.CurrentValue)
		d.pruneSessionOptionValuesLocked(providerSessionID, finalOpt.ID, rejected)
		d.mu.Unlock()
		return nil
	}

	if models != nil && len(models.AvailableModels) > 0 {
		clamped, ok := clampEffortToSession(effort, nil, models, curModel)
		if !ok {
			return nil
		}
		baseModel := stripModelEffortSuffix(curModel)
		if baseModel != "" {
			variantID := baseModel + "-" + clamped
			if hasAvailableModel(models.AvailableModels, variantID) {
				if variantID != curModel {
					if err := d.worker.SessionSetModel(ctx, providerSessionID, variantID); err != nil {
						// Resync the driver cache with the engine-reported session state before
						// surfacing the error (e.g. ErrModelMismatch recorded the model the engine
						// actually selected), instead of keeping the stale pre-switch cache.
						d.cacheSessionMeta(providerSessionID)
						return err
					}
				}
				d.mu.Lock()
				d.effort = clamped
				if d.sessModels[providerSessionID] != nil {
					d.sessModels[providerSessionID].CurrentModelID = variantID
				}
				d.mu.Unlock()
				return nil
			}
		}
		return nil
	}

	return nil
}

func (d *acpStdioDriver) syncSessionModelAndMode(ctx context.Context, acpSID, modelID, mode, effort string) error {
	effort = strings.TrimSpace(effort)
	meta, ok := d.worker.sessionMetaSnapshot(acpSID)
	if !ok {
		return d.SetEffort(ctx, acpSID, effort)
	}
	targetModel := strings.TrimSpace(modelID)
	if meta.hasModels && targetModel != "" {
		if effort != "" && meta.models != nil {
			if opt, hasThoughtOpt := findThoughtConfigOption(meta.configOptions); !hasThoughtOpt || len(opt.Options) == 0 {
				if clamped, ok := clampEffortToSession(effort, nil, meta.models, targetModel); ok {
					variantID := stripModelEffortSuffix(targetModel) + "-" + clamped
					if hasAvailableModel(meta.models.AvailableModels, variantID) {
						targetModel = variantID
					}
				}
			}
		}
		if meta.currentModelID != targetModel {
			if err := d.worker.SessionSetModel(ctx, acpSID, targetModel); err != nil {
				// Resync the driver cache with the engine-reported session state before
				// surfacing the error: on ErrModelMismatch the worker recorded the model the
				// engine actually activated (and cleared stale configOptions CurrentValue), so
				// d.sessModels/d.sessConfigs must not keep the stale pre-switch cache. The
				// requested target model is never written into d.sessModels here.
				d.cacheSessionMeta(acpSID)
				return err
			}
			d.cacheSessionMeta(acpSID)
			d.mu.Lock()
			if d.sessModels[acpSID] != nil {
				d.sessModels[acpSID].CurrentModelID = targetModel
			}
			d.mu.Unlock()
		}
	}
	// Ephemeral and toolless internal sessions (ProposalAdjudicator, Reviewer, Selector,
	// SwarmEngine workers) skip session/set_mode("plan") to avoid agy's ~2,000-token
	// /plan template injection. Mechanical read-only safety is still enforced by the
	// Policy Broker, PreToolUse hooks, and DisableAllTools. Interactive non-ephemeral
	// ask_plan sessions keep the plan mode switch unchanged.
	if meta.hasModes && !d.cfg.DisableAllTools && !d.cfg.Ephemeral {
		if targetMode, supported := resolveACPMode(mode, meta.availableModes); supported && meta.currentModeID != targetMode {
			if err := d.worker.SessionSetMode(ctx, acpSID, targetMode); err != nil {
				return err
			}
		}
	}
	return d.SetEffort(ctx, acpSID, effort)
}

func (d *acpStdioDriver) NewSession(ctx context.Context, p DriverSessionParams) (string, error) {
	sid, err := d.sessionNew(ctx, p.WorktreePath, p.MCPServers, p.StaticPrefix)
	if err != nil {
		return "", err
	}
	d.cacheSessionMeta(sid)
	mode := p.Mode
	if mode == "" {
		mode = d.cfg.Mode
	}
	effort := strings.TrimSpace(p.Effort)
	if effort == "" {
		effort = d.currentEffort()
	}
	if err := d.syncSessionModelAndMode(ctx, sid, p.ModelID, mode, effort); err != nil {
		return "", err
	}
	return sid, nil
}

func (d *acpStdioDriver) LoadSession(ctx context.Context, p DriverSessionParams) (string, error) {
	sid, err := d.sessionLoad(ctx, p.ProviderSessionID, p.WorktreePath, p.MCPServers, p.StaticPrefix)
	if err != nil {
		return "", err
	}
	d.cacheSessionMeta(sid)
	mode := p.Mode
	if mode == "" {
		mode = d.cfg.Mode
	}
	effort := strings.TrimSpace(p.Effort)
	if effort == "" {
		effort = d.currentEffort()
	}
	if err := d.syncSessionModelAndMode(ctx, sid, p.ModelID, mode, effort); err != nil {
		return "", err
	}
	return sid, nil
}

func (d *acpStdioDriver) ForkSession(ctx context.Context, p DriverSessionParams) (string, error) {
	sid, err := d.worker.SessionFork(ctx, p.ProviderSessionID, p.WorktreePath, p.MCPServers)
	if err != nil {
		return "", err
	}
	d.cacheSessionMeta(sid)
	mode := p.Mode
	if mode == "" {
		mode = d.cfg.Mode
	}
	effort := strings.TrimSpace(p.Effort)
	if effort == "" {
		effort = d.currentEffort()
	}
	if err := d.syncSessionModelAndMode(ctx, sid, p.ModelID, mode, effort); err != nil {
		return "", err
	}
	return sid, nil
}

func (d *acpStdioDriver) Prompt(ctx context.Context, providerSID string, blocks []PromptContentBlock) (SessionPromptResult, error) {
	return d.worker.SessionPrompt(ctx, providerSID, blocks)
}

func (d *acpStdioDriver) Steer(ctx context.Context, providerSID, text string) (bool, error) {
	if d == nil || !d.cfg.EngineSpec.SupportsMidTurnSteer {
		return false, nil
	}
	sid := strings.TrimSpace(providerSID)
	if sid == "" && d.worker != nil {
		sid = strings.TrimSpace(d.worker.ACPSessionID())
	}
	if sid == "" {
		return false, nil
	}
	steerDir := strings.TrimSpace(d.cfg.SteerDir)
	if steerDir == "" && strings.TrimSpace(d.cfg.RuntimeDir) != "" {
		steerDir = filepath.Join(d.cfg.RuntimeDir, "steer")
	}
	if steerDir == "" {
		return false, nil
	}
	if d.worker != nil {
		if err := d.worker.Steer(ctx, steerDir, sid, text); err != nil {
			if errors.Is(err, ErrWorkerClosed) {
				return false, nil
			}
			return false, err
		}
		return true, nil
	}
	if err := EnqueueSteer(ctx, steerDir, sid, text); err != nil {
		return false, err
	}
	return true, nil
}

// SteerEphemeral mirrors Steer but queues the steer message with
// SteerOptions{NoContinueOnStop: true} so a worker that stops mid-turn does not
// get re-continued solely to consume an ephemeral (repair/escalation) steer.
func (d *acpStdioDriver) SteerEphemeral(ctx context.Context, providerSID, text string) (bool, error) {
	if d == nil || !d.cfg.EngineSpec.SupportsMidTurnSteer {
		return false, nil
	}
	sid := strings.TrimSpace(providerSID)
	if sid == "" && d.worker != nil {
		sid = strings.TrimSpace(d.worker.ACPSessionID())
	}
	if sid == "" {
		return false, nil
	}
	steerDir := strings.TrimSpace(d.cfg.SteerDir)
	if steerDir == "" && strings.TrimSpace(d.cfg.RuntimeDir) != "" {
		steerDir = filepath.Join(d.cfg.RuntimeDir, "steer")
	}
	if steerDir == "" {
		return false, nil
	}
	if d.worker != nil {
		if d.worker.isClosed() {
			return false, nil
		}
		if err := EnqueueSteerWithOptions(ctx, steerDir, sid, text, SteerOptions{NoContinueOnStop: true}); err != nil {
			return false, err
		}
		return true, nil
	}
	if err := EnqueueSteerWithOptions(ctx, steerDir, sid, text, SteerOptions{NoContinueOnStop: true}); err != nil {
		return false, err
	}
	return true, nil
}

func (d *acpStdioDriver) CancelSession(providerSID string) error {
	return d.worker.SendCancelNotification(providerSID)
}
