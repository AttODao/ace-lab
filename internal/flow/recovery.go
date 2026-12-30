package flow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/gitlock"
)

// RecoverInterruptedRuns reconciles orphaned status='running' flow_nodes and flow_runs
// left behind by a daemon crash/restart (skipping runs actively executing in this process).
func (e *FlowEngine) RecoverInterruptedRuns(ctx context.Context) (recoveredRuns int, recoveredNodes int, retErr error) {
	e.mu.Lock()
	activeSet := make(map[string]bool, len(e.activeRuns))
	for id := range e.activeRuns {
		activeSet[id] = true
	}
	e.mu.Unlock()

	nowUnix := e.clock.Now().Unix()
	tx, err := e.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("flow: begin RecoverInterruptedRuns tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				retErr = errors.Join(retErr, fmt.Errorf("flow: rollback recover tx: %w", rerr))
			}
		}
	}()

	nrows, err := tx.QueryContext(ctx, `SELECT id, run_id FROM flow_nodes WHERE status = 'running';`)
	if err != nil {
		return 0, 0, fmt.Errorf("flow: query running flow_nodes: %w", err)
	}
	type nodeRef struct{ id, runID string }
	var orphanNodes []nodeRef
	for nrows.Next() {
		var nr nodeRef
		if serr := nrows.Scan(&nr.id, &nr.runID); serr != nil {
			cerr := nrows.Close()
			return 0, 0, errors.Join(serr, cerr)
		}
		if !activeSet[nr.runID] {
			orphanNodes = append(orphanNodes, nr)
		}
	}
	if rerr := nrows.Err(); rerr != nil {
		cerr := nrows.Close()
		return 0, 0, errors.Join(rerr, cerr)
	}
	if cerr := nrows.Close(); cerr != nil {
		return 0, 0, cerr
	}

	rrows, err := tx.QueryContext(ctx, `SELECT id FROM flow_runs WHERE status = 'running';`)
	if err != nil {
		return 0, 0, fmt.Errorf("flow: query running flow_runs: %w", err)
	}
	var orphanRuns []string
	for rrows.Next() {
		var id string
		if serr := rrows.Scan(&id); serr != nil {
			cerr := rrows.Close()
			return 0, 0, errors.Join(serr, cerr)
		}
		if !activeSet[id] {
			orphanRuns = append(orphanRuns, id)
		}
	}
	if rerr := rrows.Err(); rerr != nil {
		cerr := rrows.Close()
		return 0, 0, errors.Join(rerr, cerr)
	}
	if cerr := rrows.Close(); cerr != nil {
		return 0, 0, cerr
	}

	for _, nr := range orphanNodes {
		res, uerr := tx.ExecContext(ctx, `
			UPDATE flow_nodes
			SET status = 'infra_error', resolution_state = ?, error_summary = 'interrupted by daemon restart', updated_at = ?
			WHERE id = ? AND run_id = ? AND status = 'running';`,
			ResolutionUnresolved, nowUnix, nr.id, nr.runID,
		)
		if uerr != nil {
			return 0, 0, fmt.Errorf("flow: recover node %s: %w", nr.id, uerr)
		}
		n, aerr := res.RowsAffected()
		if aerr != nil {
			return 0, 0, aerr
		}
		recoveredNodes += int(n)
	}
	for _, rid := range orphanRuns {
		res, uerr := tx.ExecContext(ctx, `
			UPDATE flow_runs SET status = 'failed', finished_at = ?
			WHERE id = ? AND status = 'running';`,
			nowUnix, rid,
		)
		if uerr != nil {
			return 0, 0, fmt.Errorf("flow: recover run %s: %w", rid, uerr)
		}
		n, aerr := res.RowsAffected()
		if aerr != nil {
			return 0, 0, aerr
		}
		recoveredRuns += int(n)
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("flow: commit RecoverInterruptedRuns tx: %w", err)
	}
	committed = true
	return recoveredRuns, recoveredNodes, nil
}

