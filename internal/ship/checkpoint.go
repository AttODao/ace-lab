// Package ship implements shadow-index git checkpoints (ACE_SHADOW_INDEX + refs/ace/cp/),
// repo-ref-locked GC, 3-mode Rewind with preview, ShipPolicy adapters (including NoopShipper
// for Projectless sessions), and symlink-safe promoted worktree scratch imports.
package ship

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/gitlock"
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
	// Delta is the immutable post-turn worktree delta snapshot captured under the
	// same worktree lock as the shadow tree (nil for projectless sessions).
	Delta *WorktreeDeltaSnapshot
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

func resolvePreSnapshotBaseline(pre *PreTurnSnapshot, priorAgentSet map[string]bool) (preUntracked map[string]bool, preTreeSHA string, preTreePtr *string) {
	if pre == nil {
		return map[string]bool{}, "", nil
	}
	preUntracked = make(map[string]bool, len(pre.PreUntracked))
	for _, p := range pre.PreUntracked {
		if !priorAgentSet[p] {
			preUntracked[p] = true
		}
	}
	if pre.PreTreeSHA != nil {
		preTreeSHA = *pre.PreTreeSHA
		p := preTreeSHA
		preTreePtr = &p
	}
	return preUntracked, preTreeSHA, preTreePtr
}

