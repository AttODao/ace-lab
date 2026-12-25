// Package ship implements shadow-index git checkpoints (ACE_SHADOW_INDEX + refs/ace/cp/),
// repo-ref-locked GC, 3-mode Rewind with preview, ShipPolicy adapters (including NoopShipper
// for Projectless sessions), and symlink-safe promoted worktree scratch imports.
package ship

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/gitlock"
	"github.com/oklog/ulid/v2"
)

const (
	// MaxCheckpointFileBytes skips files strictly larger than 2 MiB from shadow checkpoints.
	MaxCheckpointFileBytes int64 = 2 * 1024 * 1024
	// DefaultCheckpointMaxTurns is the default per-session turn retention limit.
	DefaultCheckpointMaxTurns = 20
	// DefaultCheckpointRetentionDays is the default checkpoint ref age limit in days.
	DefaultCheckpointRetentionDays = 7
	// EmptyTreeSHA is git's canonical empty tree object hash.
	EmptyTreeSHA = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
	// ScratchImportDirName is the target directory inside promoted worktrees for regular scratch files.
	ScratchImportDirName = ".ace-scratch-imported"
	// CheckpointRefPrefix prefixes all checkpoint refs under the repo's refs namespace.
	CheckpointRefPrefix = "refs/ace/cp/"
)

// Sentinel errors returned by internal/ship.
var (
	ErrCheckpointNotFound = errors.New("ship: checkpoint not found")
	ErrInvalidRewindMode  = errors.New("ship: invalid rewind mode")
	ErrInvalidShipPolicy  = errors.New("ship: invalid ship policy")
	ErrGitCommandFailed   = errors.New("ship: git command failed")
	ErrUnsafePath         = errors.New("ship: unsafe path outside worktree")
)

// RewindMode identifies a rewind operation.
type RewindMode string

const (
	RewindPreview     RewindMode = "preview"
	RewindCodeOnly    RewindMode = "code_only"
	RewindBoth        RewindMode = "both"
	RewindContextOnly RewindMode = "context_only"
)

// WorkerController abstracts ACP worker lifecycle callbacks for RewindBoth so Layer 3
// does not import Layer 4 internal/acp.
type WorkerController interface {
	KillWorker(ctx context.Context, sessionID string) error
	ReplaySession(ctx context.Context, sessionID string, uptoTurn int) error
}

// ContextHandoffRunner abstracts Stage 2 /handoff execution for RewindContextOnly.
type ContextHandoffRunner interface {
	RunStage2Handoff(ctx context.Context, sessionID string) (successorSessionID string, summary string, err error)
}

// CheckpointOption configures CheckpointManager.
type CheckpointOption func(*CheckpointManager)

// WithClock sets an injectable Clock for timestamps and GC retention windows.
func WithClock(clock config.Clock) CheckpointOption {
	return func(m *CheckpointManager) {
		if clock != nil {
			m.clock = clock
		}
	}
}

// WithRetention overrides default 20-turn / 7-day ref GC limits.
func WithRetention(maxTurns, retentionDays int) CheckpointOption {
	return func(m *CheckpointManager) {
		if maxTurns > 0 {
			m.maxTurns = maxTurns
		}
		if retentionDays > 0 {
			m.retentionDays = retentionDays
		}
	}
}

// WithWorkerController wires worker teardown and replay for RewindBoth.
func WithWorkerController(wc WorkerController) CheckpointOption {
	return func(m *CheckpointManager) { m.workers = wc }
}

// WithContextHandoffRunner wires Stage 2 /handoff for RewindContextOnly.
func WithContextHandoffRunner(hr ContextHandoffRunner) CheckpointOption {
	return func(m *CheckpointManager) { m.handoff = hr }
}

// CheckpointManager creates shadow-index git checkpoints, performs repo-ref-locked GC,
// and executes preview / code_only / both / context_only rewinds.
type CheckpointManager struct {
	store         *db.Store
	runtimeDir    string
	clock         config.Clock
	maxTurns      int
	retentionDays int
	workers       WorkerController
	handoff       ContextHandoffRunner
}

