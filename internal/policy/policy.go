// Package policy implements the hardened Policy Broker: deterministic shell lexing,
// default-deny read-only probe allowlisting with direct non-shell execution,
// symlink-safe canonical path resolution, worktree/scratch/3-strike boundaries,
// and shell file-mutation detection.
package policy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/glob"
)

const (
	maxSymlinkHops  = 40
	maxResolveSteps = 4096
)

// Sentinel errors returned by the Policy Broker.
var (
	ErrPolicyDenied           = errors.New("policy: denied")
	ErrEditHardLocked         = errors.New("policy: 3-strike edit hard lock active")
	ErrReplanRequired         = errors.New("policy: replan required before editing")
	ErrReadOnlyMode           = errors.New("policy: read-only mode forbids mutation")
	ErrOutsideScratchBoundary = errors.New("policy: path outside projectless scratch boundary")
	ErrInvalidUnlockGuidance  = errors.New("policy: unlock guidance must be non-empty")
)

// TokenKind identifies a shell token emitted by LexShell.
type TokenKind uint8

const (
	TokWord TokenKind = iota
	TokOperator
	TokExpansion
	TokSubshell
)

// ShellToken is a single lexed token produced by LexShell.
type ShellToken struct {
	Kind         TokenKind
	Value        string
	Quoted       bool
	SingleQuoted bool
	JoinedPrev   bool
}

type lexState uint8

const (
	stateNormal lexState = iota
	stateSingleQuote
	stateDoubleQuote
	stateEscape
	stateDoubleQuoteEscape
)

// LexShell tokenizes cmd using a deterministic single-pass byte state machine.
// It rejects NUL bytes, control bytes (< 0x20 except '\t' and '\n'), unclosed quotes,
// and trailing unescaped backslashes. Single-quoted content remains literal TokWord;
// expansions in normal and double-quoted contexts emit TokExpansion.
func LexShell(cmd string) ([]ShellToken, error) {
	for i := 0; i < len(cmd); i++ {
		b := cmd[i]
		if b == 0 {
			return nil, fmt.Errorf("%w: NUL byte at offset %d", ErrPolicyDenied, i)
		}
		if b < 0x20 && b != '\t' && b != '\n' {
			return nil, fmt.Errorf("%w: forbidden control byte 0x%02x at offset %d", ErrPolicyDenied, b, i)
		}
	}

	var tokens []ShellToken
	var cur strings.Builder
	hasWord := false
	wordQuoted := false
	wordSingleOnly := true
	wordJoinedPrev := false
	atWordBoundary := true
	state := stateNormal

	flushWord := func() {
		if hasWord {
			tokens = append(tokens, ShellToken{
				Kind:         TokWord,
				Value:        cur.String(),
				Quoted:       wordQuoted,
				SingleQuoted: wordQuoted && wordSingleOnly,
				JoinedPrev:   wordJoinedPrev,
			})
			cur.Reset()
			hasWord = false
			wordQuoted = false
			wordSingleOnly = true
			wordJoinedPrev = false
		}
	}
	beginWord := func() {
		if !hasWord {
			wordJoinedPrev = !atWordBoundary
			hasWord = true
			atWordBoundary = false
		}
	}
	emitExpansion := func(val string, quoted bool) {
		flushWord()
		tokens = append(tokens, ShellToken{
			Kind:       TokExpansion,
			Value:      val,
			Quoted:     quoted,
			JoinedPrev: !atWordBoundary,
		})
		atWordBoundary = false
	}

	for i := 0; i < len(cmd); i++ {
		b := cmd[i]
		switch state {
		case stateSingleQuote:
			if b == '\'' {
				state = stateNormal
			} else {
				cur.WriteByte(b)
				hasWord = true
			}
		case stateDoubleQuote:
			switch b {
			case '"':
				state = stateNormal
			case '\\':
				state = stateDoubleQuoteEscape
			case '`':
				emitExpansion("`", true)
			case '$':
				tok, adv, isExp := scanDollarExpansion(cmd, i, true)
				if isExp {
					emitExpansion(tok, true)
					i += adv - 1
				} else {
					beginWord()
					cur.WriteByte(b)
				}
			case '<':
				if i+1 < len(cmd) && cmd[i+1] == '(' {
					emitExpansion("<(", true)
					i++
				} else {
					beginWord()
					cur.WriteByte(b)
				}
			case '>':
				if i+1 < len(cmd) && cmd[i+1] == '(' {
					emitExpansion(">(", true)
					i++
				} else {
					beginWord()
					cur.WriteByte(b)
				}
			default:
				beginWord()
				cur.WriteByte(b)
			}
		case stateEscape:
			beginWord()
			cur.WriteByte(b)
			wordSingleOnly = false
			state = stateNormal
		case stateDoubleQuoteEscape:
			beginWord()
			cur.WriteByte(b)
			state = stateDoubleQuote
		case stateNormal:
			switch b {
			case ' ', '\t':
				flushWord()
				atWordBoundary = true
			case '\n':
				flushWord()
				tokens = append(tokens, ShellToken{Kind: TokOperator, Value: "\n"})
				atWordBoundary = true
			case '\'':
				beginWord()
				wordQuoted = true
				state = stateSingleQuote
			case '"':
				beginWord()
				wordQuoted = true
				wordSingleOnly = false
				state = stateDoubleQuote
			case '\\':
				state = stateEscape
			case ';':
				flushWord()
				tokens = append(tokens, ShellToken{Kind: TokOperator, Value: ";"})
				atWordBoundary = true
			case '&':
				flushWord()
				if i+1 < len(cmd) && cmd[i+1] == '&' {
					tokens = append(tokens, ShellToken{Kind: TokOperator, Value: "&&"})
					i++
				} else {
					tokens = append(tokens, ShellToken{Kind: TokOperator, Value: "&"})
				}
				atWordBoundary = true
			case '|':
				flushWord()
				if i+1 < len(cmd) && cmd[i+1] == '|' {
					tokens = append(tokens, ShellToken{Kind: TokOperator, Value: "||"})
					i++
				} else {
					tokens = append(tokens, ShellToken{Kind: TokOperator, Value: "|"})
				}
				atWordBoundary = true
			case '<':
				flushWord()
				if i+1 < len(cmd) && cmd[i+1] == '(' {
					emitExpansion("<(", false)
					i++
				} else if i+2 < len(cmd) && cmd[i+1] == '<' && cmd[i+2] == '<' {
					tokens = append(tokens, ShellToken{Kind: TokOperator, Value: "<<<"})
					i += 2
					atWordBoundary = true
				} else if i+1 < len(cmd) && cmd[i+1] == '<' {
					tokens = append(tokens, ShellToken{Kind: TokOperator, Value: "<<"})
					i++
					atWordBoundary = true
				} else {
					tokens = append(tokens, ShellToken{Kind: TokOperator, Value: "<"})
					atWordBoundary = true
				}
			case '>':
				flushWord()
				if i+1 < len(cmd) && cmd[i+1] == '(' {
					emitExpansion(">(", false)
					i++
				} else if i+1 < len(cmd) && cmd[i+1] == '>' {
					tokens = append(tokens, ShellToken{Kind: TokOperator, Value: ">>"})
					i++
					atWordBoundary = true
				} else {
					tokens = append(tokens, ShellToken{Kind: TokOperator, Value: ">"})
					atWordBoundary = true
				}
			case '(':
				flushWord()
				tokens = append(tokens, ShellToken{Kind: TokSubshell, Value: "("})
				atWordBoundary = true
			case ')':
				flushWord()
				tokens = append(tokens, ShellToken{Kind: TokSubshell, Value: ")"})
				atWordBoundary = true
			case '`':
				emitExpansion("`", false)
			case '$':
				if i+1 < len(cmd) && cmd[i+1] == '\'' {
					tok, adv, aerr := scanANSICQuote(cmd, i)
					if aerr != nil {
						return nil, aerr
					}
					emitExpansion(tok, false)
					i += adv - 1
				} else {
					tok, adv, isExp := scanDollarExpansion(cmd, i, false)
					if isExp {
						emitExpansion(tok, false)
						i += adv - 1
					} else {
						beginWord()
						cur.WriteByte(b)
						wordSingleOnly = false
					}
				}
			default:
				beginWord()
				cur.WriteByte(b)
				wordSingleOnly = false
			}
		}
	}

	switch state {
	case stateSingleQuote:
		return nil, fmt.Errorf("%w: unclosed single quote", ErrPolicyDenied)
	case stateDoubleQuote, stateDoubleQuoteEscape:
		return nil, fmt.Errorf("%w: unclosed double quote", ErrPolicyDenied)
	case stateEscape:
		return nil, fmt.Errorf("%w: trailing unescaped backslash", ErrPolicyDenied)
	}
	flushWord()
	return tokens, nil
}

