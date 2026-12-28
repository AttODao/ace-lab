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

// UnattendedSetter is an optional interface implemented by EngineDrivers that support
// propagating live unattended mode changes to warm workers without restarting them.
type UnattendedSetter interface {
	SetUnattended(bool)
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
	if addDir != "" {
		args = append(args, "--add-dir", addDir)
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

	caps, ierr := w.Initialize(ctx)
	if ierr != nil {
		w.KillWorkerGroup()
		return nil, errors.Join(ierr, cleanupDriverDir())
	}

	d.worker = w
	d.caps = caps
	return d, nil
}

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

func stripModelEffortSuffix(modelID string) string {
	trimmed := strings.TrimSpace(modelID)
	for _, suffix := range []string{"-xhigh", "-high", "-medium", "-low"} {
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

func (d *acpStdioDriver) currentEffort() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.effort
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

func (d *acpStdioDriver) SetEffort(ctx context.Context, providerSessionID, effort string) error {
	effort = strings.TrimSpace(effort)
	if effort == "" || strings.TrimSpace(providerSessionID) == "" {
		return nil
	}

	d.mu.Lock()
	opts := cloneSessionConfigOptions(d.sessConfigs[providerSessionID])
	models := cloneSessionModelsState(d.sessModels[providerSessionID])
	d.mu.Unlock()

	if opt, found := findThoughtConfigOption(opts); found {
		if opt.CurrentValue == effort {
			d.mu.Lock()
			d.effort = effort
			d.mu.Unlock()
			return nil
		}
		res, err := d.worker.SessionSetConfigOption(ctx, providerSessionID, opt.ID, effort)
		if err != nil {
			return err
		}
		d.mu.Lock()
		if d.sessConfigs == nil {
			d.sessConfigs = make(map[string][]SessionConfigOption)
		}
		d.effort = effort
		if len(res.ConfigOptions) > 0 {
			d.sessConfigs[providerSessionID] = cloneSessionConfigOptions(res.ConfigOptions)
		} else {
			cur := d.sessConfigs[providerSessionID]
			for i := range cur {
				if cur[i].ID == opt.ID {
					cur[i].CurrentValue = effort
					break
				}
			}
			d.sessConfigs[providerSessionID] = cur
		}
		d.mu.Unlock()
		return nil
	}

	if models != nil && len(models.AvailableModels) > 0 {
		curModel := strings.TrimSpace(models.CurrentModelID)
		baseModel := stripModelEffortSuffix(curModel)
		if baseModel != "" {
			variantID := baseModel + "-" + effort
			if hasAvailableModel(models.AvailableModels, variantID) {
				if variantID != curModel {
					if err := d.worker.SessionSetModel(ctx, providerSessionID, variantID); err != nil {
						return err
					}
				}
				d.mu.Lock()
				d.effort = effort
				if d.sessModels[providerSessionID] != nil {
					d.sessModels[providerSessionID].CurrentModelID = variantID
				}
				d.mu.Unlock()
				return nil
			}
		}
	}

	d.mu.Lock()
	d.effort = effort
	d.mu.Unlock()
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
			if _, hasThoughtOpt := findThoughtConfigOption(meta.configOptions); !hasThoughtOpt {
				variantID := stripModelEffortSuffix(targetModel) + "-" + effort
				if hasAvailableModel(meta.models.AvailableModels, variantID) {
					targetModel = variantID
				}
			}
		}
		if meta.currentModelID != targetModel {
			if err := d.worker.SessionSetModel(ctx, acpSID, targetModel); err != nil {
				return err
			}
			d.mu.Lock()
			if d.sessModels[acpSID] != nil {
				d.sessModels[acpSID].CurrentModelID = targetModel
			}
			d.mu.Unlock()
		}
	}
	if meta.hasModes {
		if targetMode, supported := resolveACPMode(mode, meta.availableModes); supported && meta.currentModeID != targetMode {
			if err := d.worker.SessionSetMode(ctx, acpSID, targetMode); err != nil {
				return err
			}
		}
	}
	return d.SetEffort(ctx, acpSID, effort)
}

func (d *acpStdioDriver) NewSession(ctx context.Context, p DriverSessionParams) (string, error) {
	sid, err := d.worker.SessionNew(ctx, p.WorktreePath, p.MCPServers, p.StaticPrefix, d.includeSystemPromptAppend())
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
	sid, err := d.worker.SessionLoad(ctx, p.ProviderSessionID, p.WorktreePath, p.MCPServers, p.StaticPrefix, d.includeSystemPromptAppend())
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

func (d *acpStdioDriver) CancelSession(providerSID string) error {
	return d.worker.SendCancelNotification(providerSID)
}