// NewCheckpointManager constructs a CheckpointManager.
func NewCheckpointManager(store *db.Store, runtimeDir string, opts ...CheckpointOption) *CheckpointManager {
	m := &CheckpointManager{
		store:         store,
		runtimeDir:    runtimeDir,
		clock:         config.RealClock{},
		maxTurns:      DefaultCheckpointMaxTurns,
		retentionDays: DefaultCheckpointRetentionDays,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

// PreTurnRequest describes worktree snapshot capture immediately before a turn executes.
type PreTurnRequest struct {
	SessionID        string
	PrimaryProjectID *string
	WorktreePath     string
	TurnSeq          int
}

// PreTurnSnapshot captures the worktree state immediately before a turn executes.
type PreTurnSnapshot struct {
	PreTreeSHA   *string
	PreUntracked []string
	SkippedPaths []string
}

// CaptureCheckpointRequest describes a checkpoint to capture at the end of a turn.
type CaptureCheckpointRequest struct {
	SessionID          string
	PrimaryProjectID   *string
	WorktreePath       string
	TurnSeq            int
	UserPromptRaw      string
	PreSnapshot        *PreTurnSnapshot
	VerificationStatus string
	RunGC              bool
}

// CheckpointInfo describes a captured checkpoint persisted in SQLite and git refs.
type CheckpointInfo struct {
	SessionID             string
	TurnSeq               int
	UserPromptRaw         string
	PreTreeSHA            *string
	PostTreeSHA           *string
	RefName               string
	AgentCreatedUntracked []string
	SkippedPaths          []string
	ChangedFiles          []string
	PrunedRefs            []string
	CreatedAt             int64
}

// RewindRequest describes a preview or destructive rewind to turn_seq.
type RewindRequest struct {
	SessionID        string
	PrimaryProjectID *string
	WorktreePath     string
	TurnSeq          int
	Mode             RewindMode
}

// RewindResult describes the outcome of a rewind operation.
type RewindResult struct {
	Mode                  RewindMode `json:"mode"`
	TurnSeq               int        `json:"turn_seq"`
	RestoredTreeSHA       string     `json:"restored_tree_sha,omitempty"`
	UserPromptRaw         string     `json:"user_prompt_raw"`
	SkippedPaths          []string   `json:"skipped_paths"`
	AgentCreatedUntracked []string   `json:"agent_created_untracked"`
	DeletedFiles          []string   `json:"deleted_files,omitempty"`
	StateDelta            string     `json:"state_delta,omitempty"`
	SuccessorSessionID    string     `json:"successor_session_id,omitempty"`
	HandoffSummary        string     `json:"handoff_summary,omitempty"`
}

func isProjectless(primaryProjectID *string) bool {
	return primaryProjectID == nil || strings.TrimSpace(*primaryProjectID) == ""
}

// CapturePreTurn records the pre-turn shadow tree SHA and pre-existing untracked files
// (such as .env) so subsequent checkpoints only mark newly created untracked files as
// agent-created. Prior turns' agent-created untracked files for req.SessionID are excluded
// from PreUntracked and preserved in PreTreeSHA so multi-turn rewinds keep earlier turns'
// files while never capturing or deleting pre-existing .env. Projectless sessions return
// empty nil-SHA snapshots with zero git calls.
func (m *CheckpointManager) CapturePreTurn(ctx context.Context, req PreTurnRequest) (PreTurnSnapshot, error) {
	if isProjectless(req.PrimaryProjectID) {
		return PreTurnSnapshot{}, nil
	}
	priorAgent, err := m.loadPriorAgentCreatedUntracked(ctx, req.SessionID, req.TurnSeq)
	if err != nil {
		return PreTurnSnapshot{}, err
	}
	priorSet := stringSet(priorAgent)

	var snap PreTurnSnapshot
	err = gitlock.WithWorktreeLock(ctx, req.WorktreePath, func() error {
		untracked, uerr := listUntrackedFiles(ctx, req.WorktreePath)
		if uerr != nil {
			return uerr
		}
		preUntracked := make([]string, 0, len(untracked))
		for _, p := range untracked {
			if !priorSet[p] {
				preUntracked = append(preUntracked, p)
			}
		}
		submodules, serr := detectSubmodules(ctx, req.WorktreePath)
		if serr != nil {
			return serr
		}
		includePrior, ierr := existingNonSkippedPaths(req.WorktreePath, priorAgent, submodules)
		if ierr != nil {
			return ierr
		}
		preSet := stringSet(preUntracked)
		treeSHA, skipped, terr := m.writeShadowTree(ctx, req.WorktreePath, preSet, includePrior)
		if terr != nil {
			return terr
		}
		snap = PreTurnSnapshot{
			PreTreeSHA:   &treeSHA,
			PreUntracked: preUntracked,
			SkippedPaths: skipped,
		}
		return nil
	})
	return snap, err
}

// CaptureCheckpoint builds a shadow-index snapshot (skipping >2 MiB files, build outputs,
// result symlinks, and submodules), updates refs/ace/cp/<sid>/<turn_seq> under ace-refs.lock,
// optionally runs 20-turn / 7-day ref GC, and persists the checkpoint row in SQLite.
func (m *CheckpointManager) CaptureCheckpoint(ctx context.Context, req CaptureCheckpointRequest) (CheckpointInfo, error) {
	nowUnix := m.clock.Now().Unix()
	if strings.TrimSpace(req.SessionID) == "" {
		return CheckpointInfo{}, errors.New("ship: sessionID is required")
	}
	info := CheckpointInfo{
		SessionID:             req.SessionID,
		TurnSeq:               req.TurnSeq,
		UserPromptRaw:         req.UserPromptRaw,
		AgentCreatedUntracked: []string{},
		SkippedPaths:          []string{},
		ChangedFiles:          []string{},
		CreatedAt:             nowUnix,
	}

	if isProjectless(req.PrimaryProjectID) {
		if m.store != nil {
			if err := m.persistCheckpoint(ctx, info, req.VerificationStatus); err != nil {
				return CheckpointInfo{}, err
			}
		}
		return info, nil
	}

	priorAgent, err := m.loadPriorAgentCreatedUntracked(ctx, req.SessionID, req.TurnSeq)
	if err != nil {
		return CheckpointInfo{}, err
	}
	priorAgentSet := stringSet(priorAgent)

	var preUntracked map[string]bool
	var preTreeSHA string
	hasPreSnapshot := req.PreSnapshot != nil
	if hasPreSnapshot {
		preUntracked = make(map[string]bool, len(req.PreSnapshot.PreUntracked))
		for _, p := range req.PreSnapshot.PreUntracked {
			if !priorAgentSet[p] {
				preUntracked[p] = true
			}
		}
		if req.PreSnapshot.PreTreeSHA != nil {
			preTreeSHA = *req.PreSnapshot.PreTreeSHA
			p := preTreeSHA
			info.PreTreeSHA = &p
		}
	} else {
		preUntracked = map[string]bool{}
	}

	var postTreeSHA string
	var gitCommonDir string
	err = gitlock.WithWorktreeLock(ctx, req.WorktreePath, func() error {
		var cerr error
		gitCommonDir, cerr = resolveGitCommonDir(ctx, req.WorktreePath)
		if cerr != nil {
			return cerr
		}

		submodules, serr := detectSubmodules(ctx, req.WorktreePath)
		if serr != nil {
			return serr
		}

		postUntracked, uerr := listUntrackedFiles(ctx, req.WorktreePath)
		if uerr != nil {
			return uerr
		}

		// When PreSnapshot is nil, treat all non-session-owned untracked files as
		// pre-existing so files like .env are never claimed or deleted on rewind.
		if !hasPreSnapshot {
			for _, p := range postUntracked {
				if !priorAgentSet[p] {
					preUntracked[p] = true
				}
			}
		}

		var skipped []string
		skippedSet := make(map[string]bool)
		addSkipped := func(p string) {
			if !skippedSet[p] {
				skippedSet[p] = true
				skipped = append(skipped, p)
			}
		}
		if req.PreSnapshot != nil {
			for _, sp := range req.PreSnapshot.SkippedPaths {
				addSkipped(sp)
			}
		}

		// Record only newly created untracked files that are not skipped and not already
		// owned by prior turns.
		var agentCreated []string
		for _, p := range postUntracked {
			if preUntracked[p] || priorAgentSet[p] {
				continue
			}
			skip, reasonErr := shouldSkipWorkingPath(req.WorktreePath, p, submodules)
			if reasonErr != nil {
				return reasonErr
			}
			if skip {
				addSkipped(p)
				continue
			}
			agentCreated = append(agentCreated, p)
		}
		sort.Strings(agentCreated)

		includePrior, ierr := existingNonSkippedPaths(req.WorktreePath, priorAgent, submodules)
		if ierr != nil {
			return ierr
		}
		includeSet := stringSet(agentCreated)
		for _, p := range includePrior {
			includeSet[p] = true
		}

		var treeSkipped []string
		var terr error
		postTreeSHA, treeSkipped, terr = m.writeShadowTree(ctx, req.WorktreePath, preUntracked, sortedKeys(includeSet))
		if terr != nil {
			return terr
		}
		for _, sp := range treeSkipped {
			addSkipped(sp)
		}
		sort.Strings(skipped)

		if preTreeSHA == "" {
			headTree, herr := resolveHeadTreeSHA(ctx, req.WorktreePath)
			if herr != nil {
				return herr
			}
			preTreeSHA = headTree
			p := preTreeSHA
			info.PreTreeSHA = &p
		}

		changed, derr := diffTreeNames(ctx, req.WorktreePath, preTreeSHA, postTreeSHA)
		if derr != nil {
			return derr
		}
		info.PostTreeSHA = &postTreeSHA
		info.AgentCreatedUntracked = agentCreated
		info.SkippedPaths = skipped
		info.ChangedFiles = changed
		return nil
	})
	if err != nil {
		return CheckpointInfo{}, err
	}

	safeSID := sanitizeRefSegment(req.SessionID)
	refName := fmt.Sprintf("%s%s/%d", CheckpointRefPrefix, safeSID, req.TurnSeq)
	info.RefName = refName

	if err := gitlock.WithRepoRefLock(ctx, gitCommonDir, func() error {
		if _, err := runGit(ctx, req.WorktreePath, nil, "update-ref", refName, postTreeSHA); err != nil {
			return err
		}
		if req.RunGC {
			pruned, gerr := m.gcSessionRefsLocked(ctx, req.WorktreePath, req.SessionID, safeSID, nowUnix)
			if gerr != nil {
				return gerr
			}
			info.PrunedRefs = pruned
		}
		return nil
	}); err != nil {
		return CheckpointInfo{}, err
	}

	if m.store != nil {
		if err := m.persistCheckpoint(ctx, info, req.VerificationStatus); err != nil {
			return CheckpointInfo{}, err
		}
	}
	return info, nil
}

// GCRefs acquires ace-refs.lock and prunes refs/ace/cp/<session_id>/* exceeding maxTurns
// or older than retentionDays according to the injectable Clock.
func (m *CheckpointManager) GCRefs(ctx context.Context, worktreePath, sessionID string) ([]string, error) {
	gitCommonDir, err := resolveGitCommonDir(ctx, worktreePath)
	if err != nil {
		return nil, err
	}
	safeSID := sanitizeRefSegment(sessionID)
	var pruned []string
	err = gitlock.WithRepoRefLock(ctx, gitCommonDir, func() error {
		var gerr error
		pruned, gerr = m.gcSessionRefsLocked(ctx, worktreePath, sessionID, safeSID, m.clock.Now().Unix())
		return gerr
	})
	return pruned, err
}

func (m *CheckpointManager) gcSessionRefsLocked(ctx context.Context, worktreePath, sessionID, safeSID string, nowUnix int64) ([]string, error) {
	prefix := CheckpointRefPrefix + safeSID + "/"
	out, err := runGit(ctx, worktreePath, nil, "for-each-ref", "--format=%(refname)", prefix)
	if err != nil {
		return nil, err
	}
	type refEntry struct {
		turn int
		name string
	}
	var entries []refEntry
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		turnStr := strings.TrimPrefix(line, prefix)
		turn, convErr := strconv.Atoi(turnStr)
		if convErr != nil {
			continue
		}
		entries = append(entries, refEntry{turn: turn, name: line})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].turn > entries[j].turn
	})

	createdByTurn := make(map[int]int64)
	if m.store != nil {
		rows, qerr := m.store.Reader().QueryContext(ctx,
			`SELECT turn_seq, created_at FROM checkpoints WHERE session_id = ?;`,
			sessionID,
		)
		if qerr != nil {
			return nil, fmt.Errorf("ship: query checkpoint ages for GC: %w", qerr)
		}
		for rows.Next() {
			var tseq int
			var ts int64
			if serr := rows.Scan(&tseq, &ts); serr != nil {
				cerr := rows.Close()
				return nil, errors.Join(fmt.Errorf("ship: scan checkpoint age: %w", serr), cerr)
			}
			createdByTurn[tseq] = ts
		}
		if rerr := rows.Err(); rerr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("ship: iterate checkpoint ages: %w", rerr), cerr)
		}
		if cerr := rows.Close(); cerr != nil {
			return nil, fmt.Errorf("ship: close checkpoint age rows: %w", cerr)
		}
	}

	retentionCutoff := nowUnix - int64(m.retentionDays)*86400
	var pruned []string
	for idx, entry := range entries {
		overCount := m.maxTurns > 0 && idx >= m.maxTurns
		overAge := false
		if ts, ok := createdByTurn[entry.turn]; ok && m.retentionDays > 0 {
			overAge = ts <= retentionCutoff
		}
		if !overCount && !overAge {
			continue
		}
		if _, derr := runGit(ctx, worktreePath, nil, "update-ref", "-d", entry.name); derr != nil {
			return pruned, derr
		}
		pruned = append(pruned, entry.name)
	}
	sort.Strings(pruned)
	return pruned, nil
}

