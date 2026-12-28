package ship

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/gitlock"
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
	cp, agentFiles, skippedPaths, res, err := m.buildRewindPreview(ctx, req)
	if err != nil {
		return RewindResult{}, err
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
	case RewindCodeOnly:
		return m.rewindCodeOnly(ctx, req, cp, agentFiles, skippedPaths, res)
	case RewindBoth:
		return m.rewindBoth(ctx, req, cp, agentFiles, skippedPaths, res)
	}
	return res, nil
}

func (m *CheckpointManager) buildRewindPreview(ctx context.Context, req RewindRequest) (CheckpointInfo, []string, []string, RewindResult, error) {
	cp, err := m.loadCheckpoint(ctx, req.SessionID, req.TurnSeq)
	if err != nil {
		return CheckpointInfo{}, nil, nil, RewindResult{}, err
	}
	// Aggregate agent-created untracked files and skipped paths for turns >= req.TurnSeq
	// so rewinding across multiple turns cleans up every agent-created file without touching
	// pre-existing .env or any skipped artifacts.
	agentFiles, err := m.loadAgentCreatedUntrackedFrom(ctx, req.SessionID, req.TurnSeq)
	if err != nil {
		return CheckpointInfo{}, nil, nil, RewindResult{}, err
	}
	skippedPaths, err := m.loadSkippedPathsFrom(ctx, req.SessionID, req.TurnSeq)
	if err != nil {
		return CheckpointInfo{}, nil, nil, RewindResult{}, err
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
	return cp, agentFiles, skippedPaths, res, nil
}

func (m *CheckpointManager) rewindCodeOnly(
	ctx context.Context,
	req RewindRequest,
	cp CheckpointInfo,
	agentFiles, skippedPaths []string,
	res RewindResult,
) (RewindResult, error) {
	if !isProjectless(req.PrimaryProjectID) {
		if cp.PreTreeSHA == nil || strings.TrimSpace(*cp.PreTreeSHA) == "" {
			return RewindResult{}, fmt.Errorf("%w: checkpoint turn %d has no git tree snapshot", ErrCheckpointNotFound, req.TurnSeq)
		}
		deleted, rerr := m.restoreTree(ctx, req.WorktreePath, strings.TrimSpace(*cp.PreTreeSHA), agentFiles, skippedPaths)
		if rerr != nil {
			return RewindResult{}, rerr
		}
		res.DeletedFiles = deleted
	}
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

func (m *CheckpointManager) rewindBoth(
	ctx context.Context,
	req RewindRequest,
	cp CheckpointInfo,
	agentFiles, skippedPaths []string,
	res RewindResult,
) (RewindResult, error) {
	if !isProjectless(req.PrimaryProjectID) {
		if cp.PreTreeSHA == nil || strings.TrimSpace(*cp.PreTreeSHA) == "" {
			return RewindResult{}, fmt.Errorf("%w: checkpoint turn %d has no git tree snapshot", ErrCheckpointNotFound, req.TurnSeq)
		}
		deleted, rerr := m.restoreTree(ctx, req.WorktreePath, strings.TrimSpace(*cp.PreTreeSHA), agentFiles, skippedPaths)
		if rerr != nil {
			return RewindResult{}, rerr
		}
		res.DeletedFiles = deleted
	}
	// RewindBoth: kill active ACP worker PGID, delete superseded refs, DB checkpoints,
	// and abandoned turn events for turn_seq >= req.TurnSeq, and replay Stage 1 history for turns 1..N-1.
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
	if err := m.deleteAbandonedTurns(ctx, req.SessionID, req.TurnSeq); err != nil {
		return RewindResult{}, err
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

func (m *CheckpointManager) deleteAbandonedTurns(ctx context.Context, sessionID string, fromTurn int) (retErr error) {
	tx, err := m.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("ship: begin rewind both tx: %w", err)
	}
	defer func() {
		if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
			retErr = errors.Join(retErr, fmt.Errorf("ship: rollback rewind both tx: %w", rerr))
		}
	}()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM checkpoints WHERE session_id = ? AND turn_seq >= ?;`,
		sessionID, fromTurn,
	); err != nil {
		return fmt.Errorf("ship: delete abandoned checkpoints: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM events WHERE session_id = ? AND turn_seq >= ?;`,
		sessionID, fromTurn,
	); err != nil {
		return fmt.Errorf("ship: delete abandoned events: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("ship: commit rewind both tx: %w", err)
	}
	return nil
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

func (m *CheckpointManager) persistCheckpoint(ctx context.Context, info CheckpointInfo, verificationStatus string) error {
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
	return m.store.UpsertTurnCheckpoint(ctx, db.CheckpointRecord{
		SessionID:                 info.SessionID,
		TurnSeq:                   info.TurnSeq,
		UserPromptRaw:             info.UserPromptRaw,
		PreTreeSHA:                info.PreTreeSHA,
		PostTreeSHA:               info.PostTreeSHA,
		AgentCreatedUntrackedJSON: string(agentJSON),
		SkippedPathsJSON:          string(skippedJSON),
		ChangedFilesText:          strings.Join(info.ChangedFiles, " "),
		VerificationStatus:        verificationStatus,
		CreatedAt:                 info.CreatedAt,
	})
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