func scanANSICQuote(s string, i int) (tok string, advance int, err error) {
	for j := i + 2; j < len(s); j++ {
		if s[j] == '\\' {
			if j+1 >= len(s) {
				return "", 0, fmt.Errorf("%w: unclosed ANSI-C quote", ErrPolicyDenied)
			}
			j++
			continue
		}
		if s[j] == '\'' {
			return s[i : j+1], j + 1 - i, nil
		}
	}
	return "", 0, fmt.Errorf("%w: unclosed ANSI-C quote", ErrPolicyDenied)
}

func scanDollarExpansion(s string, i int, inDoubleQuote bool) (tok string, advance int, ok bool) {
	if i+1 >= len(s) {
		return "", 0, false
	}
	next := s[i+1]
	switch next {
	case '(':
		return "$(", 2, true
	case '{':
		return "${", 2, true
	case '"':
		if inDoubleQuote {
			return "", 0, false
		}
		// Emit "$" with advance=1 so the following '"' enters stateDoubleQuote cleanly.
		return "$", 1, true
	case '\'':
		return "", 0, false
	}
	if isVarStart(next) {
		return s[i : i+2], 2, true
	}
	return "", 0, false
}

func isVarStart(b byte) bool {
	return (b >= 'A' && b <= 'Z') ||
		(b >= 'a' && b <= 'z') ||
		(b >= '0' && b <= '9') ||
		b == '_' || b == '@' || b == '*' || b == '?' || b == '#' || b == '!' || b == '-'
}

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
	cfg       *config.DaemonConfig
	configDir string
	homeDir   string
	lookPath  func(file string) (string, error)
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

func (b *Broker) resolveHomeDir() string {
	if b.homeDir != "" {
		return b.homeDir
	}
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return os.Getenv("HOME")
}