// Rewind implements preview and all three rewind modes (code_only, both, context_only).
func (m *CheckpointManager) Rewind(ctx context.Context, req RewindRequest) (RewindResult, error) {
	switch req.Mode {
	case RewindPreview, RewindCodeOnly, RewindBoth, RewindContextOnly:
	default:
		return RewindResult{}, fmt.Errorf("%w: %q", ErrInvalidRewindMode, req.Mode)
	}
	if m.store == nil {
		return RewindResult{}, errors.New("ship: db store required for rewind")
	}
	cp, err := m.loadCheckpoint(ctx, req.SessionID, req.TurnSeq)
	if err != nil {
		return RewindResult{}, err
	}
	// Aggregate agent-created untracked files and skipped paths for turns >= req.TurnSeq
	// so rewinding across multiple turns cleans up every agent-created file without touching
	// pre-existing .env or any skipped artifacts.
	agentFiles, err := m.loadAgentCreatedUntrackedFrom(ctx, req.SessionID, req.TurnSeq)
	if err != nil {
		return RewindResult{}, err
	}
	skippedPaths, err := m.loadSkippedPathsFrom(ctx, req.SessionID, req.TurnSeq)
	if err != nil {
		return RewindResult{}, err
	}
	skippedSet := stringSet(skippedPaths)
	for _, sp := range cp.SkippedPaths {
		skippedSet[sp] = true
	}
	skippedPaths = sortedKeys(skippedSet)

	res := RewindResult{
		Mode:                  req.Mode,
		TurnSeq:               req.TurnSeq,
		UserPromptRaw:         cp.UserPromptRaw,
		SkippedPaths:          nonNilSlice(skippedPaths),
		AgentCreatedUntracked: nonNilSlice(agentFiles),
	}
	if cp.PreTreeSHA != nil {
		res.RestoredTreeSHA = *cp.PreTreeSHA
	}

	switch req.Mode {
	case RewindPreview:
		return res, nil

	case RewindContextOnly:
		// Zero disk edits: dirty worktree files remain 100% untouched.
		if m.handoff != nil {
			succID, summary, herr := m.handoff.RunStage2Handoff(ctx, req.SessionID)
			if herr != nil {
				return RewindResult{}, herr
			}
			res.SuccessorSessionID = succID
			res.HandoffSummary = summary
		}
		return res, nil

	case RewindCodeOnly, RewindBoth:
		if !isProjectless(req.PrimaryProjectID) && cp.PreTreeSHA != nil && *cp.PreTreeSHA != "" {
			deleted, rerr := m.restoreTree(ctx, req.WorktreePath, *cp.PreTreeSHA, agentFiles, skippedPaths)
			if rerr != nil {
				return RewindResult{}, rerr
			}
			res.DeletedFiles = deleted
		}
		if req.Mode == RewindCodeOnly {
			delta := fmt.Sprintf(
				"<system-state-delta>\nWorktree rewound (code_only) to turn %d (tree %s). Pre-existing untracked files were preserved.\n</system-state-delta>",
				req.TurnSeq, res.RestoredTreeSHA,
			)
			res.StateDelta = delta
			if _, err := m.store.InsertEvent(ctx, db.EventRecord{
				SessionID:   req.SessionID,
				TurnSeq:     req.TurnSeq,
				Layer:       1,
				Kind:        "state_delta",
				SummaryText: fmt.Sprintf("code_only rewind to turn %d", req.TurnSeq),
				CreatedAt:   m.clock.Now().Unix(),
			}); err != nil {
				return RewindResult{}, fmt.Errorf("ship: record rewind state_delta: %w", err)
			}
			return res, nil
		}
		// RewindBoth: kill active ACP worker PGID, delete superseded refs & DB checkpoints
		// for turn_seq >= req.TurnSeq, and replay Stage 1 history for turns 1..N-1.
		if m.workers != nil {
			if err := m.workers.KillWorker(ctx, req.SessionID); err != nil {
				return RewindResult{}, fmt.Errorf("ship: kill worker during rewind both: %w", err)
			}
		}
		if !isProjectless(req.PrimaryProjectID) && strings.TrimSpace(req.WorktreePath) != "" {
			gitCommonDir, gerr := resolveGitCommonDir(ctx, req.WorktreePath)
			if gerr != nil {
				return RewindResult{}, gerr
			}
			safeSID := sanitizeRefSegment(req.SessionID)
			if err := gitlock.WithRepoRefLock(ctx, gitCommonDir, func() error {
				return deleteSessionRefsFromLocked(ctx, req.WorktreePath, safeSID, req.TurnSeq)
			}); err != nil {
				return RewindResult{}, err
			}
		}
		if _, err := m.store.Writer().ExecContext(ctx,
			`DELETE FROM checkpoints WHERE session_id = ? AND turn_seq >= ?;`,
			req.SessionID, req.TurnSeq,
		); err != nil {
			return RewindResult{}, fmt.Errorf("ship: delete abandoned checkpoints: %w", err)
		}
		if m.workers != nil {
			upto := req.TurnSeq - 1
			if upto < 0 {
				upto = 0
			}
			if err := m.workers.ReplaySession(ctx, req.SessionID, upto); err != nil {
				return RewindResult{}, fmt.Errorf("ship: replay session during rewind both: %w", err)
			}
		}
		return res, nil
	}
	return res, nil
}