// SweepExpiredNodes transitions unresolved failed/infra_error/skipped nodes whose age
// (clock.Now().Unix() - updated_at) >= AutoDismissAfterSec to "auto_dismissed" and resolves matching
// outbox_notifications and NotificationSinks.
func (e *FlowEngine) SweepExpiredNodes(ctx context.Context) ([]string, error) {
	return e.SweepExpiredNodesWithTTL(ctx, AutoDismissAfterSec)
}

// SweepExpiredNodesWithTTL transitions unresolved failed/infra_error/skipped nodes whose age
// (clock.Now().Unix() - updated_at) >= autoDismissSec to "auto_dismissed" (preserving updated_at
// so sibling nodes share consistent retention expiry), resolves matching outbox_notifications and
// NotificationSinks, and publishes flow_progress events for affected runs. Values <= 0 fall back
// to AutoDismissAfterSec.
func (e *FlowEngine) SweepExpiredNodesWithTTL(ctx context.Context, autoDismissSec int64) ([]string, error) {
	if autoDismissSec <= 0 {
		autoDismissSec = AutoDismissAfterSec
	}
	nowUnix := e.clock.Now().Unix()
	cutoff := nowUnix - autoDismissSec
	rows, err := e.store.Reader().QueryContext(ctx, `
		SELECT id, run_id FROM flow_nodes
		WHERE resolution_state = ? AND status IN ('failed', 'infra_error', 'skipped')
		  AND updated_at <= ?
		ORDER BY id ASC;`,
		ResolutionUnresolved, cutoff,
	)
	if err != nil {
		return nil, fmt.Errorf("flow: query expired unresolved nodes: %w", err)
	}
	type sweepCandidate struct {
		id    string
		runID string
	}
	var candidates []sweepCandidate
	for rows.Next() {
		var c sweepCandidate
		if serr := rows.Scan(&c.id, &c.runID); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("flow: scan expired node id: %w", serr), cerr)
		}
		candidates = append(candidates, c)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("flow: iterate expired node ids: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("flow: close expired node rows: %w", cerr)
	}

	var swept []string
	affectedRuns := make(map[string]bool)
	for _, c := range candidates {
		res, uerr := e.store.Writer().ExecContext(ctx, `
			UPDATE flow_nodes SET resolution_state = ?
			WHERE id = ? AND run_id = ? AND resolution_state = ? AND status IN ('failed', 'infra_error', 'skipped') AND updated_at <= ?;`,
			ResolutionAutoDismissed, c.id, c.runID, ResolutionUnresolved, cutoff,
		)
		if uerr != nil {
			return swept, fmt.Errorf("flow: auto-dismiss node %s: %w", c.id, uerr)
		}
		n, aerr := res.RowsAffected()
		if aerr != nil {
			return swept, fmt.Errorf("flow: auto-dismiss rows affected %s: %w", c.id, aerr)
		}
		if n != 1 {
			continue
		}
		if rerr := e.resolveNodeOutbox(ctx, c.id, nowUnix); rerr != nil {
			return swept, rerr
		}
		swept = append(swept, c.id)
		affectedRuns[c.runID] = true
	}
	if len(affectedRuns) > 0 {
		rids := make([]string, 0, len(affectedRuns))
		for rid := range affectedRuns {
			rids = append(rids, rid)
		}
		sort.Strings(rids)
		for _, rid := range rids {
			e.publishFlowProgress(ctx, rid, fmt.Sprintf("flow %s auto-dismissed expired nodes", rid))
		}
	}
	return swept, nil
}