func (b *Broker) expandTilde(p string) string {
	home := b.resolveHomeDir()
	if home == "" {
		return p
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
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

// ResolveCanonicalPath resolves rawPath relative to baseDir using left-to-right symlink resolution
// (handling relative, absolute, chained, cyclic, and dangling-leaf symlinks without prematurely
// collapsing "link/..").
func (b *Broker) ResolveCanonicalPath(baseDir, rawPath string) (string, error) {
	if rawPath == "" || strings.ContainsRune(rawPath, 0) {
		return "", fmt.Errorf("%w: invalid empty or NUL path", ErrPolicyDenied)
	}
	if strings.ContainsRune(baseDir, 0) {
		return "", fmt.Errorf("%w: invalid base dir containing NUL", ErrPolicyDenied)
	}
	expanded := b.expandTilde(rawPath)
	var start string
	if filepath.IsAbs(expanded) {
		start = expanded
	} else {
		if baseDir == "" {
			var err error
			baseDir, err = os.Getwd()
			if err != nil {
				return "", fmt.Errorf("%w: getwd: %v", ErrPolicyDenied, err)
			}
		} else if !filepath.IsAbs(baseDir) {
			var err error
			baseDir, err = filepath.Abs(baseDir)
			if err != nil {
				return "", fmt.Errorf("%w: abs base dir: %v", ErrPolicyDenied, err)
			}
		}
		start = baseDir + string(filepath.Separator) + expanded
	}

	resolved := string(filepath.Separator)
	pending := splitRawSegments(start)
	hops := 0
	steps := 0

	for len(pending) > 0 {
		steps++
		if steps > maxResolveSteps {
			return "", fmt.Errorf("%w: path resolution step limit exceeded for %q", ErrPolicyDenied, rawPath)
		}
		seg := pending[0]
		pending = pending[1:]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			resolved = filepath.Dir(resolved)
			continue
		}

		next := filepath.Join(resolved, seg)
		info, err := os.Lstat(next)
		if errors.Is(err, os.ErrNotExist) {
			resolved = next
			continue
		}
		if err != nil {
			return "", fmt.Errorf("%w: lstat %q: %v", ErrPolicyDenied, next, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxSymlinkHops {
				return "", fmt.Errorf("%w: symlink loop resolving %q", ErrPolicyDenied, rawPath)
			}
			target, rerr := os.Readlink(next)
			if rerr != nil {
				return "", fmt.Errorf("%w: readlink %q: %v", ErrPolicyDenied, next, rerr)
			}
			targetSegs := splitRawSegments(target)
			if filepath.IsAbs(target) {
				resolved = string(filepath.Separator)
			}
			combined := make([]string, 0, len(targetSegs)+len(pending))
			combined = append(combined, targetSegs...)
			combined = append(combined, pending...)
			pending = combined
			continue
		}
		resolved = next
	}
	return filepath.Clean(resolved), nil
}

func splitRawSegments(p string) []string {
	return strings.Split(filepath.ToSlash(p), "/")
}

func isWithinDir(candidate, dir string) bool {
	if dir == "" {
		return false
	}
	cleanCand := filepath.Clean(candidate)
	cleanDir := filepath.Clean(dir)
	if cleanCand == cleanDir {
		return true
	}
	if cleanDir == string(filepath.Separator) {
		return strings.HasPrefix(cleanCand, string(filepath.Separator))
	}
	return strings.HasPrefix(cleanCand, cleanDir+string(filepath.Separator))
}

func (b *Broker) matchesDenyGlobs(canonPath string) (bool, string, error) {
	slashCand := filepath.ToSlash(canonPath)
	denyList := b.cfg.Approvals.DenyGlobs
	if len(denyList) == 0 {
		denyList = config.DefaultDenyGlobs
	}
	for _, pat := range denyList {
		expandedPat := filepath.ToSlash(b.expandTilde(pat))
		ok, err := glob.MatchGlobstar(expandedPat, slashCand)
		if err != nil {
			return false, "", fmt.Errorf("%w: invalid deny glob %q: %v", ErrPolicyDenied, pat, err)
		}
		if ok {
			return true, pat, nil
		}
	}
	return false, "", nil
}

func isGitSensitivePath(canonPath string) bool {
	slash := filepath.ToSlash(filepath.Clean(canonPath))
	if ok, err := glob.MatchGlobstar("**/.git/config", slash); err == nil && ok {
		return true
	}
	if ok, err := glob.MatchGlobstar("**/.git/hooks/**", slash); err == nil && ok {
		return true
	}
	return strings.HasSuffix(slash, "/.git/config") ||
		slash == ".git/config" ||
		strings.Contains(slash, "/.git/hooks/") ||
		strings.HasSuffix(slash, "/.git/hooks") ||
		strings.HasPrefix(slash, ".git/hooks/") ||
		slash == ".git/hooks"
}

func (b *Broker) isDaemonProtectedDir(canonPath string, includeKnowledge bool) (bool, string) {
	if b.configDir != "" {
		canonCfg, err := b.ResolveCanonicalPath("", b.configDir)
		if err == nil && isWithinDir(canonPath, canonCfg) {
			return true, "daemon config dir"
		}
	}
	if b.cfg.DataDir != "" {
		canonDB, err := b.ResolveCanonicalPath("", filepath.Join(b.cfg.DataDir, "db"))
		if err == nil && isWithinDir(canonPath, canonDB) {
			return true, "daemon db dir"
		}
	}
	if includeKnowledge {
		if b.cfg.KnowledgeDir != "" {
			canonK, err := b.ResolveCanonicalPath("", b.cfg.KnowledgeDir)
			if err == nil && isWithinDir(canonPath, canonK) {
				return true, "knowledge dir"
			}
		}
		if b.cfg.VendorSkillsDir != "" {
			canonV, err := b.ResolveCanonicalPath("", b.cfg.VendorSkillsDir)
			if err == nil && isWithinDir(canonPath, canonV) {
				return true, "vendor skills dir"
			}
		}
	}
	return false, ""
}

func (b *Broker) isAllowedReadRoot(sessionCtx SessionContext, canonPath string) bool {
	if sessionCtx.WorktreePath != "" {
		if canonWT, err := b.ResolveCanonicalPath("", sessionCtx.WorktreePath); err == nil && isWithinDir(canonPath, canonWT) {
			return true
		}
	}
	for _, lp := range sessionCtx.LinkedProjectPaths {
		if lp == "" {
			continue
		}
		if canonLP, err := b.ResolveCanonicalPath("", lp); err == nil && isWithinDir(canonPath, canonLP) {
			return true
		}
	}
	for _, sp := range b.cfg.Approvals.ReadOnlyStorePaths {
		if sp == "" {
			continue
		}
		if canonSP, err := b.ResolveCanonicalPath("", sp); err == nil && isWithinDir(canonPath, canonSP) {
			return true
		}
	}
	if b.cfg.KnowledgeDir != "" {
		if canonK, err := b.ResolveCanonicalPath("", b.cfg.KnowledgeDir); err == nil && isWithinDir(canonPath, canonK) {
			return true
		}
	}
	if b.cfg.VendorSkillsDir != "" {
		if canonV, err := b.ResolveCanonicalPath("", b.cfg.VendorSkillsDir); err == nil && isWithinDir(canonPath, canonV) {
			return true
		}
	}
	return false
}

// CheckPathAccess authorizes reading or writing rawPath under sessionCtx invariants.
func (b *Broker) CheckPathAccess(sessionCtx SessionContext, rawPath string, access AccessKind) error {
	canonPath, err := b.ResolveCanonicalPath(sessionCtx.WorktreePath, rawPath)
	if err != nil {
		return err
	}
	if denied, pat, merr := b.matchesDenyGlobs(canonPath); merr != nil {
		return merr
	} else if denied {
		return fmt.Errorf("%w: path %q matches deny glob %q", ErrPolicyDenied, canonPath, pat)
	}
	if protected, label := b.isDaemonProtectedDir(canonPath, access == AccessWrite); protected {
		return fmt.Errorf("%w: path %q is inside protected %s", ErrPolicyDenied, canonPath, label)
	}
	if isGitSensitivePath(canonPath) {
		return fmt.Errorf("%w: access to git config/hooks path %q forbidden", ErrPolicyDenied, canonPath)
	}

	if access == AccessRead {
		if !b.isAllowedReadRoot(sessionCtx, canonPath) {
			if sessionCtx.PrimaryProjectID == nil || *sessionCtx.PrimaryProjectID == "" {
				return fmt.Errorf("%w: %w: read path %q outside allowed scratch/read roots", ErrPolicyDenied, ErrOutsideScratchBoundary, canonPath)
			}
			return fmt.Errorf("%w: read path %q outside allowed read roots", ErrPolicyDenied, canonPath)
		}
		return nil
	}

	// Write checks: mode, 3-strike hard lock, replan gate, readonly stores, boundaries.
	if sessionCtx.Mode == "ask_plan" || sessionCtx.EditStrategyMode == "read_only" {
		return fmt.Errorf("%w: %w: mode=%q edit_strategy=%q", ErrPolicyDenied, ErrReadOnlyMode, sessionCtx.Mode, sessionCtx.EditStrategyMode)
	}
	if sessionCtx.ConsecutiveGateFailures >= 3 {
		return fmt.Errorf("%w: %w: consecutive_gate_failures=%d", ErrPolicyDenied, ErrEditHardLocked, sessionCtx.ConsecutiveGateFailures)
	}
	if sessionCtx.ReplanRequired {
		return fmt.Errorf("%w: %w", ErrPolicyDenied, ErrReplanRequired)
	}
	for _, storePath := range b.cfg.Approvals.ReadOnlyStorePaths {
		canonStore, serr := b.ResolveCanonicalPath("", storePath)
		if serr == nil && isWithinDir(canonPath, canonStore) {
			return fmt.Errorf("%w: path %q is inside readonly store %q", ErrPolicyDenied, canonPath, storePath)
		}
	}

	canonWT, werr := b.ResolveCanonicalPath("", sessionCtx.WorktreePath)
	if werr != nil {
		return werr
	}
	if sessionCtx.PrimaryProjectID == nil || *sessionCtx.PrimaryProjectID == "" {
		if !isWithinDir(canonPath, canonWT) {
			return fmt.Errorf("%w: %w: %q outside %q", ErrPolicyDenied, ErrOutsideScratchBoundary, canonPath, canonWT)
		}
		return nil
	}
	if !isWithinDir(canonPath, canonWT) {
		return fmt.Errorf("%w: write path %q outside worktree %q", ErrPolicyDenied, canonPath, canonWT)
	}
	return nil
}

// simpleAllowlistedProbes contains bare read-only utility binaries permitted in ValidateReadOnlyProbe.
var simpleAllowlistedProbes = map[string]bool{
	"stat":     true,
	"ls":       true,
	"head":     true,
	"tail":     true,
	"cat":      true,
	"wc":       true,
	"file":     true,
	"uname":    true,
	"id":       true,
	"whoami":   true,
	"hostname": true,
	"pwd":      true,
	"realpath": true,
	"readlink": true,
	"pgrep":    true,
	"ps":       true,
	"df":       true,
	"du":       true,
	"free":     true,
	"uptime":   true,
}

var systemctlAllowedFlags = map[string]bool{
	"--user":     true,
	"--system":   true,
	"--no-pager": true,
	"--plain":    true,
	"--quiet":    true,
	"-q":         true,
}

var systemctlAllowedSubcmds = map[string]bool{
	"is-active":   true,
	"is-enabled":  true,
	"is-failed":   true,
	"status":      true,
	"show":        true,
	"list-units":  true,
	"list-timers": true,
}

var gitAllowedProbeSubcmds = map[string]bool{
	"status":    true,
	"rev-parse": true,
	"diff":      true,
	"log":       true,
	"show":      true,
	"ls-files":  true,
}

var findDeniedFlags = map[string]bool{
	"-exec":    true,
	"-execdir": true,
	"-ok":      true,
	"-okdir":   true,
	"-delete":  true,
	"-fls":     true,
	"-fprint":  true,
	"-fprint0": true,
	"-fprintf": true,
}

// hasForbiddenRawProbeBytes enforces that raw bytes outside single quotes '...' (including inside
// double quotes "...", without mis-parsing apostrophes inside double quotes) contain zero
// metacharacters, expansion sequences, or backslash-escaped quotes/metacharacters.
func hasForbiddenRawProbeBytes(cmd string) error {
	state := stateNormal
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		switch state {
		case stateSingleQuote:
			if c == '\'' {
				state = stateNormal
			}
			continue
		case stateDoubleQuote:
			switch c {
			case '"':
				state = stateNormal
			case 0, '\r', '\n', ';', '|', '&', '>', '<', '`', '(', ')':
				return fmt.Errorf("%w: forbidden character %q inside double quotes", ErrPolicyDenied, c)
			case '$':
				if i+1 < len(cmd) && isForbiddenProbeDollarNext(cmd[i+1]) {
					return fmt.Errorf("%w: forbidden expansion sequence inside double quotes", ErrPolicyDenied)
				}
			case '\\':
				if i+1 >= len(cmd) {
					return fmt.Errorf("%w: trailing backslash", ErrPolicyDenied)
				}
				next := cmd[i+1]
				if isEscapedMeta(next) {
					return fmt.Errorf("%w: escaped metacharacter inside double quotes forbidden", ErrPolicyDenied)
				}
				i++
			}
		case stateNormal:
			switch c {
			case '\'':
				state = stateSingleQuote
			case '"':
				state = stateDoubleQuote
			case 0, '\r', '\n', ';', '|', '&', '>', '<', '`', '(', ')':
				return fmt.Errorf("%w: forbidden character %q outside single quotes", ErrPolicyDenied, c)
			case '$':
				if i+1 < len(cmd) && isForbiddenProbeDollarNext(cmd[i+1]) {
					return fmt.Errorf("%w: forbidden expansion sequence outside single quotes", ErrPolicyDenied)
				}
			case '\\':
				if i+1 >= len(cmd) {
					return fmt.Errorf("%w: trailing backslash", ErrPolicyDenied)
				}
				next := cmd[i+1]
				if isEscapedMeta(next) {
					return fmt.Errorf("%w: escaped metacharacter outside single quotes forbidden", ErrPolicyDenied)
				}
				i++
			}
		}
	}
	if state == stateSingleQuote {
		return fmt.Errorf("%w: unclosed single quote", ErrPolicyDenied)
	}
	if state == stateDoubleQuote {
		return fmt.Errorf("%w: unclosed double quote", ErrPolicyDenied)
	}
	return nil
}

func isForbiddenProbeDollarNext(next byte) bool {
	return next == '\'' || next == '"' || next == '(' || next == '{' || isVarStart(next)
}

func isEscapedMeta(next byte) bool {
	return next == '\'' || next == '"' || next == ';' || next == '|' || next == '&' ||
		next == '>' || next == '<' || next == '`' || next == '(' || next == ')' || next == '$'
}

func isEnvAssignment(word string) bool {
	eq := strings.IndexByte(word, '=')
	if eq <= 0 {
		return false
	}
	name := word[:eq]
	if !((name[0] >= 'A' && name[0] <= 'Z') || (name[0] >= 'a' && name[0] <= 'z') || name[0] == '_') {
		return false
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

// ValidateReadOnlyProbe enforces the default-deny allowlist and returns the resolved argv
// for direct non-shell execution via exec.CommandContext(ctx, argv[0], argv[1:]...).
func (b *Broker) ValidateReadOnlyProbe(sessionCtx SessionContext, cmd string) ([]string, error) {
	if strings.TrimSpace(cmd) == "" {
		return nil, fmt.Errorf("%w: empty probe command", ErrPolicyDenied)
	}
	// Step A: zero metacharacters outside single quotes, clean single-pass lex, zero leading env assignment.
	if err := hasForbiddenRawProbeBytes(cmd); err != nil {
		return nil, err
	}
	tokens, err := LexShell(cmd)
	if err != nil {
		return nil, err
	}
	if len(tokens) == 0 {
		return nil, fmt.Errorf("%w: empty probe command", ErrPolicyDenied)
	}
	argv := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		if tok.Kind != TokWord {
			return nil, fmt.Errorf("%w: shell metacharacter/expansion %q forbidden in probe", ErrPolicyDenied, tok.Value)
		}
		argv = append(argv, tok.Value)
	}
	if len(argv) == 0 || argv[0] == "" {
		return nil, fmt.Errorf("%w: empty probe binary", ErrPolicyDenied)
	}
	if tokens[0].Quoted {
		return nil, fmt.Errorf("%w: quoted probe binary forbidden", ErrPolicyDenied)
	}
	if isEnvAssignment(argv[0]) || strings.ContainsRune(argv[0], '=') {
		return nil, fmt.Errorf("%w: leading environment assignment %q forbidden", ErrPolicyDenied, argv[0])
	}

	// Step C (path check first) & Step B (hard-banned binaries never overridable).
	bin := argv[0]
	if strings.ContainsRune(bin, '/') {
		return nil, fmt.Errorf("%w: probe binary %q must be a bare basename without '/'", ErrPolicyDenied, bin)
	}
	// Require raw unquoted binary basename (blocks obfuscation like i""d or c\at).
	rawFirst := strings.Fields(strings.TrimLeft(cmd, " \t"))
	if len(rawFirst) == 0 || rawFirst[0] != bin {
		return nil, fmt.Errorf("%w: obfuscated probe binary token forbidden", ErrPolicyDenied)
	}
	for i := 0; i < len(bin); i++ {
		c := bin[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == '+' || c == '-'
		if !ok {
			return nil, fmt.Errorf("%w: invalid character %q in probe binary %q", ErrPolicyDenied, c, bin)
		}
	}
	if bin == "." || bin == ".." || config.IsHardBannedProbeBinary(bin) {
		return nil, fmt.Errorf("%w: probe binary %q is hard-banned", ErrPolicyDenied, bin)
	}

	// Step C: strict default-deny binary/subcommand/flag allowlist.
	if err := b.validateProbeAllowlist(bin, argv[1:]); err != nil {
		return nil, err
	}

	// Step D: full argument, --flag=VALUE, attached short-flag, and bare-filename read-boundary checks.
	for _, arg := range argv[1:] {
		candidates := []string{arg}
		if strings.HasPrefix(arg, "-") {
			if _, val, ok := strings.Cut(arg, "="); ok && val != "" {
				candidates = append(candidates, val)
				if strings.HasPrefix(val, "@") && len(val) > 1 {
					candidates = append(candidates, val[1:])
				}
			}
		}
		if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && len(arg) > 2 {
			attached := arg[2:]
			candidates = append(candidates, attached)
			if strings.HasPrefix(attached, "@") && len(attached) > 1 {
				candidates = append(candidates, attached[1:])
			}
			for k := 2; k < len(arg); k++ {
				if arg[k] == '/' || arg[k] == '~' || arg[k] == '@' {
					sub := arg[k:]
					candidates = append(candidates, sub)
					if arg[k] == '@' && len(sub) > 1 {
						candidates = append(candidates, sub[1:])
					}
					break
				}
			}
		} else if strings.HasPrefix(arg, "@") && len(arg) > 1 {
			candidates = append(candidates, arg[1:])
		}
		for _, cand := range candidates {
			if cand == "" {
				continue
			}
			if bin == "curl" && (strings.HasPrefix(cand, "http://") || strings.HasPrefix(cand, "https://")) {
				continue
			}
			if err := b.CheckPathAccess(sessionCtx, cand, AccessRead); err != nil {
				return nil, fmt.Errorf("%w: probe arg %q: %v", ErrPolicyDenied, cand, err)
			}
		}
	}

	resolvedBin, lerr := b.lookPath(bin)
	if lerr != nil {
		return nil, fmt.Errorf("%w: cannot resolve probe binary %q: %v", ErrPolicyDenied, bin, lerr)
	}
	resolved := make([]string, len(argv))
	resolved[0] = resolvedBin
	copy(resolved[1:], argv[1:])
	return resolved, nil
}

func (b *Broker) validateProbeAllowlist(bin string, args []string) error {
	switch {
	case bin == "systemctl":
		subcmd := ""
		for _, a := range args {
			if strings.HasPrefix(a, "-") {
				if !systemctlAllowedFlags[a] {
					return fmt.Errorf("%w: systemctl flag %q denied", ErrPolicyDenied, a)
				}
				continue
			}
			if subcmd == "" {
				subcmd = a
			}
		}
		if !systemctlAllowedSubcmds[subcmd] {
			return fmt.Errorf("%w: systemctl subcommand %q denied", ErrPolicyDenied, subcmd)
		}
		return nil

	case bin == "git":
		if len(args) == 0 || !gitAllowedProbeSubcmds[args[0]] {
			return fmt.Errorf("%w: git probe subcommand denied", ErrPolicyDenied)
		}
		for _, a := range args[1:] {
			if a == "--output" || strings.HasPrefix(a, "--output=") ||
				a == "--ext-diff" || a == "--textconv" ||
				a == "-c" || a == "-C" ||
				a == "--config-env" || strings.HasPrefix(a, "--config-env=") ||
				a == "--git-dir" || strings.HasPrefix(a, "--git-dir=") ||
				a == "--work-tree" || strings.HasPrefix(a, "--work-tree=") ||
				a == "--exec-path" || strings.HasPrefix(a, "--exec-path=") ||
				a == "--exec" || strings.HasPrefix(a, "--exec=") ||
				a == "--upload-pack" || strings.HasPrefix(a, "--upload-pack=") ||
				a == "--open-files-in-pager" || strings.HasPrefix(a, "--open-files-in-pager=") {
				return fmt.Errorf("%w: git flag %q denied in probe", ErrPolicyDenied, a)
			}
		}
		return nil

	case simpleAllowlistedProbes[bin]:
		if bin == "file" {
			for _, a := range args {
				if isDeniedShortOrLongFileFlag(a, 'm', 'F') {
					return fmt.Errorf("%w: file flag %q denied", ErrPolicyDenied, a)
				}
			}
		}
		return nil

	case bin == "grep" || bin == "rg":
		for _, a := range args {
			if a == "--pre" || strings.HasPrefix(a, "--pre=") ||
				a == "--pre-glob" || strings.HasPrefix(a, "--pre-glob=") ||
				isDeniedShortOrLongFileFlag(a, 'e', 'g') {
				return fmt.Errorf("%w: %s flag %q denied", ErrPolicyDenied, bin, a)
			}
		}
		return nil

	case bin == "find":
		for _, a := range args {
			flag, _, _ := strings.Cut(a, "=")
			if findDeniedFlags[flag] || strings.HasPrefix(flag, "-exec") ||
				strings.HasPrefix(flag, "-ok") || strings.HasPrefix(flag, "-fprint") {
				return fmt.Errorf("%w: find flag %q denied", ErrPolicyDenied, a)
			}
		}
		return nil

	case bin == "curl":
		return validateCurlProbeArgs(args)

	case bin == "fastboot":
		if len(args) == 0 || (args[0] != "devices" && args[0] != "getvar") {
			return fmt.Errorf("%w: fastboot probe allows only devices/getvar", ErrPolicyDenied)
		}
		return nil

	default:
		for _, rule := range b.cfg.Approvals.AllowProbeCommands {
			if rule.Binary != bin {
				continue
			}
			if config.IsHardBannedProbeBinary(rule.Binary) {
				return fmt.Errorf("%w: configured probe binary %q is hard-banned", ErrPolicyDenied, bin)
			}
			if len(rule.AllowedSubcommands) > 0 {
				if len(args) == 0 || !containsStr(rule.AllowedSubcommands, args[0]) {
					return fmt.Errorf("%w: %s subcommand not in allowed_subcommands", ErrPolicyDenied, bin)
				}
			}
			for _, a := range args {
				if strings.HasPrefix(a, "--output") ||
					(strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'o')) {
					return fmt.Errorf("%w: %s output flag %q denied", ErrPolicyDenied, bin, a)
				}
				for _, df := range rule.DeniedFlags {
					if matchesDeniedFlag(a, df) {
						return fmt.Errorf("%w: %s denied flag %q", ErrPolicyDenied, bin, a)
					}
				}
			}
			return nil
		}
		return fmt.Errorf("%w: binary %q not in read-only probe allowlist", ErrPolicyDenied, bin)
	}
}

func isDeniedShortOrLongFileFlag(a string, stopFlags ...byte) bool {
	if a == "-f" || a == "--file" || strings.HasPrefix(a, "--file=") ||
		a == "--files-from" || strings.HasPrefix(a, "--files-from=") {
		return true
	}
	if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1 {
		for i := 1; i < len(a); i++ {
			c := a[i]
			if c == 'f' {
				return true
			}
			for _, sf := range stopFlags {
				if c == sf {
					return false
				}
			}
		}
	}
	return false
}

func validateCurlProbeArgs(args []string) error {
	hasHTTPURL := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--next" {
			return fmt.Errorf("%w: curl --next denied", ErrPolicyDenied)
		}
		if a == "-X" || a == "--request" {
			if i+1 >= len(args) {
				return fmt.Errorf("%w: curl missing method after %s", ErrPolicyDenied, a)
			}
			m := strings.ToUpper(args[i+1])
			if m != "GET" && m != "HEAD" {
				return fmt.Errorf("%w: curl method %q denied", ErrPolicyDenied, args[i+1])
			}
			i++
			continue
		}
		if rest, ok := strings.CutPrefix(a, "--request="); ok {
			m := strings.ToUpper(rest)
			if m != "GET" && m != "HEAD" {
				return fmt.Errorf("%w: curl method %q denied", ErrPolicyDenied, rest)
			}
			continue
		}
		if strings.HasPrefix(a, "-X") && len(a) > 2 {
			m := strings.ToUpper(a[2:])
			if m != "GET" && m != "HEAD" {
				return fmt.Errorf("%w: curl method %q denied", ErrPolicyDenied, a[2:])
			}
			continue
		}
		if a == "-H" || a == "--header" {
			if i+1 >= len(args) {
				return fmt.Errorf("%w: curl missing header value after %s", ErrPolicyDenied, a)
			}
			if strings.HasPrefix(strings.TrimSpace(args[i+1]), "@") {
				return fmt.Errorf("%w: curl header @file syntax denied", ErrPolicyDenied)
			}
			i++
			continue
		}
		if rest, ok := strings.CutPrefix(a, "--header="); ok {
			if strings.HasPrefix(strings.TrimSpace(rest), "@") {
				return fmt.Errorf("%w: curl header @file syntax denied", ErrPolicyDenied)
			}
			continue
		}
		if matchesCurlDeniedFlag(a) {
			return fmt.Errorf("%w: curl flag %q denied", ErrPolicyDenied, a)
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 2 {
			if hasH, val, consumedNext, herr := checkCurlBundledHeader(a, args, i); herr != nil {
				return herr
			} else if hasH {
				if strings.HasPrefix(strings.TrimSpace(val), "@") {
					return fmt.Errorf("%w: curl header @file syntax denied", ErrPolicyDenied)
				}
				if consumedNext {
					i++
				}
				continue
			}
		}
		if strings.HasPrefix(a, "@") {
			return fmt.Errorf("%w: curl @file syntax denied", ErrPolicyDenied)
		}
		if strings.Contains(a, "://") {
			if !strings.HasPrefix(a, "http://") && !strings.HasPrefix(a, "https://") {
				return fmt.Errorf("%w: curl non-http(s) URL %q denied", ErrPolicyDenied, a)
			}
			hasHTTPURL = true
		}
	}
	if !hasHTTPURL {
		return fmt.Errorf("%w: curl probe requires an http:// or https:// URL", ErrPolicyDenied)
	}
	return nil
}

func checkCurlBundledHeader(a string, args []string, idx int) (hasH bool, val string, consumedNext bool, err error) {
	for k := 1; k < len(a); k++ {
		switch a[k] {
		case 'H':
			if k+1 < len(a) {
				return true, a[k+1:], false, nil
			}
			if idx+1 >= len(args) {
				return true, "", false, fmt.Errorf("%w: curl missing header value after %s", ErrPolicyDenied, a)
			}
			return true, args[idx+1], true, nil
		case 'A', 'e', 'u', 'w', 'm':
			return false, "", false, nil
		}
	}
	return false, "", false, nil
}

func matchesCurlDeniedFlag(a string) bool {
	longDenied := []string{
		"--unix-socket", "--config", "--output", "--remote-name", "--remote-name-all",
		"--dump-header", "--cookie", "--cookie-jar", "--netrc", "--netrc-file", "--netrc-optional",
		"--url-query", "--upload-file", "--data", "--data-raw", "--data-binary",
		"--data-urlencode", "--data-ascii", "--form", "--form-string", "--json",
	}
	for _, lf := range longDenied {
		if a == lf || strings.HasPrefix(a, lf+"=") {
			return true
		}
	}
	if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) >= 2 {
		// Inspect bundled short flags until an option taking a value ends the bundle.
		for i := 1; i < len(a); i++ {
			switch a[i] {
			case 'K', 'o', 'O', 'D', 'c', 'b', 'n', 'T', 'd', 'F':
				return true
			case 'H', 'A', 'e', 'u', 'w', 'm':
				// Option takes remainder of token as argument.
				return false
			}
		}
	}
	return false
}