func (m *CheckpointManager) restoreTree(ctx context.Context, worktreePath, targetTree string, agentCreated, skippedPaths []string) ([]string, error) {
	var deleted []string
	err := gitlock.WithWorktreeLock(ctx, worktreePath, func() error {
		targetFiles, terr := listTreePaths(ctx, worktreePath, targetTree)
		if terr != nil {
			return terr
		}
		targetSet := stringSet(targetFiles)

		headTree, herr := resolveHeadTreeSHA(ctx, worktreePath)
		if herr != nil {
			return herr
		}
		headFiles, hferr := listTreePaths(ctx, worktreePath, headTree)
		if hferr != nil {
			return hferr
		}
		submodules, serr := detectSubmodules(ctx, worktreePath)
		if serr != nil {
			return serr
		}
		skippedSet := stringSet(skippedPaths)

		absWT, aerr := filepath.Abs(worktreePath)
		if aerr != nil {
			return fmt.Errorf("ship: abs worktree: %w", aerr)
		}

		// Delete agent-created untracked files and non-skipped tracked files absent from
		// targetTree. Pre-existing untracked files (like .env), skipped artifacts, and
		// submodules are never removed, and symlink parent segments are never traversed.
		candidateSet := make(map[string]bool)
		for _, p := range agentCreated {
			if !targetSet[p] && !submodules[p] {
				candidateSet[p] = true
			}
		}
		for _, p := range headFiles {
			if !targetSet[p] && !submodules[p] {
				candidateSet[p] = true
			}
		}

		for _, rel := range sortedKeys(candidateSet) {
			if isPathInSkippedSet(rel, skippedSet) || isSkippedFile(rel, filepath.Base(rel), 0) {
				continue
			}
			full, ferr := safeJoinWithin(absWT, rel)
			if ferr != nil {
				return ferr
			}
			if verr := verifyNoSymlinkComponents(absWT, rel); verr != nil {
				return verr
			}
			skip, skerr := shouldSkipWorkingPath(worktreePath, rel, submodules)
			if skerr != nil {
				return skerr
			}
			if skip {
				continue
			}
			info, lerr := os.Lstat(full)
			if errors.Is(lerr, os.ErrNotExist) {
				continue
			}
			if lerr != nil {
				return fmt.Errorf("ship: lstat %s: %w", rel, lerr)
			}
			if isSkippedFile(rel, filepath.Base(rel), info.Mode()) {
				continue
			}
			if info.IsDir() {
				continue
			}
			if rerr := os.Remove(full); rerr != nil {
				return fmt.Errorf("ship: remove %s: %w", rel, rerr)
			}
			deleted = append(deleted, rel)
			pruneEmptyParents(absWT, filepath.Dir(full))
		}

		// Check out targetTree using a temporary shadow index so real .git/index is untouched.
		if targetTree != EmptyTreeSHA {
			shadowPath, cleanup, serr := m.newShadowIndexPath()
			if serr != nil {
				return serr
			}
			defer cleanup()
			env := []string{"GIT_INDEX_FILE=" + shadowPath}
			if _, err := runGit(ctx, worktreePath, env, "read-tree", targetTree); err != nil {
				return err
			}
			if _, err := runGit(ctx, worktreePath, env, "checkout-index", "-f", "-a"); err != nil {
				return err
			}
		}
		sort.Strings(deleted)
		return nil
	})
	return deleted, err
}

func (m *CheckpointManager) newShadowIndexPath() (string, func(), error) {
	dir := m.runtimeDir
	if strings.TrimSpace(dir) == "" {
		dir = os.TempDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, fmt.Errorf("ship: mkdir runtime dir: %w", err)
	}
	p := filepath.Join(dir, "ACE_SHADOW_INDEX-"+ulid.Make().String())
	cleanup := func() {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return
		}
	}
	return p, cleanup, nil
}

func (m *CheckpointManager) writeShadowTree(
	ctx context.Context,
	worktreePath string,
	preUntracked map[string]bool,
	includeUntracked []string,
) (treeSHA string, skipped []string, retErr error) {
	shadowPath, cleanup, err := m.newShadowIndexPath()
	if err != nil {
		return "", nil, err
	}
	defer cleanup()

	submodules, err := detectSubmodules(ctx, worktreePath)
	if err != nil {
		return "", nil, err
	}

	env := []string{"GIT_INDEX_FILE=" + shadowPath}
	headTree, err := resolveHeadTreeSHA(ctx, worktreePath)
	if err != nil {
		return "", nil, err
	}
	if _, err := runGit(ctx, worktreePath, env, "read-tree", headTree); err != nil {
		return "", nil, err
	}

	trackedOut, err := runGit(ctx, worktreePath, nil, "ls-files", "-z")
	if err != nil {
		return "", nil, err
	}

	skippedSet := make(map[string]bool)
	addSkip := func(p string) {
		if !skippedSet[p] {
			skippedSet[p] = true
			skipped = append(skipped, p)
		}
	}

	candidateSet := make(map[string]bool)
	for _, p := range splitNUL(trackedOut) {
		candidateSet[p] = true
	}
	for _, p := range includeUntracked {
		if !preUntracked[p] {
			candidateSet[p] = true
		}
	}

	var toAdd []string
	var toRemove []string
	for _, rel := range sortedKeys(candidateSet) {
		skip, serr := shouldSkipWorkingPath(worktreePath, rel, submodules)
		if serr != nil {
			return "", nil, serr
		}
		if skip {
			addSkip(rel)
			toRemove = append(toRemove, rel)
			continue
		}
		full := filepath.Join(worktreePath, filepath.FromSlash(rel))
		info, lerr := os.Lstat(full)
		if errors.Is(lerr, os.ErrNotExist) {
			toRemove = append(toRemove, rel)
			continue
		}
		if lerr != nil {
			return "", nil, fmt.Errorf("ship: lstat %s: %w", rel, lerr)
		}
		if info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			toAdd = append(toAdd, rel)
		}
	}

	// Also walk the worktree to record any skipped untracked artifacts (e.g. >2 MiB binary,
	// node_modules/, target/, build/, .gradle/, *.apk, *.img, result symlink, submodules)
	// in skipped_paths_json without staging them.
	if werr := filepath.WalkDir(worktreePath, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == worktreePath {
			return nil
		}
		rel, rerr := filepath.Rel(worktreePath, path)
		if rerr != nil {
			return rerr
		}
		relSlash := filepath.ToSlash(rel)
		if relSlash == ".git" || strings.HasPrefix(relSlash, ".git/") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if isSkippedDirName(d.Name()) || submodules[relSlash] {
				addSkip(relSlash + "/")
				return filepath.SkipDir
			}
			if _, gerr := os.Lstat(filepath.Join(path, ".git")); gerr == nil {
				addSkip(relSlash + "/")
				return filepath.SkipDir
			}
			return nil
		}
		if isSkippedFile(relSlash, d.Name(), d.Type()) {
			addSkip(relSlash)
			return nil
		}
		info, ierr := os.Lstat(path)
		if ierr != nil {
			return ierr
		}
		if info.Mode().IsRegular() && info.Size() > MaxCheckpointFileBytes {
			addSkip(relSlash)
		}
		return nil
	}); werr != nil {
		return "", nil, fmt.Errorf("ship: scan skipped paths: %w", werr)
	}

	if len(toRemove) > 0 {
		args := append([]string{"update-index", "--force-remove", "--"}, toRemove...)
		if _, err := runGit(ctx, worktreePath, env, args...); err != nil {
			return "", nil, err
		}
	}
	if len(toAdd) > 0 {
		args := append([]string{"update-index", "--add", "--"}, toAdd...)
		if _, err := runGit(ctx, worktreePath, env, args...); err != nil {
			return "", nil, err
		}
	}

	out, err := runGit(ctx, worktreePath, env, "write-tree")
	if err != nil {
		return "", nil, err
	}
	sort.Strings(skipped)
	return strings.TrimSpace(out), skipped, nil
}

