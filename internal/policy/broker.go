// Package policy implements the hardened Policy Broker: deterministic shell lexing,
// default-deny read-only probe allowlisting with direct non-shell execution,
// symlink-safe canonical path resolution, worktree/scratch/3-strike boundaries,
// and shell file-mutation detection.
package policy

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/AttODao/ace-lab/internal/config"
)

// Sentinel errors returned by the Policy Broker.
var (
	ErrPolicyDenied                = errors.New("policy: denied")
	ErrEditHardLocked              = errors.New("policy: 3-strike edit hard lock active")
	ErrReplanRequired              = errors.New("policy: replan required before editing")
	ErrReadOnlyMode                = errors.New("policy: read-only mode forbids mutation")
	ErrOutsideScratchBoundary      = errors.New("policy: path outside projectless scratch boundary")
	ErrInvalidUnlockGuidance       = errors.New("policy: unlock guidance must be non-empty")
	ErrMacroFlagInjection          = errors.New("policy: macro flag injection denied")
	ErrMacroTemplateInvalid        = errors.New("policy: invalid macro template")
	ErrMacroMutatingInReadOnlyMode = errors.New("policy: mutating macro forbidden in read-only mode")
)

// AccessKind specifies whether a path check is for reading or writing.
type AccessKind uint8

const (
	AccessRead AccessKind = iota
	AccessWrite
)

// GateOutcome classifies gate/probe results for 3-Strike accounting.
type GateOutcome uint8

const (
	GatePassed GateOutcome = iota
	GateCodeFailure
	GateInfraError
)

// SessionContext carries the session state evaluated by the Policy Broker.
type SessionContext struct {
	SessionID               string
	PrimaryProjectID        *string
	WorktreePath            string
	LinkedProjectPaths      []string
	SkillsMountDir          string
	Mode                    string // "act" | "ask_plan"
	EditStrategyMode        string
	BlockShellFileMutation  bool
	ConsecutiveGateFailures int
	ReplanRequired          bool
}

// Option customizes a Broker instance.
type Option func(*Broker)

// WithConfigDir sets the daemon configuration directory protected from probes and writes.
func WithConfigDir(dir string) Option {
	return func(b *Broker) { b.configDir = dir }
}

// WithHomeDir overrides the home directory used for '~' expansion.
func WithHomeDir(dir string) Option {
	return func(b *Broker) { b.homeDir = dir }
}

// WithLookPath overrides exec.LookPath for bare binary resolution.
func WithLookPath(fn func(file string) (string, error)) Option {
	return func(b *Broker) {
		if fn != nil {
			b.lookPath = fn
		}
	}
}

// Broker enforces path, probe, shell, and 3-Strike security invariants.
type Broker struct {
	cfg            *config.DaemonConfig
	configDir      string
	homeDir        string
	lookPath       func(file string) (string, error)
	protectedPaths []string
}

// NewBroker constructs a Policy Broker from cfg and optional overrides.
func NewBroker(cfg *config.DaemonConfig, opts ...Option) *Broker {
	if cfg == nil {
		cfg = &config.DaemonConfig{}
	}
	b := &Broker{
		cfg:      cfg,
		lookPath: exec.LookPath,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return b
}

// RecordGateOutcome updates 3-Strike failure tracking.
// GateInfraError (block_no_strike) never increments ConsecutiveGateFailures.
func (b *Broker) RecordGateOutcome(sessionCtx *SessionContext, outcome GateOutcome) {
	if sessionCtx == nil {
		return
	}
	switch outcome {
	case GatePassed:
		sessionCtx.ConsecutiveGateFailures = 0
	case GateCodeFailure:
		sessionCtx.ConsecutiveGateFailures++
	case GateInfraError:
		// Intentionally do not increment ConsecutiveGateFailures.
	}
}

// UnlockSession clears the 3-Strike hard lock and replan flag when non-empty guidance is provided.
func (b *Broker) UnlockSession(sessionCtx *SessionContext, guidance string) error {
	if sessionCtx == nil {
		return fmt.Errorf("%w: nil session context", ErrPolicyDenied)
	}
	if strings.TrimSpace(guidance) == "" {
		return fmt.Errorf("%w: guidance required", ErrInvalidUnlockGuidance)
	}
	sessionCtx.ConsecutiveGateFailures = 0
	sessionCtx.ReplanRequired = false
	return nil
}

func (b *Broker) wrapMutationErr(sessionCtx SessionContext, msg string) error {
	switch {
	case sessionCtx.ConsecutiveGateFailures >= 3:
		return fmt.Errorf("%w: %w: %s", ErrPolicyDenied, ErrEditHardLocked, msg)
	case sessionCtx.Mode == "ask_plan" || sessionCtx.EditStrategyMode == "read_only":
		return fmt.Errorf("%w: %w: %s", ErrPolicyDenied, ErrReadOnlyMode, msg)
	case sessionCtx.ReplanRequired:
		return fmt.Errorf("%w: %w: %s", ErrPolicyDenied, ErrReplanRequired, msg)
	default:
		return fmt.Errorf("%w: %s", ErrPolicyDenied, msg)
	}
}