func matchesDeniedFlag(arg, denied string) bool {
	if denied == "" {
		return false
	}
	if strings.HasPrefix(denied, "--") {
		return arg == denied || strings.HasPrefix(arg, denied+"=")
	}
	if strings.HasPrefix(denied, "-") && len(denied) == 2 {
		return arg == denied || strings.HasPrefix(arg, denied)
	}
	return arg == denied || strings.HasPrefix(arg, denied+"=")
}

func containsStr(ss []string, target string) bool {
	for _, s := range ss {
		if s == target {
			return true
		}
	}
	return false
}

// ProbeResult holds the output of a direct non-shell verified probe execution.
type ProbeResult struct {
	Argv     []string
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// RunVerifiedProbe validates cmd via ValidateReadOnlyProbe and executes resolvedArgv directly
// via exec.CommandContext (never invoking /bin/sh -c).
func (b *Broker) RunVerifiedProbe(ctx context.Context, sessionCtx SessionContext, cmd string, timeout time.Duration) (ProbeResult, error) {
	resolvedArgv, err := b.ValidateReadOnlyProbe(sessionCtx, cmd)
	if err != nil {
		return ProbeResult{}, err
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	proc := exec.CommandContext(runCtx, resolvedArgv[0], resolvedArgv[1:]...)
	if sessionCtx.WorktreePath != "" {
		proc.Dir = sessionCtx.WorktreePath
	}
	proc.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdoutBuf, stderrBuf bytes.Buffer
	proc.Stdout = &stdoutBuf
	proc.Stderr = &stderrBuf

	runErr := proc.Run()
	res := ProbeResult{
		Argv:   resolvedArgv,
		Stdout: stdoutBuf.Bytes(),
		Stderr: stderrBuf.Bytes(),
	}
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
			return res, nil
		}
		return res, fmt.Errorf("policy: execute verified probe %q: %w", resolvedArgv[0], runErr)
	}
	return res, nil
}