func (m *CheckpointManager) persistCheckpoint(ctx context.Context, info CheckpointInfo, verificationStatus string) (retErr error) {
	if verificationStatus == "" {
		verificationStatus = "none"
	}
	agentJSON, err := json.Marshal(nonNilSlice(info.AgentCreatedUntracked))
	if err != nil {
		return fmt.Errorf("ship: marshal agent_created_untracked_json: %w", err)
	}
	skippedJSON, err := json.Marshal(nonNilSlice(info.SkippedPaths))
	if err != nil {
		return fmt.Errorf("ship: marshal skipped_paths_json: %w", err)
	}
	changedText := strings.Join(info.ChangedFiles, " ")

	tx, err := m.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("ship: begin persistCheckpoint tx: %w", err)
	}
	defer func() {
		if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
			retErr = errors.Join(retErr, fmt.Errorf("ship: rollback checkpoint tx: %w", rerr))
		}
	}()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO checkpoints(
			session_id, turn_seq, user_prompt_raw, pre_tree_sha, post_tree_sha,
			agent_created_untracked_json, skipped_paths_json, changed_files_text,
			verification_status, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id, turn_seq) DO UPDATE SET
			user_prompt_raw = excluded.user_prompt_raw,
			pre_tree_sha = excluded.pre_tree_sha,
			post_tree_sha = excluded.post_tree_sha,
			agent_created_untracked_json = excluded.agent_created_untracked_json,
			skipped_paths_json = excluded.skipped_paths_json,
			changed_files_text = excluded.changed_files_text,
			verification_status = excluded.verification_status,
			created_at = excluded.created_at;`,
		info.SessionID, info.TurnSeq, info.UserPromptRaw, info.PreTreeSHA, info.PostTreeSHA,
		string(agentJSON), string(skippedJSON), changedText, verificationStatus, info.CreatedAt,
	); err != nil {
		return fmt.Errorf("ship: upsert checkpoint row: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE events_fts SET changed_files_text = ? WHERE rowid IN (SELECT seq FROM events WHERE session_id = ? AND turn_seq = ?);`,
		changedText, info.SessionID, info.TurnSeq,
	); err != nil {
		return fmt.Errorf("ship: sync events_fts changed_files_text: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("ship: commit persistCheckpoint tx: %w", err)
	}
	return nil
}

func (m *CheckpointManager) loadCheckpoint(ctx context.Context, sessionID string, turnSeq int) (CheckpointInfo, error) {
	var cp CheckpointInfo
	var preSHA, postSHA sql.NullString
	var agentJSON, skippedJSON string
	err := m.store.Reader().QueryRowContext(ctx, `
		SELECT session_id, turn_seq, user_prompt_raw, pre_tree_sha, post_tree_sha,
		       agent_created_untracked_json, skipped_paths_json, created_at
		FROM checkpoints
		WHERE session_id = ? AND turn_seq = ?;`,
		sessionID, turnSeq,
	).Scan(&cp.SessionID, &cp.TurnSeq, &cp.UserPromptRaw, &preSHA, &postSHA, &agentJSON, &skippedJSON, &cp.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return CheckpointInfo{}, fmt.Errorf("%w: session=%s turn=%d", ErrCheckpointNotFound, sessionID, turnSeq)
	}
	if err != nil {
		return CheckpointInfo{}, fmt.Errorf("ship: load checkpoint: %w", err)
	}
	if preSHA.Valid && preSHA.String != "" {
		v := preSHA.String
		cp.PreTreeSHA = &v
	}
	if postSHA.Valid && postSHA.String != "" {
		v := postSHA.String
		cp.PostTreeSHA = &v
	}
	if err := json.Unmarshal([]byte(agentJSON), &cp.AgentCreatedUntracked); err != nil {
		return CheckpointInfo{}, fmt.Errorf("ship: decode agent_created_untracked_json: %w", err)
	}
	if err := json.Unmarshal([]byte(skippedJSON), &cp.SkippedPaths); err != nil {
		return CheckpointInfo{}, fmt.Errorf("ship: decode skipped_paths_json: %w", err)
	}
	return cp, nil
}

func (m *CheckpointManager) loadAgentCreatedUntrackedFrom(ctx context.Context, sessionID string, fromTurn int) ([]string, error) {
	return m.loadJSONStringSet(ctx, "agent_created_untracked_json",
		`SELECT agent_created_untracked_json FROM checkpoints WHERE session_id = ? AND turn_seq >= ? ORDER BY turn_seq ASC;`,
		sessionID, fromTurn,
	)
}

func (m *CheckpointManager) loadPriorAgentCreatedUntracked(ctx context.Context, sessionID string, beforeTurn int) ([]string, error) {
	if m.store == nil || strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	if beforeTurn > 0 {
		return m.loadJSONStringSet(ctx, "agent_created_untracked_json",
			`SELECT agent_created_untracked_json FROM checkpoints WHERE session_id = ? AND turn_seq < ? ORDER BY turn_seq ASC;`,
			sessionID, beforeTurn,
		)
	}
	return m.loadJSONStringSet(ctx, "agent_created_untracked_json",
		`SELECT agent_created_untracked_json FROM checkpoints WHERE session_id = ? ORDER BY turn_seq ASC;`,
		sessionID,
	)
}

func (m *CheckpointManager) loadSkippedPathsFrom(ctx context.Context, sessionID string, fromTurn int) ([]string, error) {
	return m.loadJSONStringSet(ctx, "skipped_paths_json",
		`SELECT skipped_paths_json FROM checkpoints WHERE session_id = ? AND turn_seq >= ? ORDER BY turn_seq ASC;`,
		sessionID, fromTurn,
	)
}

func (m *CheckpointManager) loadJSONStringSet(ctx context.Context, col, query string, args ...any) ([]string, error) {
	rows, err := m.store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("ship: query %s: %w", col, err)
	}
	seen := make(map[string]bool)
	for rows.Next() {
		var raw string
		if serr := rows.Scan(&raw); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("ship: scan %s: %w", col, serr), cerr)
		}
		var list []string
		if jerr := json.Unmarshal([]byte(raw), &list); jerr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("ship: decode %s: %w", col, jerr), cerr)
		}
		for _, p := range list {
			seen[p] = true
		}
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("ship: iterate %s: %w", col, rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("ship: close %s rows: %w", col, cerr)
	}
	return sortedKeys(seen), nil
}

