package acp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
	WorktreePath      string
	StaticPrefix      string
	MCPServers        []MCPServerSpec
	Profile           config.ModelBehaviorProfile
	Callbacks         WorkerCallbacks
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
	cfg       SessionConfig
	worker    *Worker
	caps      AgentCapabilities
	driverDir string
}

func newACPStdioDriver(ctx context.Context, cfg SessionConfig, limits DriverLimits) (EngineDriver, error) {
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
	pt, perr := renderPassthroughWithDefaultPath(cfg.EngineSpec, cfg.Profile, defaultPTPath)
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

	w, serr := SpawnWorker(WorkerConfig{
		Command:         cfg.EngineSpec.Command,
		Args:            args,
		Cwd:             cfg.WorktreePath,
		Env:             env,
		Clock:           limits.Clock,
		CancelGrace:     limits.CancelGrace,
		SIGTERMGrace:    limits.SIGTERMGrace,
		ActivityTimeout: limits.ActivityTimeout,
		Callbacks:       cfg.Callbacks,
	})
	if serr != nil {
		return nil, errors.Join(serr, cleanupDriverDir())
	}

	caps, ierr := w.Initialize(ctx)
	if ierr != nil {
		w.KillWorkerGroup()
		return nil, errors.Join(ierr, cleanupDriverDir())
	}

	return &acpStdioDriver{
		cfg:       cfg,
		worker:    w,
		caps:      caps,
		driverDir: driverDir,
	}, nil
}

func (d *acpStdioDriver) PID() int            { return d.worker.PID() }
func (d *acpStdioDriver) LastUsed() time.Time { return d.worker.LastUsed() }
func (d *acpStdioDriver) Touch()              { d.worker.Touch() }
func (d *acpStdioDriver) NotifyActivity()     { d.worker.NotifyActivity() }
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

func (d *acpStdioDriver) syncSessionModelAndMode(ctx context.Context, acpSID, modelID, mode string) error {
	meta, ok := d.worker.sessionMetaSnapshot(acpSID)
	if !ok {
		return nil
	}
	if meta.hasModels && strings.TrimSpace(modelID) != "" && meta.currentModelID != modelID {
		if err := d.worker.SessionSetModel(ctx, acpSID, modelID); err != nil {
			return err
		}
	}
	if meta.hasModes {
		if targetMode, supported := resolveACPMode(mode, meta.availableModes); supported && meta.currentModeID != targetMode {
			if err := d.worker.SessionSetMode(ctx, acpSID, targetMode); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *acpStdioDriver) NewSession(ctx context.Context, p DriverSessionParams) (string, error) {
	sid, err := d.worker.SessionNew(ctx, p.WorktreePath, p.MCPServers, p.StaticPrefix, d.includeSystemPromptAppend())
	if err != nil {
		return "", err
	}
	mode := p.Mode
	if mode == "" {
		mode = d.cfg.Mode
	}
	if err := d.syncSessionModelAndMode(ctx, sid, p.ModelID, mode); err != nil {
		return "", err
	}
	return sid, nil
}

func (d *acpStdioDriver) LoadSession(ctx context.Context, p DriverSessionParams) (string, error) {
	sid, err := d.worker.SessionLoad(ctx, p.ProviderSessionID, p.WorktreePath, p.MCPServers, p.StaticPrefix, d.includeSystemPromptAppend())
	if err != nil {
		return "", err
	}
	mode := p.Mode
	if mode == "" {
		mode = d.cfg.Mode
	}
	if err := d.syncSessionModelAndMode(ctx, sid, p.ModelID, mode); err != nil {
		return "", err
	}
	return sid, nil
}

func (d *acpStdioDriver) ForkSession(ctx context.Context, p DriverSessionParams) (string, error) {
	return d.worker.SessionFork(ctx, p.ProviderSessionID, p.WorktreePath, p.MCPServers)
}

func (d *acpStdioDriver) Prompt(ctx context.Context, providerSID string, blocks []PromptContentBlock) (SessionPromptResult, error) {
	return d.worker.SessionPrompt(ctx, providerSID, blocks)
}

func (d *acpStdioDriver) Steer(ctx context.Context, providerSID, text string) (bool, error) {
	if !d.cfg.EngineSpec.SupportsMidTurnSteer || providerSID == "" {
		return false, nil
	}
	if err := EnqueueSteer(ctx, d.cfg.SteerDir, providerSID, text); err != nil {
		return false, err
	}
	return true, nil
}

func (d *acpStdioDriver) CancelSession(providerSID string) error {
	return d.worker.SendCancelNotification(providerSID)
}