func (e *FlowEngine) autoDismissRunNodes(ctx context.Context, runID string, nowUnix int64) error {
	rows, err := e.store.Reader().QueryContext(ctx, `
		SELECT id FROM flow_nodes
		WHERE run_id = ? AND resolution_state = ? AND status IN ('failed', 'infra_error', 'skipped')
		ORDER BY id ASC;`,
		runID, ResolutionUnresolved,
	)
	if err != nil {
		return fmt.Errorf("flow: query run nodes to auto-dismiss: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if serr := rows.Scan(&id); serr != nil {
			cerr := rows.Close()
			return errors.Join(serr, cerr)
		}
		ids = append(ids, id)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return errors.Join(rerr, cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return cerr
	}
	for _, id := range ids {
		res, uerr := e.store.Writer().ExecContext(ctx, `
			UPDATE flow_nodes SET resolution_state = ?, updated_at = ?
			WHERE id = ? AND run_id = ? AND resolution_state = ?;`,
			ResolutionAutoDismissed, nowUnix, id, runID, ResolutionUnresolved,
		)
		if uerr != nil {
			return uerr
		}
		n, aerr := res.RowsAffected()
		if aerr != nil {
			return aerr
		}
		if n != 1 {
			continue
		}
		if rerr := e.resolveNodeOutbox(ctx, id, nowUnix); rerr != nil {
			return rerr
		}
	}
	return nil
}

// autoDismissPriorFailedRunNodes auto-dismisses unresolved failed/skipped nodes (and resolves their
// outbox notifications) of earlier failed runs that share runID's origin_session_id. It is called when
// a successor run in the same session completes, so a fixed-forward retry clears stale alerts.
func (e *FlowEngine) autoDismissPriorFailedRunNodes(ctx context.Context, runID string, nowUnix int64) error {
	var originSessionID sql.NullString
	var createdAt int64
	if err := e.store.Reader().QueryRowContext(ctx,
		`SELECT origin_session_id, created_at FROM flow_runs WHERE id = ?;`,
		runID,
	).Scan(&originSessionID, &createdAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("flow: read run %s for successor auto-dismiss: %w", runID, err)
	}
	if !originSessionID.Valid || strings.TrimSpace(originSessionID.String) == "" {
		return nil
	}
	rows, err := e.store.Reader().QueryContext(ctx, `
		SELECT id FROM flow_runs
		WHERE origin_session_id = ? AND id != ? AND status = 'failed' AND created_at <= ?
		ORDER BY created_at ASC, id ASC;`,
		originSessionID.String, runID, createdAt,
	)
	if err != nil {
		return fmt.Errorf("flow: query prior failed runs for session %s: %w", originSessionID.String, err)
	}
	var priorIDs []string
	for rows.Next() {
		var id string
		if serr := rows.Scan(&id); serr != nil {
			cerr := rows.Close()
			return errors.Join(fmt.Errorf("flow: scan prior failed run id: %w", serr), cerr)
		}
		priorIDs = append(priorIDs, id)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return errors.Join(fmt.Errorf("flow: iterate prior failed run ids: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return fmt.Errorf("flow: close prior failed run rows: %w", cerr)
	}
	for _, priorID := range priorIDs {
		if derr := e.autoDismissRunNodes(ctx, priorID, nowUnix); derr != nil {
			return derr
		}
	}
	return nil
}

// isRunActive reports whether runID is currently executing in this process.
func (e *FlowEngine) isRunActive(runID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, active := e.activeRuns[runID]
	return active
}

// AutoDismissSessionFailedNodes marks unresolved failed/infra_error/skipped nodes of
// failed flow runs originated by sessionID as "auto_dismissed", resolves their
// outbox_notifications, and publishes flow_progress for affected runs. Runs that are
// still active in this process are never touched, and updated_at is preserved so that
// retention expiry stays consistent with sibling nodes.
func (e *FlowEngine) AutoDismissSessionFailedNodes(ctx context.Context, sessionID string) ([]string, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, nil
	}

	e.mu.Lock()
	activeSet := make(map[string]bool, len(e.activeRuns))
	for id := range e.activeRuns {
		activeSet[id] = true
	}
	e.mu.Unlock()

	rows, err := e.store.Reader().QueryContext(ctx, `
		SELECT fn.id, fn.run_id
		FROM flow_nodes fn
		JOIN flow_runs fr ON fr.id = fn.run_id
		WHERE fr.origin_session_id = ?
		  AND fr.status = 'failed'
		  AND fn.resolution_state = ?
		  AND fn.status IN ('failed', 'infra_error', 'skipped')
		ORDER BY fn.id ASC;`,
		sessionID, ResolutionUnresolved,
	)
	if err != nil {
		return nil, fmt.Errorf("flow: query session unresolved nodes: %w", err)
	}
	type dismissCandidate struct {
		id    string
		runID string
	}
	var candidates []dismissCandidate
	for rows.Next() {
		var c dismissCandidate
		if serr := rows.Scan(&c.id, &c.runID); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("flow: scan session unresolved node: %w", serr), cerr)
		}
		candidates = append(candidates, c)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("flow: iterate session unresolved nodes: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("flow: close session unresolved node rows: %w", cerr)
	}

	nowUnix := e.clock.Now().Unix()
	var dismissed []string
	affectedRuns := make(map[string]bool)
	// Publish flow_progress for every run we touched even when an intermediate
	// UPDATE or outbox resolution returns an error, so the UI never keeps a stale
	// unresolved badge for already-dismissed nodes.
	defer func() {
		if len(affectedRuns) == 0 {
			return
		}
		rids := make([]string, 0, len(affectedRuns))
		for rid := range affectedRuns {
			rids = append(rids, rid)
		}
		sort.Strings(rids)
		for _, rid := range rids {
			e.publishFlowProgress(ctx, rid, fmt.Sprintf("flow %s auto-dismissed handled nodes", rid))
		}
	}()
	for _, c := range candidates {
		if activeSet[c.runID] || e.isRunActive(c.runID) {
			continue
		}
		res, uerr := e.store.Writer().ExecContext(ctx, `
			UPDATE flow_nodes SET resolution_state = ?
			WHERE id = ? AND run_id = ?
			  AND resolution_state = ?
			  AND status IN ('failed', 'infra_error', 'skipped')
			  AND EXISTS (SELECT 1 FROM flow_runs fr WHERE fr.id = flow_nodes.run_id AND fr.status = 'failed');`,
			ResolutionAutoDismissed, c.id, c.runID, ResolutionUnresolved,
		)
		if uerr != nil {
			return dismissed, fmt.Errorf("flow: auto-dismiss session node %s: %w", c.id, uerr)
		}
		n, aerr := res.RowsAffected()
		if aerr != nil {
			return dismissed, fmt.Errorf("flow: auto-dismiss session node rows affected %s: %w", c.id, aerr)
		}
		if n != 1 {
			continue
		}
		if rerr := e.resolveNodeOutbox(ctx, c.id, nowUnix); rerr != nil {
			return dismissed, rerr
		}
		dismissed = append(dismissed, c.id)
		affectedRuns[c.runID] = true
	}
	return dismissed, nil
}

// PurgeExpiredNodes deletes inactive flow_nodes whose age (clock.Now().Unix() - updated_at) >= FlowNodeRetentionSec
// (7 days) when neither the node nor its parent flow_run is running or active in-memory, prunes resulting 0-node
// ghost flow_runs, resolves outbox notifications, and removes orphaned managed git worktrees and branches.
func (e *FlowEngine) PurgeExpiredNodes(ctx context.Context) ([]string, error) {
	return e.PurgeExpiredNodesWithTTL(ctx, FlowNodeRetentionSec)
}

// PurgeExpiredNodesWithTTL deletes inactive flow_nodes whose age (clock.Now().Unix() - updated_at) >= retentionSec
// when neither the node is running nor its parent flow_run is queued/running or active in-memory, prunes resulting
// 0-node ghost flow_runs, resolves outbox notifications, removes orphaned managed git worktrees and branches, and
// publishes flow_progress events for affected/pruned runs. Values <= 0 fall back to FlowNodeRetentionSec.
func (e *FlowEngine) PurgeExpiredNodesWithTTL(ctx context.Context, retentionSec int64) (purged []string, retErr error) {
	if retentionSec <= 0 {
		retentionSec = FlowNodeRetentionSec
	}
	nowUnix := e.clock.Now().Unix()
	cutoff := nowUnix - retentionSec

	e.mu.Lock()
	activeSet := make(map[string]bool, len(e.activeRuns))
	for id := range e.activeRuns {
		activeSet[id] = true
	}
	e.mu.Unlock()

	tx, err := e.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("flow: begin PurgeExpiredNodes tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				retErr = errors.Join(retErr, fmt.Errorf("flow: rollback PurgeExpiredNodes tx: %w", rerr))
			}
		}
	}()

	rows, err := tx.QueryContext(ctx, `
		SELECT n.id, n.run_id, COALESCE(n.repo_path, ''), COALESCE(n.worktree_path, '')
		FROM flow_nodes n
		JOIN flow_runs r ON r.id = n.run_id
		WHERE n.updated_at <= ? AND n.status != 'running' AND r.status NOT IN ('queued', 'running')
		ORDER BY n.id ASC;`,
		cutoff,
	)
	if err != nil {
		return nil, fmt.Errorf("flow: query expired flow_nodes: %w", err)
	}
	type purgeCandidate struct {
		id                string
		runID             string
		repoPath          string
		worktreePath      string
		canRemoveWorktree bool
	}
	var candidates []purgeCandidate
	for rows.Next() {
		var c purgeCandidate
		if serr := rows.Scan(&c.id, &c.runID, &c.repoPath, &c.worktreePath); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("flow: scan expired flow_node: %w", serr), cerr)
		}
		if activeSet[c.runID] {
			continue
		}
		candidates = append(candidates, c)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("flow: iterate expired flow_nodes: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("flow: close expired flow_node rows: %w", cerr)
	}

	var deleted []purgeCandidate
	affectedRuns := make(map[string]bool)
	for _, c := range candidates {
		if _, uerr := tx.ExecContext(ctx, `
			UPDATE sessions
			SET flow_node_id = NULL
			WHERE flow_node_id = ?
			  AND (active_flow_run_id = ? OR active_flow_run_id IS NULL);`,
			c.id, c.runID,
		); uerr != nil {
			return nil, fmt.Errorf("flow: clear sessions.flow_node_id for %s: %w", c.id, uerr)
		}
		res, derr := tx.ExecContext(ctx, `
			DELETE FROM flow_nodes
			WHERE id = ? AND run_id = ? AND status != 'running' AND updated_at <= ?
			  AND EXISTS (SELECT 1 FROM flow_runs r WHERE r.id = flow_nodes.run_id AND r.status NOT IN ('queued', 'running'));`,
			c.id, c.runID, cutoff,
		)
		if derr != nil {
			return nil, fmt.Errorf("flow: delete expired flow_node %s: %w", c.id, derr)
		}
		n, aerr := res.RowsAffected()
		if aerr != nil {
			return nil, fmt.Errorf("flow: expired flow_node rows affected %s: %w", c.id, aerr)
		}
		if n != 1 {
			continue
		}
		deleted = append(deleted, c)
		affectedRuns[c.runID] = true
	}

	// Collect any pre-existing expired 0-node ghost flow_runs alongside affected runs.
	ghostSet := make(map[string]bool, len(affectedRuns))
	for rid := range affectedRuns {
		if !activeSet[rid] {
			ghostSet[rid] = true
		}
	}
	grows, err := tx.QueryContext(ctx, `
		SELECT r.id
		FROM flow_runs r
		WHERE r.status NOT IN ('queued', 'running')
		  AND COALESCE(r.finished_at, r.created_at) <= ?
		  AND NOT EXISTS (SELECT 1 FROM flow_nodes n WHERE n.run_id = r.id)
		ORDER BY r.id ASC;`,
		cutoff,
	)
	if err != nil {
		return nil, fmt.Errorf("flow: query ghost flow_runs: %w", err)
	}
	for grows.Next() {
		var rid string
		if serr := grows.Scan(&rid); serr != nil {
			cerr := grows.Close()
			return nil, errors.Join(fmt.Errorf("flow: scan ghost flow_run: %w", serr), cerr)
		}
		if !activeSet[rid] {
			ghostSet[rid] = true
		}
	}
	if rerr := grows.Err(); rerr != nil {
		cerr := grows.Close()
		return nil, errors.Join(fmt.Errorf("flow: iterate ghost flow_runs: %w", rerr), cerr)
	}
	if cerr := grows.Close(); cerr != nil {
		return nil, fmt.Errorf("flow: close ghost flow_run rows: %w", cerr)
	}

	ghostRuns := make([]string, 0, len(ghostSet))
	for rid := range ghostSet {
		ghostRuns = append(ghostRuns, rid)
	}
	sort.Strings(ghostRuns)
	var purgedGhosts []string
	for _, rid := range ghostRuns {
		var remaining int
		if qerr := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_nodes WHERE run_id = ?;`, rid).Scan(&remaining); qerr != nil {
			return nil, fmt.Errorf("flow: count remaining nodes for run %s: %w", rid, qerr)
		}
		if remaining > 0 {
			continue
		}
		var runStatus string
		if qerr := tx.QueryRowContext(ctx, `SELECT status FROM flow_runs WHERE id = ?;`, rid).Scan(&runStatus); qerr != nil {
			if errors.Is(qerr, sql.ErrNoRows) {
				continue
			}
			return nil, fmt.Errorf("flow: read status for ghost run %s: %w", rid, qerr)
		}
		if runStatus == "running" || runStatus == "queued" {
			continue
		}
		if _, uerr := tx.ExecContext(ctx, `UPDATE sessions SET active_flow_run_id = NULL WHERE active_flow_run_id = ?;`, rid); uerr != nil {
			return nil, fmt.Errorf("flow: clear sessions.active_flow_run_id for %s: %w", rid, uerr)
		}
		res, derr := tx.ExecContext(ctx, `
			DELETE FROM flow_runs
			WHERE id = ? AND status NOT IN ('queued', 'running')
			  AND NOT EXISTS (SELECT 1 FROM flow_nodes n WHERE n.run_id = flow_runs.id);`,
			rid,
		)
		if derr != nil {
			return nil, fmt.Errorf("flow: prune ghost flow_run %s: %w", rid, derr)
		}
		n, aerr := res.RowsAffected()
		if aerr != nil {
			return nil, fmt.Errorf("flow: ghost flow_run rows affected %s: %w", rid, aerr)
		}
		if n == 1 {
			purgedGhosts = append(purgedGhosts, rid)
		}
	}

	for i := range deleted {
		if strings.TrimSpace(deleted[i].worktreePath) == "" {
			continue
		}
		var refCount int
		if qerr := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_nodes WHERE worktree_path = ?;`, deleted[i].worktreePath).Scan(&refCount); qerr != nil {
			return nil, fmt.Errorf("flow: count surviving worktree refs for %s: %w", deleted[i].id, qerr)
		}
		deleted[i].canRemoveWorktree = (refCount == 0)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("flow: commit PurgeExpiredNodes tx: %w", err)
	}
	committed = true

	e.mu.Lock()
	for _, d := range deleted {
		delete(e.nodeMeta, nodeMetaKey(d.runID, d.id))
	}
	e.mu.Unlock()

	purged = make([]string, 0, len(deleted))
	removedWT := make(map[string]bool)
	var postErrs []error
	for _, d := range deleted {
		purged = append(purged, d.id)
		if rerr := e.resolveNodeOutbox(ctx, d.id, nowUnix); rerr != nil {
			postErrs = append(postErrs, rerr)
		}
		if d.canRemoveWorktree && strings.TrimSpace(d.worktreePath) != "" && strings.TrimSpace(e.worktreesRoot) != "" {
			if werr := e.removePurgedNodeWorktree(ctx, d.runID, d.id, d.repoPath, d.worktreePath, removedWT); werr != nil {
				postErrs = append(postErrs, werr)
			}
		}
	}
	if len(deleted) > 0 || len(purgedGhosts) > 0 {
		notifySet := make(map[string]bool, len(affectedRuns)+len(purgedGhosts))
		for rid := range affectedRuns {
			notifySet[rid] = true
		}
		for _, rid := range purgedGhosts {
			notifySet[rid] = true
		}
		notifyRuns := make([]string, 0, len(notifySet))
		for rid := range notifySet {
			notifyRuns = append(notifyRuns, rid)
		}
		sort.Strings(notifyRuns)
		for _, rid := range notifyRuns {
			e.publishFlowProgress(ctx, rid, fmt.Sprintf("flow %s purged expired nodes", rid))
		}
	}
	return purged, errors.Join(postErrs...)
}