func deleteSessionRefsFromLocked(ctx context.Context, worktreePath, safeSID string, fromTurn int) error {
	prefix := CheckpointRefPrefix + safeSID + "/"
	out, err := runGit(ctx, worktreePath, nil, "for-each-ref", "--format=%(refname)", prefix)
	if err != nil {
		return err
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		turnStr := strings.TrimPrefix(line, prefix)
		turn, convErr := strconv.Atoi(turnStr)
		if convErr != nil || turn < fromTurn {
			continue
		}
		if _, derr := runGit(ctx, worktreePath, nil, "update-ref", "-d", line); derr != nil {
			return derr
		}
	}
	return nil
}

func existingNonSkippedPaths(worktreePath string, paths []string, submodules map[string]bool) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	absWT, err := filepath.Abs(worktreePath)
	if err != nil {
		return nil, fmt.Errorf("ship: abs worktree: %w", err)
	}
	var out []string
	for _, rel := range paths {
		rel = filepath.ToSlash(rel)
		if _, serr := safeJoinWithin(absWT, rel); serr != nil {
			continue
		}
		if verr := verifyNoSymlinkComponents(absWT, rel); verr != nil {
			continue
		}
		full := filepath.Join(absWT, filepath.FromSlash(rel))
		info, lerr := os.Lstat(full)
		if errors.Is(lerr, os.ErrNotExist) {
			continue
		}
		if lerr != nil {
			return nil, fmt.Errorf("ship: lstat prior path %s: %w", rel, lerr)
		}
		if info.IsDir() {
			continue
		}
		skip, skerr := shouldSkipWorkingPath(worktreePath, rel, submodules)
		if skerr != nil {
			return nil, skerr
		}
		if skip {
			continue
		}
		out = append(out, rel)
	}
	sort.Strings(out)
	return out, nil
}

// ShipRequest describes a post-gate shipping action.
type ShipRequest struct {
	SessionID             string
	PrimaryProjectID      *string
	WorktreePath          string
	Branch                string
	CommitMessage         string
	AgentCreatedUntracked []string
	PreUntracked          []string
}

// ShipResult captures the outcome of ShipPolicy execution.
type ShipResult struct {
	Policy          string `json:"policy"`
	Noop            bool   `json:"noop,omitempty"`
	CommitSHA       string `json:"commit_sha,omitempty"`
	HandoffRequired bool   `json:"handoff_required,omitempty"`
	Output          string `json:"output,omitempty"`
}

// Shipper applies a configured ShipPolicy after Tier 4 gates pass.
type Shipper interface {
	Ship(ctx context.Context, req ShipRequest) (ShipResult, error)
}

// NoopShipper is bound to Projectless ([GN] General) sessions so zero git commands execute.
type NoopShipper struct{}

// Ship returns a no-op result without invoking git or external hooks.
func (NoopShipper) Ship(_ context.Context, _ ShipRequest) (ShipResult, error) {
	return ShipResult{Policy: "noop", Noop: true}, nil
}

// ConfiguredShipper implements local_commit, pr_review, and auto_merge policies.
type ConfiguredShipper struct {
	cfg config.ShipConfig
}

// NewShipper constructs a Shipper for cfg; Projectless sessions always receive NoopShipper.
func NewShipper(cfg config.ShipConfig, primaryProjectID *string) (Shipper, error) {
	if isProjectless(primaryProjectID) {
		return NoopShipper{}, nil
	}
	policy := cfg.Policy
	if policy == "" {
		policy = "local_commit"
	}
	switch policy {
	case "local_commit", "pr_review", "auto_merge":
		cfg.Policy = policy
		return &ConfiguredShipper{cfg: cfg}, nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrInvalidShipPolicy, policy)
	}
}

// Ship executes the configured shipping policy directly without invoking a shell.
func (s *ConfiguredShipper) Ship(ctx context.Context, req ShipRequest) (ShipResult, error) {
	if isProjectless(req.PrimaryProjectID) {
		return NoopShipper{}.Ship(ctx, req)
	}
	res := ShipResult{Policy: s.cfg.Policy}

	for _, proj := range s.cfg.SelfHostHandoffProjects {
		if req.PrimaryProjectID != nil && proj == *req.PrimaryProjectID {
			res.HandoffRequired = true
			break
		}
	}

	commitMsg := strings.TrimSpace(req.CommitMessage)
	if commitMsg == "" {
		commitMsg = fmt.Sprintf("ace-lab: session %s checkpoint", req.SessionID)
	}

	if err := gitlock.WithWorktreeLock(ctx, req.WorktreePath, func() error {
		gitCommonDir, gerr := resolveGitCommonDir(ctx, req.WorktreePath)
		if gerr != nil {
			return gerr
		}
		submodules, serr := detectSubmodules(ctx, req.WorktreePath)
		if serr != nil {
			return serr
		}
		absWT, aerr := filepath.Abs(req.WorktreePath)
		if aerr != nil {
			return fmt.Errorf("ship: abs worktree: %w", aerr)
		}

		toStageSet := make(map[string]bool)
		modDelOut, err := runGit(ctx, req.WorktreePath, nil, "ls-files", "-z", "--modified", "--deleted")
		if err != nil {
			return err
		}
		for _, rel := range splitNUL(modDelOut) {
			if isSkippedFile(rel, filepath.Base(rel), 0) || submodules[rel] {
				continue
			}
			if _, serr := safeJoinWithin(absWT, rel); serr != nil {
				return serr
			}
			if verr := verifyNoSymlinkComponents(absWT, rel); verr != nil {
				return verr
			}
			skip, skerr := shouldSkipWorkingPath(req.WorktreePath, rel, submodules)
			if skerr != nil {
				return skerr
			}
			if skip {
				continue
			}
			toStageSet[rel] = true
		}

		preSet := stringSet(req.PreUntracked)
		for _, raw := range req.AgentCreatedUntracked {
			rel := filepath.ToSlash(raw)
			if rel == "" || preSet[rel] || submodules[rel] {
				continue
			}
			if isSkippedFile(rel, filepath.Base(rel), 0) {
				continue
			}
			full, serr := safeJoinWithin(absWT, rel)
			if serr != nil {
				return serr
			}
			if verr := verifyNoSymlinkComponents(absWT, rel); verr != nil {
				return verr
			}
			if _, lerr := os.Lstat(full); errors.Is(lerr, os.ErrNotExist) {
				continue
			} else if lerr != nil {
				return fmt.Errorf("ship: lstat agent-created %s: %w", rel, lerr)
			}
			skip, skerr := shouldSkipWorkingPath(req.WorktreePath, rel, submodules)
			if skerr != nil {
				return skerr
			}
			if skip {
				continue
			}
			toStageSet[rel] = true
		}

		toStage := sortedKeys(toStageSet)
		if len(toStage) > 0 {
			args := append([]string{"add", "-A", "--"}, toStage...)
			if _, err := runGit(ctx, req.WorktreePath, nil, args...); err != nil {
				return err
			}
		}

		return gitlock.WithRepoRefLock(ctx, gitCommonDir, func() error {
			staged, serr := runGit(ctx, req.WorktreePath, nil, "diff", "--cached", "--name-only", "-z")
			if serr != nil {
				return serr
			}
			if strings.TrimSpace(staged) != "" {
				if _, err := runGit(ctx, req.WorktreePath, nil, "commit", "-m", commitMsg); err != nil {
					return err
				}
			}
			sha, rerr := runGit(ctx, req.WorktreePath, nil, "rev-parse", "HEAD")
			if rerr != nil {
				return rerr
			}
			res.CommitSHA = strings.TrimSpace(sha)
			return nil
		})
	}); err != nil {
		return res, err
	}

	if res.HandoffRequired {
		return res, nil
	}

	var outputs []string
	switch s.cfg.Policy {
	case "local_commit":
		return res, nil
	case "pr_review":
		if len(s.cfg.PRCommand) > 0 {
			out, err := runDirectCommand(ctx, req.WorktreePath, s.cfg.PRCommand)
			if err != nil {
				return res, fmt.Errorf("ship: pr_command failed: %w", err)
			}
			if trimmed := strings.TrimSpace(out); trimmed != "" {
				outputs = append(outputs, trimmed)
			}
		}
	case "auto_merge":
		if len(s.cfg.MergeCommand) > 0 {
			out, err := runDirectCommand(ctx, req.WorktreePath, s.cfg.MergeCommand)
			if err != nil {
				return res, fmt.Errorf("ship: merge_command failed: %w", err)
			}
			if trimmed := strings.TrimSpace(out); trimmed != "" {
				outputs = append(outputs, trimmed)
			}
		}
		if len(s.cfg.PostShipHook) > 0 {
			out, err := runDirectCommand(ctx, req.WorktreePath, s.cfg.PostShipHook)
			if err != nil {
				return res, fmt.Errorf("ship: post_ship_hook failed: %w", err)
			}
			if trimmed := strings.TrimSpace(out); trimmed != "" {
				outputs = append(outputs, trimmed)
			}
		}
	}
	res.Output = strings.Join(outputs, "\n")
	return res, nil
}