var (
	alwaysBannedPrivBins = map[string]bool{
		"sudo": true, "su": true, "pkexec": true, "doas": true, "run0": true,
		"eval": true, "reboot": true, "shutdown": true, "poweroff": true,
		"fdisk": true, "mount": true, "umount": true,
	}
	shellMutationBins = map[string]bool{
		"rm": true, "rmdir": true, "unlink": true, "mv": true, "cp": true,
		"install": true, "ln": true, "tee": true, "truncate": true, "fallocate": true,
		"dd": true, "patch": true, "chmod": true, "chown": true, "chgrp": true,
		"touch": true, "mkdir": true, "source": true, ".": true,
	}
	shellWrappers = map[string]bool{
		"env": true, "command": true, "builtin": true, "exec": true,
		"nice": true, "ionice": true, "nohup": true, "stdbuf": true,
		"setsid": true, "timeout": true, "time": true, "xargs": true,
		"chrt": true, "taskset": true,
	}
	shellInterpreters = map[string]bool{
		"sh": true, "bash": true, "zsh": true, "dash": true, "fish": true,
		"ksh": true, "csh": true, "tcsh": true,
	}
	scriptMutationSnippets = []string{
		"open(", "write(", "writelines(", "writefile", "appendfile", "rmsync", "cpsync",
		"unlink", "renamesync", "mkdirsync", "rmdirsync", "chmodsync", "truncatesync",
		"fs.", "file.write", "file.delete", "file.open", "io.write", "io.open",
		"pathlib", "shutil.", "os.remove", "os.rename", "os.replace",
		"os.mkdir", "os.rmdir", "os.chmod", "os.truncate", "os.symlink", "fileutils",
	}
)