func (e *FlowEngine) removePurgedNodeWorktree(
	ctx context.Context,
	runID, nodeID, repoPath, worktreePath string,
	removedWT map[string]bool,
) error {
	absRoot, err := filepath.Abs(e.worktreesRoot)
	if err != nil {
		return fmt.Errorf("flow: abs worktreesRoot: %w", err)
	}
	absRoot = filepath.Clean(absRoot)
	absWT, err := filepath.Abs(worktreePath)
	if err != nil {
		return fmt.Errorf("flow: abs worktree %s: %w", worktreePath, err)
	}
	absWT = filepath.Clean(absWT)
	if absWT == absRoot || !strings.HasPrefix(absWT, absRoot+string(filepath.Separator)) {
		return nil
	}
	var absRepo string
	if strings.TrimSpace(repoPath) != "" {
		ar, rerr := filepath.Abs(repoPath)
		if rerr != nil {
			return fmt.Errorf("flow: abs repoPath %s: %w", repoPath, rerr)
		}
		absRepo = filepath.Clean(ar)
		if absWT == absRepo {
			return nil
		}
	}

	// Refuse symlink escapes if the target exists on disk.
	if linfo, lerr := os.Lstat(absWT); lerr == nil {
		if linfo.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if realRoot, rrErr := filepath.EvalSymlinks(absRoot); rrErr == nil {
			realWT, rwErr := filepath.EvalSymlinks(absWT)
			if rwErr != nil {
				return fmt.Errorf("flow: resolve worktree symlink %s: %w", absWT, rwErr)
			}
			realRoot = filepath.Clean(realRoot)
			realWT = filepath.Clean(realWT)
			if realWT == realRoot || !strings.HasPrefix(realWT, realRoot+string(filepath.Separator)) {
				return nil
			}
			if absRepo != "" {
				if realRepo, rpErr := filepath.EvalSymlinks(absRepo); rpErr == nil && realWT == filepath.Clean(realRepo) {
					return nil
				}
			}
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return fmt.Errorf("flow: lstat worktree %s: %w", absWT, lerr)
	}

	if absRepo != "" {
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()

		revCmd := exec.CommandContext(cleanCtx, "git", "rev-parse", "--git-common-dir")
		revCmd.Dir = absRepo
		if out, rerr := revCmd.Output(); rerr == nil {
			common := strings.TrimSpace(string(out))
			if common != "" {
				if !filepath.IsAbs(common) {
					common = filepath.Join(absRepo, common)
				}
				branch := "ace/flow-" + runID + "-" + nodeID
				return gitlock.WithRepoRefLock(cleanCtx, filepath.Clean(common), func() error {
					var errs []error
					if !removedWT[absWT] {
						rmCmd := exec.CommandContext(cleanCtx, "git", "worktree", "remove", "--force", "--", absWT)
						rmCmd.Dir = absRepo
						if _, werr := rmCmd.CombinedOutput(); werr != nil {
							if oerr := os.RemoveAll(absWT); oerr != nil {
								errs = append(errs, fmt.Errorf("flow: fallback remove worktree %s: %w", absWT, oerr))
							}
							pruneCmd := exec.CommandContext(cleanCtx, "git", "worktree", "prune")
							pruneCmd.Dir = absRepo
							if pout, perr := pruneCmd.CombinedOutput(); perr != nil {
								errs = append(errs, fmt.Errorf("flow: git worktree prune %s: %w: %s", absRepo, perr, strings.TrimSpace(string(pout))))
							}
						}
						removedWT[absWT] = true
					}
					checkCmd := exec.CommandContext(cleanCtx, "git", "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
					checkCmd.Dir = absRepo
					if checkCmd.Run() == nil {
						bcmd := exec.CommandContext(cleanCtx, "git", "branch", "-D", "--", branch)
						bcmd.Dir = absRepo
						if bout, berr := bcmd.CombinedOutput(); berr != nil {
							errs = append(errs, fmt.Errorf("flow: git branch -D %s: %w: %s", branch, berr, strings.TrimSpace(string(bout))))
						}
					}
					return errors.Join(errs...)
				})
			}
		}
	}

	if !removedWT[absWT] {
		if err := os.RemoveAll(absWT); err != nil {
			return fmt.Errorf("flow: remove non-git worktree %s: %w", absWT, err)
		}
		removedWT[absWT] = true
	}
	return nil
}