// PromotedWorktreeResult reports the created worktree, branch, imported regular files,
// and symlinks/non-regular entries skipped safely via os.Lstat.
type PromotedWorktreeResult struct {
	WorktreePath    string
	Branch          string
	ImportedFiles   []string
	SkippedSymlinks []string
}

// PreparePromotedWorktree creates branch ace/<sessionID> worktree under WithRepoRefLock
// and copies regular files from scratchDir into <worktree>/.ace-scratch-imported/ using
// os.Lstat so symlinks and non-regular files are never followed or copied.
func PreparePromotedWorktree(
	ctx context.Context,
	repoRoot, worktreesRoot, projectID, sessionID, scratchDir string,
) (PromotedWorktreeResult, error) {
	if strings.TrimSpace(repoRoot) == "" || strings.TrimSpace(worktreesRoot) == "" ||
		strings.TrimSpace(projectID) == "" || strings.TrimSpace(sessionID) == "" {
		return PromotedWorktreeResult{}, errors.New("ship: repoRoot, worktreesRoot, projectID, and sessionID are required")
	}
	safeProj := sanitizeRefSegment(projectID)
	safeSID := sanitizeRefSegment(sessionID)
	branch := "ace/" + safeSID
	worktreePath := filepath.Join(worktreesRoot, safeProj, safeSID)

	gitCommonDir, err := resolveGitCommonDir(ctx, repoRoot)
	if err != nil {
		return PromotedWorktreeResult{}, err
	}
	if err := os.MkdirAll(filepath.Dir(worktreePath), 0o700); err != nil {
		return PromotedWorktreeResult{}, fmt.Errorf("ship: mkdir worktree parent: %w", err)
	}
	if err := gitlock.WithRepoRefLock(ctx, gitCommonDir, func() error {
		_, aerr := runGit(ctx, repoRoot, nil, "worktree", "add", "-b", branch, worktreePath, "HEAD")
		return aerr
	}); err != nil {
		return PromotedWorktreeResult{}, err
	}

	res := PromotedWorktreeResult{
		WorktreePath:    worktreePath,
		Branch:          branch,
		ImportedFiles:   []string{},
		SkippedSymlinks: []string{},
	}

	if strings.TrimSpace(scratchDir) == "" {
		return res, nil
	}
	scratchInfo, lerr := os.Lstat(scratchDir)
	if errors.Is(lerr, os.ErrNotExist) {
		return res, nil
	}
	if lerr != nil {
		return PromotedWorktreeResult{}, fmt.Errorf("ship: lstat scratch dir: %w", lerr)
	}
	if scratchInfo.Mode()&os.ModeSymlink != 0 || !scratchInfo.IsDir() {
		res.SkippedSymlinks = append(res.SkippedSymlinks, ".")
		return res, nil
	}

	importRoot := filepath.Join(worktreePath, ScratchImportDirName)
	if irInfo, irErr := os.Lstat(importRoot); irErr == nil {
		if irInfo.Mode()&os.ModeSymlink != 0 || !irInfo.IsDir() {
			return PromotedWorktreeResult{}, fmt.Errorf("%w: %s already exists as symlink or non-directory", ErrUnsafePath, ScratchImportDirName)
		}
	} else if !errors.Is(irErr, os.ErrNotExist) {
		return PromotedWorktreeResult{}, fmt.Errorf("ship: lstat import root: %w", irErr)
	}
	absImportRoot, airErr := filepath.Abs(importRoot)
	if airErr != nil {
		return PromotedWorktreeResult{}, fmt.Errorf("ship: abs import root: %w", airErr)
	}
	walkErr := filepath.WalkDir(scratchDir, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if path == scratchDir {
			return nil
		}
		rel, rerr := filepath.Rel(scratchDir, path)
		if rerr != nil {
			return rerr
		}
		relSlash := filepath.ToSlash(rel)

		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("ship: lstat scratch entry %s: %w", relSlash, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			res.SkippedSymlinks = append(res.SkippedSymlinks, relSlash)
			return nil
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			res.SkippedSymlinks = append(res.SkippedSymlinks, relSlash)
			return nil
		}

		dst, derr := safeJoinWithin(absImportRoot, relSlash)
		if derr != nil {
			return derr
		}
		if verr := verifyNoSymlinkComponents(absImportRoot, relSlash); verr != nil {
			return verr
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return fmt.Errorf("ship: mkdir scratch import parent: %w", err)
		}
		if err := copyRegularFileNoFollow(path, dst, info.Mode().Perm()); err != nil {
			return err
		}
		res.ImportedFiles = append(res.ImportedFiles, relSlash)
		return nil
	})
	if walkErr != nil {
		return PromotedWorktreeResult{}, walkErr
	}
	sort.Strings(res.ImportedFiles)
	sort.Strings(res.SkippedSymlinks)
	return res, nil
}

func copyRegularFileNoFollow(src, dst string, mode fs.FileMode) (retErr error) {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("ship: open regular scratch file %s: %w", src, err)
	}
	defer func() {
		if cerr := in.Close(); cerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("ship: close scratch source %s: %w", src, cerr))
		}
	}()
	stat, err := in.Stat()
	if err != nil {
		return fmt.Errorf("ship: fstat scratch source %s: %w", src, err)
	}
	if !stat.Mode().IsRegular() {
		return fmt.Errorf("%w: %s is not a regular file", ErrUnsafePath, src)
	}

	cleanMode := mode & 0o755
	if cleanMode == 0 {
		cleanMode = 0o644
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, cleanMode)
	if err != nil {
		return fmt.Errorf("ship: create imported file %s: %w", dst, err)
	}
	closed := false
	defer func() {
		if !closed {
			if cerr := out.Close(); cerr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("ship: close imported file %s: %w", dst, cerr))
			}
		}
	}()
	if _, err := io.Copy(out, in); err != nil {
		return fmt.Errorf("ship: copy scratch file %s: %w", src, err)
	}
	if err := out.Sync(); err != nil {
		return fmt.Errorf("ship: sync imported file %s: %w", dst, err)
	}
	if err := out.Close(); err != nil {
		closed = true
		return fmt.Errorf("ship: close imported file %s: %w", dst, err)
	}
	closed = true
	return nil
}