// CheckShellCommand validates a shell command against privilege escalation, destructive git flags,
// approvals.deny path access, and (when block_shell_file_mutation, read-only, 3-strike, or replan
// is active) file-mutation detectors.
func (b *Broker) CheckShellCommand(sessionCtx SessionContext, cmd string) error {
	return b.checkShellCommandDepth(sessionCtx, cmd, 0)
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

func (b *Broker) checkShellCommandDepth(sessionCtx SessionContext, cmd string, depth int) error {
	if depth > 4 {
		return fmt.Errorf("%w: excessive nested shell invocation depth", ErrPolicyDenied)
	}
	if strings.TrimSpace(cmd) == "" {
		return fmt.Errorf("%w: empty shell command", ErrPolicyDenied)
	}
	tokens, err := LexShell(cmd)
	if err != nil {
		return err
	}
	if len(tokens) == 0 {
		return fmt.Errorf("%w: empty shell command", ErrPolicyDenied)
	}

	blockMutation := sessionCtx.BlockShellFileMutation ||
		sessionCtx.Mode == "ask_plan" ||
		sessionCtx.EditStrategyMode == "read_only" ||
		sessionCtx.ConsecutiveGateFailures >= 3 ||
		sessionCtx.ReplanRequired

	// Check every lexed token for substitutions/redirections (in mutation-blocked mode) and denied paths.
	for _, tok := range tokens {
		if tok.Kind == TokExpansion {
			if blockMutation && (tok.Value == "$(" || tok.Value == "`" || tok.Value == "<(" || tok.Value == ">(") {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("command/process substitution %q forbidden", tok.Value))
			}
			continue
		}
		if tok.Kind == TokOperator {
			if blockMutation && (tok.Value == ">" || tok.Value == ">>" || tok.Value == "<" || tok.Value == "<<" || tok.Value == "<<<") {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("redirection operator %q forbidden", tok.Value))
			}
			continue
		}
		if tok.Kind != TokWord {
			continue
		}
		// Reject denied path targets in shell arguments (including --flag=VAL, KEY=VAL, and if=PATH).
		candidates := []string{tok.Value}
		if _, val, ok := strings.Cut(tok.Value, "="); ok && val != "" {
			candidates = append(candidates, val)
		}
		for _, cand := range candidates {
			if cand == "" || strings.HasPrefix(cand, "http://") || strings.HasPrefix(cand, "https://") {
				continue
			}
			canon, cerr := b.ResolveCanonicalPath(sessionCtx.WorktreePath, cand)
			if cerr != nil {
				// Only fail on explicit path-like strings or existing symlink loops.
				if strings.ContainsRune(cand, '/') || strings.HasPrefix(cand, "~") || strings.Contains(cerr.Error(), "symlink loop") {
					return cerr
				}
				continue
			}
			if denied, pat, merr := b.matchesDenyGlobs(canon); merr != nil {
				return merr
			} else if denied {
				return fmt.Errorf("%w: shell arg %q matches deny glob %q", ErrPolicyDenied, cand, pat)
			}
			if protected, label := b.isDaemonProtectedDir(canon, blockMutation); protected {
				return fmt.Errorf("%w: shell arg %q targets protected %s", ErrPolicyDenied, cand, label)
			}
			if blockMutation && isGitSensitivePath(canon) {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("shell arg %q targets protected git path", cand))
			}
		}
	}

	// Split into command segments on control/pipe operators, keeping TokExpansion for
	// command-position expansion rejection.
	var seg []ShellToken
	flushSeg := func() error {
		if len(seg) == 0 {
			return nil
		}
		s := seg
		seg = nil
		return b.checkCommandSegment(sessionCtx, s, blockMutation, depth)
	}
	for _, tok := range tokens {
		if tok.Kind == TokOperator || tok.Kind == TokSubshell {
			if err := flushSeg(); err != nil {
				return err
			}
			continue
		}
		if tok.Kind == TokWord || tok.Kind == TokExpansion {
			seg = append(seg, tok)
		}
	}
	return flushSeg()
}