func (m *CheckpointManager) captureWorktreeTreesLocked(
	ctx context.Context,
	req CaptureCheckpointRequest,
	priorAgent []string,
	priorAgentSet map[string]bool,
	preUntracked map[string]bool,
	preTreeSHA string,
	info *CheckpointInfo,
) (postTreeSHA string, gitCommonDir string, err error) {
	gitCommonDir, err = resolveGitCommonDir(ctx, req.WorktreePath)
	if err != nil {
		return "", "", err
	}
	submodules, err := detectSubmodules(ctx, req.WorktreePath)
	if err != nil {
		return "", "", err
	}
	postUntracked, err := listUntrackedFiles(ctx, req.WorktreePath)
	if err != nil {
		return "", "", err
	}

	// When PreSnapshot is nil, treat all non-session-owned untracked files as
	// pre-existing so files like .env are never claimed or deleted on rewind.
	if req.PreSnapshot == nil {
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
			return "", "", reasonErr
		}
		if skip {
			addSkipped(p)
			continue
		}
		agentCreated = append(agentCreated, p)
	}
	sort.Strings(agentCreated)

	includePrior, err := existingNonSkippedPaths(req.WorktreePath, priorAgent, submodules)
	if err != nil {
		return "", "", err
	}
	includeSet := stringSet(agentCreated)
	for _, p := range includePrior {
		includeSet[p] = true
	}

	postTreeSHA, treeSkipped, err := m.writeShadowTree(ctx, req.WorktreePath, preUntracked, sortedKeys(includeSet))
	if err != nil {
		return "", "", err
	}
	for _, sp := range treeSkipped {
		addSkipped(sp)
	}
	sort.Strings(skipped)

	if preTreeSHA == "" {
		headTree, herr := resolveHeadTreeSHA(ctx, req.WorktreePath)
		if herr != nil {
			return "", "", herr
		}
		preTreeSHA = headTree
		p := preTreeSHA
		info.PreTreeSHA = &p
	}

	changed, err := diffTreeNames(ctx, req.WorktreePath, preTreeSHA, postTreeSHA)
	if err != nil {
		return "", "", err
	}
	// Capture the shared post-turn delta snapshot under the worktree lock already held by
	// the caller so downstream consumers never re-walk or re-diff the worktree.
	delta, err := captureWorktreeDeltaSnapshotLocked(ctx, req.WorktreePath, preTreeSHA, postTreeSHA)
	if err != nil {
		return "", "", err
	}
	info.PostTreeSHA = &postTreeSHA
	info.AgentCreatedUntracked = agentCreated
	info.SkippedPaths = skipped
	info.ChangedFiles = changed
	info.Delta = delta
	return postTreeSHA, gitCommonDir, nil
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
	preUntracked, preTreeSHA, preTreePtr := resolvePreSnapshotBaseline(req.PreSnapshot, priorAgentSet)
	info.PreTreeSHA = preTreePtr

	var postTreeSHA string
	var gitCommonDir string
	err = gitlock.WithWorktreeLock(ctx, req.WorktreePath, func() error {
		var cerr error
		postTreeSHA, gitCommonDir, cerr = m.captureWorktreeTreesLocked(ctx, req, priorAgent, priorAgentSet, preUntracked, preTreeSHA, &info)
		return cerr
	})
	if err != nil {
		return CheckpointInfo{}, err
	}

	safeSID := sanitizeRefSegment(req.SessionID)
	refName := CheckpointRefName(req.SessionID, req.TurnSeq)
	info.RefName = refName

	if err := gitlock.WithRepoRefLock(ctx, gitCommonDir, func() error {
		if _, err := runGit(ctx, req.WorktreePath, nil, "update-ref", refName, postTreeSHA); err != nil {
			return err
		}
		if req.RunGC {
			pruned, gerr := m.gcSessionRefsLocked(ctx, req.WorktreePath, req.SessionID, safeSID, nowUnix, 0)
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
	return m.GCRefsWithRetention(ctx, worktreePath, sessionID, 0)
}

// GCRefsWithRetention acquires ace-refs.lock and prunes refs/ace/cp/<session_id>/* exceeding maxTurns
// or older than retentionSec (falling back to m.retentionDays*86400 when retentionSec <= 0).
func (m *CheckpointManager) GCRefsWithRetention(ctx context.Context, worktreePath, sessionID string, retentionSec int64) ([]string, error) {
	gitCommonDir, err := resolveGitCommonDir(ctx, worktreePath)
	if err != nil {
		return nil, err
	}
	safeSID := sanitizeRefSegment(sessionID)
	var pruned []string
	err = gitlock.WithRepoRefLock(ctx, gitCommonDir, func() error {
		var gerr error
		pruned, gerr = m.gcSessionRefsLocked(ctx, worktreePath, sessionID, safeSID, m.clock.Now().Unix(), retentionSec)
		return gerr
	})
	return pruned, err
}

// DeleteSessionRefs acquires ace-refs.lock on the repository of worktreePath,
// deletes all git refs under refs/ace/cp/<sanitized_session_id>/, and returns
// the sorted list of deleted ref names. If worktreePath does not exist or is
// not a git repository, it returns nil, nil cleanly.
func (m *CheckpointManager) DeleteSessionRefs(ctx context.Context, worktreePath, sessionID string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(worktreePath) == "" || strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	info, statErr := os.Stat(worktreePath)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("ship: stat worktree %s: %w", worktreePath, statErr)
	}
	if !info.IsDir() {
		return nil, nil
	}
	gitCommonDir, err := resolveGitCommonDir(ctx, worktreePath)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, os.ErrNotExist) || strings.Contains(strings.ToLower(err.Error()), "not a git repository") {
			return nil, nil
		}
		return nil, err
	}

	safeSID := sanitizeRefSegment(sessionID)
	prefix := CheckpointRefPrefix + safeSID + "/"
	var deleted []string
	err = gitlock.WithRepoRefLock(ctx, gitCommonDir, func() error {
		out, ferr := runGit(ctx, worktreePath, nil, "for-each-ref", "--format=%(refname)", prefix)
		if ferr != nil {
			return ferr
		}
		var refs []string
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || !strings.HasPrefix(line, prefix) {
				continue
			}
			refs = append(refs, line)
		}
		sort.Strings(refs)
		for _, refName := range refs {
			if _, derr := runGit(ctx, worktreePath, nil, "update-ref", "-d", refName); derr != nil {
				return derr
			}
			deleted = append(deleted, refName)
		}
		sort.Strings(deleted)
		return nil
	})
	return deleted, err
}

// CheckpointRefName returns the canonical git ref name under refs/ace/cp/ for
// (sessionID, turnSeq) using the same session-segment sanitization as CaptureCheckpoint.
func CheckpointRefName(sessionID string, turnSeq int) string {
	return fmt.Sprintf("%s%s/%d", CheckpointRefPrefix, sanitizeRefSegment(sessionID), turnSeq)
}