func resolveGitCommonDir(ctx context.Context, dir string) (string, error) {
	out, err := runGit(ctx, dir, nil, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	common := strings.TrimSpace(out)
	if !filepath.IsAbs(common) {
		common = filepath.Join(dir, common)
	}
	return filepath.Clean(common), nil
}

func resolveHeadTreeSHA(ctx context.Context, dir string) (string, error) {
	out, err := runGit(ctx, dir, nil, "rev-parse", "--verify", "HEAD^{tree}")
	if err != nil {
		// Unborn repository (no commits yet) maps to the canonical empty tree.
		return EmptyTreeSHA, nil
	}
	return strings.TrimSpace(out), nil
}

func listUntrackedFiles(ctx context.Context, worktreePath string) ([]string, error) {
	out, err := runGit(ctx, worktreePath, nil, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	files := splitNUL(out)
	sort.Strings(files)
	return files, nil
}

func listTreePaths(ctx context.Context, worktreePath, treeSHA string) ([]string, error) {
	if treeSHA == "" || treeSHA == EmptyTreeSHA {
		return nil, nil
	}
	out, err := runGit(ctx, worktreePath, nil, "ls-tree", "-r", "-z", "--name-only", treeSHA)
	if err != nil {
		return nil, err
	}
	files := splitNUL(out)
	sort.Strings(files)
	return files, nil
}

func diffTreeNames(ctx context.Context, worktreePath, preTree, postTree string) ([]string, error) {
	if preTree == "" {
		preTree = EmptyTreeSHA
	}
	if postTree == "" {
		postTree = EmptyTreeSHA
	}
	if preTree == postTree {
		return []string{}, nil
	}
	out, err := runGit(ctx, worktreePath, nil, "diff-tree", "-r", "-z", "--no-commit-id", "--name-only", preTree, postTree)
	if err != nil {
		return nil, err
	}
	files := splitNUL(out)
	sort.Strings(files)
	return files, nil
}

func detectSubmodules(ctx context.Context, worktreePath string) (map[string]bool, error) {
	subs := make(map[string]bool)
	out, err := runGit(ctx, worktreePath, nil, "ls-files", "-z", "--stage")
	if err != nil {
		return nil, err
	}
	for _, entry := range splitNUL(out) {
		if strings.HasPrefix(entry, "160000 ") {
			_, path, ok := strings.Cut(entry, "\t")
			if ok && path != "" {
				subs[filepath.ToSlash(path)] = true
			}
		}
	}
	return subs, nil
}

func isSkippedDirName(name string) bool {
	switch name {
	case "node_modules", "target", "build", ".gradle":
		return true
	default:
		return false
	}
}

func isSkippedFile(relSlash, baseName string, mode fs.FileMode) bool {
	for _, seg := range strings.Split(relSlash, "/") {
		if isSkippedDirName(seg) {
			return true
		}
	}
	if strings.HasSuffix(baseName, ".apk") || strings.HasSuffix(baseName, ".img") {
		return true
	}
	if baseName == "result" && mode&os.ModeSymlink != 0 {
		return true
	}
	return false
}

func shouldSkipWorkingPath(worktreePath, relSlash string, submodules map[string]bool) (bool, error) {
	if submodules[relSlash] {
		return true, nil
	}
	for sub := range submodules {
		if strings.HasPrefix(relSlash, sub+"/") {
			return true, nil
		}
	}
	full := filepath.Join(worktreePath, filepath.FromSlash(relSlash))
	info, err := os.Lstat(full)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("ship: lstat %s: %w", relSlash, err)
	}
	if isSkippedFile(relSlash, filepath.Base(relSlash), info.Mode()) {
		return true, nil
	}
	if info.IsDir() {
		return true, nil
	}
	if info.Mode().IsRegular() && info.Size() > MaxCheckpointFileBytes {
		return true, nil
	}
	return false, nil
}

func runGit(ctx context.Context, dir string, extraEnv []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w: git %s: %v: %s", ErrGitCommandFailed, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func runDirectCommand(ctx context.Context, dir string, argv []string) (string, error) {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return "", errors.New("ship: empty command argv")
	}
	runCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	cmd.WaitDelay = 500 * time.Millisecond
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func safeJoinWithin(root, relSlash string) (string, error) {
	cleanRel := filepath.Clean(filepath.FromSlash(relSlash))
	if filepath.IsAbs(cleanRel) || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %q", ErrUnsafePath, relSlash)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("ship: abs root: %w", err)
	}
	joined := filepath.Join(absRoot, cleanRel)
	relCheck, err := filepath.Rel(absRoot, joined)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %q", ErrUnsafePath, relSlash)
	}
	return joined, nil
}

// verifyNoSymlinkComponents checks os.Lstat on every prefix directory strictly inside
// absRoot down to filepath.Dir(target) so neither os.Remove nor os.MkdirAll ever traverses
// a symlinked intermediate directory outside absRoot.
func verifyNoSymlinkComponents(absRoot, relSlash string) error {
	target, err := safeJoinWithin(absRoot, relSlash)
	if err != nil {
		return err
	}
	cleanRoot := filepath.Clean(absRoot)
	parent := filepath.Dir(target)
	if parent == cleanRoot {
		return nil
	}
	relParent, err := filepath.Rel(cleanRoot, parent)
	if err != nil {
		return fmt.Errorf("%w: %q", ErrUnsafePath, relSlash)
	}
	if relParent == "." {
		return nil
	}
	cur := cleanRoot
	for _, seg := range strings.Split(filepath.ToSlash(relParent), "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return fmt.Errorf("%w: %q", ErrUnsafePath, relSlash)
		}
		cur = filepath.Join(cur, seg)
		info, lerr := os.Lstat(cur)
		if errors.Is(lerr, os.ErrNotExist) {
			return nil
		}
		if lerr != nil {
			return fmt.Errorf("ship: lstat path component %s: %w", cur, lerr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink directory component %s", ErrUnsafePath, cur)
		}
		if !info.IsDir() {
			return fmt.Errorf("%w: non-directory component %s", ErrUnsafePath, cur)
		}
	}
	return nil
}

func isPathInSkippedSet(relSlash string, skippedSet map[string]bool) bool {
	if skippedSet[relSlash] {
		return true
	}
	for sp := range skippedSet {
		if strings.HasSuffix(sp, "/") && strings.HasPrefix(relSlash, sp) {
			return true
		}
	}
	return false
}

func pruneEmptyParents(stopDir, dir string) {
	absStop := filepath.Clean(stopDir)
	cur := filepath.Clean(dir)
	for cur != absStop && strings.HasPrefix(cur, absStop+string(filepath.Separator)) {
		entries, err := os.ReadDir(cur)
		if err != nil || len(entries) != 0 {
			return
		}
		if err := os.Remove(cur); err != nil {
			return
		}
		cur = filepath.Dir(cur)
	}
}

func sanitizeRefSegment(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" || out == "." || out == ".." {
		return "default"
	}
	return out
}

func splitNUL(s string) []string {
	if s == "" {
		return nil
	}
	raw := strings.Split(s, "\x00")
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		if r != "" {
			out = append(out, filepath.ToSlash(r))
		}
	}
	return out
}

func stringSet(items []string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, it := range items {
		m[it] = true
	}
	return m
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func nonNilSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