type shellArg struct {
	value  string
	hasExp bool
}

func nextJoinedSpan(seg []ShellToken, start int) (end int, hasExp bool) {
	hasExp = seg[start].Kind == TokExpansion
	end = start + 1
	for end < len(seg) && seg[end].JoinedPrev {
		if seg[end].Kind == TokExpansion {
			hasExp = true
		}
		end++
	}
	return end, hasExp
}

func collectShellArgs(seg []ShellToken) []shellArg {
	var out []shellArg
	for i := 0; i < len(seg); {
		end, hasExp := nextJoinedSpan(seg, i)
		var b strings.Builder
		for _, tok := range seg[i:end] {
			b.WriteString(tok.Value)
		}
		out = append(out, shellArg{value: b.String(), hasExp: hasExp})
		i = end
	}
	return out
}

func (b *Broker) checkCommandSegment(sessionCtx SessionContext, seg []ShellToken, blockMutation bool, depth int) error {
	idx := 0
	for idx < len(seg) {
		end, _ := nextJoinedSpan(seg, idx)
		if seg[idx].Kind != TokWord || !isEnvAssignment(seg[idx].Value) {
			break
		}
		idx = end
	}
	if idx >= len(seg) {
		return nil
	}

	// Peel wrappers (env, xargs, timeout, nice, etc.) and reject any expansion in command position.
	for idx < len(seg) {
		end, hasExp := nextJoinedSpan(seg, idx)
		if hasExp {
			return fmt.Errorf("%w: shell expansion in command position forbidden", ErrPolicyDenied)
		}
		bin := filepath.Base(seg[idx].Value)
		if !shellWrappers[bin] {
			break
		}
		spec := wrapperOptionSpecs[bin]
		consumedPositional := false
		idx = end
		for idx < len(seg) {
			aend, ahasExp := nextJoinedSpan(seg, idx)
			if ahasExp {
				return fmt.Errorf("%w: shell expansion in wrapper command position forbidden", ErrPolicyDenied)
			}
			cur := seg[idx].Value
			if isEnvAssignment(cur) {
				idx = aend
				continue
			}
			if cur == "--" {
				idx = aend
				break
			}
			if bin == "env" && hasEnvSplitStringFlag(cur) {
				return fmt.Errorf("%w: env split-string flag %q forbidden", ErrPolicyDenied, cur)
			}
			if strings.HasPrefix(cur, "-") {
				idx = aend
				consumesNext := false
				matchedValFlag := false
				if shortMatched, shortNext := parseShortWrapperFlag(cur, spec.shortValFlags); shortMatched {
					matchedValFlag = true
					consumesNext = shortNext
				} else if longMatched, longNext := parseLongWrapperFlag(cur, spec.longValFlags); longMatched {
					matchedValFlag = true
					consumesNext = longNext
				} else if containsStr(spec.longOptArgFlags, cur) && idx < len(seg) {
					skipEnd, skipHasExp := nextJoinedSpan(seg, idx)
					nextVal := seg[idx].Value
					if !skipHasExp && !strings.HasPrefix(nextVal, "-") && !isShellInspectedCmd(filepath.Base(nextVal)) {
						idx = skipEnd
					}
					continue
				}
				if matchedValFlag && spec.valueFlagPositional {
					consumedPositional = true
				}
				if consumesNext && idx < len(seg) {
					skipEnd, _ := nextJoinedSpan(seg, idx)
					idx = skipEnd
				}
				continue
			}
			if !consumedPositional && matchesWrapperPositional(spec.positionalKind, cur) {
				consumedPositional = true
				idx = aend
				continue
			}
			break
		}
	}
	if idx >= len(seg) {
		return nil
	}

	cmdEnd, cmdHasExp := nextJoinedSpan(seg, idx)
	if cmdHasExp {
		return fmt.Errorf("%w: shell expansion in command position forbidden", ErrPolicyDenied)
	}
	bin := filepath.Base(seg[idx].Value)
	sargs := collectShellArgs(seg[cmdEnd:])
	args := make([]string, len(sargs))
	for i, sa := range sargs {
		args[i] = sa.value
	}

	// Always-denied privilege escalation and host-destructive commands (including eval).
	if alwaysBannedPrivBins[bin] || strings.HasPrefix(bin, "mkfs") {
		return fmt.Errorf("%w: command %q forbidden", ErrPolicyDenied, bin)
	}

	// Recursively inspect inline shells (sh -c "..." and attached sh -c"...").
	if shellInterpreters[bin] {
		for i := 0; i < len(sargs); i++ {
			a := sargs[i].value
			if a == "-c" || (strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'c')) {
				if cPos := strings.IndexByte(a, 'c'); strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && cPos >= 1 && cPos+1 < len(a) {
					if sargs[i].hasExp {
						return fmt.Errorf("%w: shell expansion in inline %s -c command forbidden", ErrPolicyDenied, bin)
					}
					return b.checkShellCommandDepth(sessionCtx, a[cPos+1:], depth+1)
				}
				if i+1 < len(sargs) {
					if sargs[i+1].hasExp {
						return fmt.Errorf("%w: shell expansion in inline %s -c command forbidden", ErrPolicyDenied, bin)
					}
					return b.checkShellCommandDepth(sessionCtx, sargs[i+1].value, depth+1)
				}
			}
		}
	}

	// Inspect git subcommands (skipping global flags).
	if bin == "git" {
		return b.checkGitSegment(sessionCtx, args, blockMutation)
	}

	if !blockMutation {
		return nil
	}

	if shellMutationBins[bin] {
		return b.wrapMutationErr(sessionCtx, fmt.Sprintf("mutating command %q forbidden", bin))
	}

	switch bin {
	case "sed":
		for _, a := range args {
			if isSedInPlaceFlag(a) {
				return b.wrapMutationErr(sessionCtx, "sed -i/--in-place forbidden")
			}
		}
	case "perl":
		for _, a := range args {
			if isPerlInPlaceFlag(a) {
				return b.wrapMutationErr(sessionCtx, "perl -i/-pi forbidden")
			}
		}
		if hasInlineScriptMutation(args) {
			return b.wrapMutationErr(sessionCtx, "inline perl script file mutation forbidden")
		}
	case "awk", "gawk", "mawk", "nawk":
		for _, a := range args {
			if a == "-i" || strings.HasPrefix(a, "-i") {
				return b.wrapMutationErr(sessionCtx, "awk -i inplace forbidden")
			}
		}
	case "find":
		for _, a := range args {
			flag, _, _ := strings.Cut(a, "=")
			if findDeniedFlags[flag] || strings.HasPrefix(flag, "-exec") ||
				strings.HasPrefix(flag, "-ok") || strings.HasPrefix(flag, "-fprint") {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("find mutating/exec flag %q forbidden", a))
			}
		}
	default:
		if strings.HasPrefix(bin, "python") || bin == "node" || bin == "deno" || bin == "bun" ||
			bin == "ruby" || bin == "php" || bin == "lua" {
			if hasInlineScriptMutation(args) {
				return b.wrapMutationErr(sessionCtx, fmt.Sprintf("inline %s script file mutation forbidden", bin))
			}
		}
	}
	return nil
}