// GCOrphanRefs enumerates every ref under refs/ace/cp/ in the repository owning
// worktreePath under ace-refs.lock and deletes orphaned refs absent from activeRefs
// whose commit age (now - committerdate:unix) is >= retentionSec.
//
// Fail-closed timestamp invariant: any ref whose %(committerdate:unix) is empty,
// non-numeric, or <= 0 (for example a non-commit object such as a shadow tree or a ref
// with a missing committer date) is strictly skipped and never treated as epoch 0.
func (m *CheckpointManager) GCOrphanRefs(ctx context.Context, worktreePath string, activeRefs map[string]struct{}, retentionSec int64) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(worktreePath) == "" {
		return nil, nil
	}
	info, statErr := os.Stat(worktreePath)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("ship: stat worktree %s: %w", worktreePath, statErr)
	}
	if !info.IsDir() {
		return nil, nil
	}
	gitCommonDir, err := resolveGitCommonDir(ctx, worktreePath)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, os.ErrNotExist) || strings.Contains(strings.ToLower(err.Error()), "not a git repository") {
			return nil, nil
		}
		return nil, err
	}

	effectiveRetentionSec := retentionSec
	if effectiveRetentionSec <= 0 && m.retentionDays > 0 {
		effectiveRetentionSec = int64(m.retentionDays) * 86400
	}
	if effectiveRetentionSec <= 0 {
		return nil, nil
	}

	normalizedActive := make(map[string]struct{}, len(activeRefs))
	for rawRef := range activeRefs {
		ref := strings.TrimSpace(rawRef)
		if ref == "" {
			continue
		}
		normalizedActive[ref] = struct{}{}
		if rest, ok := strings.CutPrefix(ref, CheckpointRefPrefix); ok {
			if idx := strings.LastIndex(rest, "/"); idx > 0 && idx < len(rest)-1 {
				sid := rest[:idx]
				turnStr := rest[idx+1:]
				normalizedActive[CheckpointRefPrefix+sanitizeRefSegment(sid)+"/"+turnStr] = struct{}{}
			}
		}
	}

	nowUnix := m.clock.Now().Unix()
	var deleted []string
	err = gitlock.WithRepoRefLock(ctx, gitCommonDir, func() error {
		out, ferr := runGit(ctx, worktreePath, nil, "for-each-ref", "--format=%(refname) %(committerdate:unix)", CheckpointRefPrefix)
		if ferr != nil {
			return ferr
		}
		var toDelete []string
		for _, line := range strings.Split(out, "\n") {
			rawLine := strings.TrimRight(line, "\r")
			if strings.TrimSpace(rawLine) == "" {
				continue
			}
			refName, tsRaw, _ := strings.Cut(rawLine, " ")
			refName = strings.TrimSpace(refName)
			if refName == "" || !strings.HasPrefix(refName, CheckpointRefPrefix) {
				continue
			}
			if _, active := normalizedActive[refName]; active {
				continue
			}
			tsStr := strings.TrimSpace(tsRaw)
			if tsStr == "" {
				// Fail-closed: non-commit objects or refs missing a committer date must
				// never be treated as epoch 0.
				continue
			}
			commitUnix, convErr := strconv.ParseInt(tsStr, 10, 64)
			if convErr != nil || commitUnix <= 0 {
				continue
			}
			if nowUnix-commitUnix < effectiveRetentionSec {
				continue
			}
			toDelete = append(toDelete, refName)
		}
		sort.Strings(toDelete)
		for _, refName := range toDelete {
			if _, derr := runGit(ctx, worktreePath, nil, "update-ref", "-d", refName); derr != nil {
				return derr
			}
			deleted = append(deleted, refName)
		}
		sort.Strings(deleted)
		return nil
	})
	return deleted, err
}

func (m *CheckpointManager) gcSessionRefsLocked(ctx context.Context, worktreePath, sessionID, safeSID string, nowUnix, retentionSec int64) ([]string, error) {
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

	effectiveRetentionSec := retentionSec
	if effectiveRetentionSec <= 0 && m.retentionDays > 0 {
		effectiveRetentionSec = int64(m.retentionDays) * 86400
	}
	retentionCutoff := nowUnix - effectiveRetentionSec
	var pruned []string
	for idx, entry := range entries {
		overCount := m.maxTurns > 0 && idx >= m.maxTurns
		overAge := false
		if ts, ok := createdByTurn[entry.turn]; ok && effectiveRetentionSec > 0 {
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