func (b *Broker) checkGitSegment(sessionCtx SessionContext, args []string, blockMutation bool) error {
	sub := ""
	subIdx := -1
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-C" || a == "-c" || a == "--config-env" || a == "--git-dir" || a == "--work-tree" || a == "--exec-path" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		sub = a
		subIdx = i
		break
	}
	if sub == "" {
		return nil
	}
	rest := args[subIdx+1:]
	if sub == "push" {
		for _, a := range rest {
			if isGitForcePushFlag(a) {
				return fmt.Errorf("%w: git push --force/-f forbidden", ErrPolicyDenied)
			}
		}
	}
	if !blockMutation {
		return nil
	}
	switch sub {
	case "apply", "rm", "mv", "clean", "am", "cherry-pick",
		"checkout", "restore", "reset", "switch", "stash", "revert", "merge", "rebase", "pull":
		return b.wrapMutationErr(sessionCtx, fmt.Sprintf("git %s forbidden when mutation blocked", sub))
	}
	return nil
}

func isSedInPlaceFlag(a string) bool {
	if a == "--in-place" || strings.HasPrefix(a, "--in-place=") || a == "-i" {
		return true
	}
	if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") {
		return strings.ContainsRune(a[1:], 'i')
	}
	return false
}

func isPerlInPlaceFlag(a string) bool {
	if a == "-i" || a == "-pi" || strings.HasPrefix(a, "-i") {
		return true
	}
	if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1 {
		for i := 1; i < len(a); i++ {
			if a[i] == 'i' {
				return true
			}
			if a[i] == 'e' || a[i] == 'E' {
				return false
			}
		}
	}
	return false
}

func isGitForcePushFlag(a string) bool {
	if a == "-f" || a == "--force" || strings.HasPrefix(a, "--force-with-lease") || strings.HasPrefix(a, "--force-if-includes") {
		return true
	}
	if strings.HasPrefix(a, "+") && len(a) > 1 {
		return true
	}
	return false
}

func hasInlineScriptMutation(args []string) bool {
	containsMutation := func(code string) bool {
		lower := strings.ToLower(code)
		for _, snip := range scriptMutationSnippets {
			if strings.Contains(lower, snip) {
				return true
			}
		}
		return false
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-c" || a == "-e" || a == "-r" || a == "--eval" {
			if i+1 < len(args) {
				if containsMutation(args[i+1]) {
					return true
				}
				i++
			}
			continue
		}
		if rest, ok := strings.CutPrefix(a, "--eval="); ok {
			if containsMutation(rest) {
				return true
			}
			continue
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 2 {
			for k := 1; k < len(a); k++ {
				if a[k] == 'c' || a[k] == 'e' || a[k] == 'r' {
					if k+1 < len(a) {
						if containsMutation(a[k+1:]) {
							return true
						}
					} else if i+1 < len(args) {
						if containsMutation(args[i+1]) {
							return true
						}
						i++
					}
					break
				}
			}
		}
	}
	return false
}

type wrapperSpec struct {
	shortValFlags       string
	longValFlags        []string
	longOptArgFlags     []string
	positionalKind      string // "", "duration", "digits", "hexmask"
	valueFlagPositional bool
}

var wrapperOptionSpecs = map[string]wrapperSpec{
	"env": {
		shortValFlags: "uCPa",
		longValFlags:  []string{"--unset", "--chdir", "--altpath", "--argv0", "--env0-from"},
	},
	"nice": {
		shortValFlags: "n",
		longValFlags:  []string{"--adjustment"},
	},
	"ionice": {
		shortValFlags: "cnpPu",
		longValFlags:  []string{"--class", "--classdata", "--pid", "--pgid", "--uid"},
	},
	"stdbuf": {
		shortValFlags: "ioe",
		longValFlags:  []string{"--input", "--output", "--error"},
	},
	"timeout": {
		shortValFlags:  "sk",
		longValFlags:   []string{"--signal", "--kill-after"},
		positionalKind: "duration",
	},
	"chrt": {
		shortValFlags:  "TPD",
		longValFlags:   []string{"--sched-runtime", "--sched-period", "--sched-deadline"},
		positionalKind: "digits",
	},
	"taskset": {
		shortValFlags:       "c",
		longValFlags:        []string{"--cpu-list"},
		positionalKind:      "hexmask",
		valueFlagPositional: true,
	},
	"exec": {
		shortValFlags: "a",
	},
	"xargs": {
		shortValFlags:   "aIdnPLEs",
		longValFlags:    []string{"--arg-file", "--max-args", "--max-procs", "--delimiter", "--max-chars", "--process-slot-var"},
		longOptArgFlags: []string{"--max-lines", "--replace", "--eof"},
	},
	"time": {
		shortValFlags: "fo",
		longValFlags:  []string{"--format", "--output"},
	},
}

func hasEnvSplitStringFlag(cur string) bool {
	if cur == "--split-string" || strings.HasPrefix(cur, "--split-string=") {
		return true
	}
	if strings.HasPrefix(cur, "-") && !strings.HasPrefix(cur, "--") && len(cur) > 1 {
		for i := 1; i < len(cur); i++ {
			switch cur[i] {
			case 'S':
				return true
			case 'u', 'C', 'P', 'a':
				return false
			}
		}
	}
	return false
}

func parseShortWrapperFlag(cur, shortValFlags string) (matched, consumesNext bool) {
	if shortValFlags == "" || !strings.HasPrefix(cur, "-") || strings.HasPrefix(cur, "--") || len(cur) < 2 {
		return false, false
	}
	for i := 1; i < len(cur); i++ {
		if strings.IndexByte(shortValFlags, cur[i]) >= 0 {
			return true, i == len(cur)-1
		}
	}
	return false, false
}

func parseLongWrapperFlag(cur string, longValFlags []string) (matched, consumesNext bool) {
	for _, lf := range longValFlags {
		if cur == lf {
			return true, true
		}
		if strings.HasPrefix(cur, lf+"=") {
			return true, false
		}
	}
	return false, false
}

func isShellInspectedCmd(bin string) bool {
	if alwaysBannedPrivBins[bin] || shellMutationBins[bin] || shellWrappers[bin] || shellInterpreters[bin] {
		return true
	}
	if strings.HasPrefix(bin, "mkfs") || strings.HasPrefix(bin, "python") {
		return true
	}
	switch bin {
	case "git", "sed", "perl", "awk", "gawk", "mawk", "nawk", "find",
		"node", "deno", "bun", "ruby", "php", "lua":
		return true
	}
	return false
}

func matchesWrapperPositional(kind, cur string) bool {
	switch kind {
	case "duration":
		return isDurationLike(cur)
	case "digits":
		return isAllDigits(cur)
	case "hexmask":
		return isHexMask(cur)
	default:
		return false
	}
}

func isDurationLike(s string) bool {
	if s == "" {
		return false
	}
	if s == "infinity" {
		return true
	}
	if last := s[len(s)-1]; last == 's' || last == 'm' || last == 'h' || last == 'd' {
		s = s[:len(s)-1]
	}
	if s == "" {
		return false
	}
	digits := 0
	dots := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			digits++
		} else if c == '.' && dots == 0 {
			dots++
		} else {
			return false
		}
	}
	return digits > 0
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isHexMask(s string) bool {
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		s = s[2:]
	}
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}
