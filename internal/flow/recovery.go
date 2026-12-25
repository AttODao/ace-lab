package flow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
// (clock.Now().Unix() - updated_at) >= 86400s to "auto_dismissed" and resolves matching
// outbox_notifications and NotificationSinks.
func (e *FlowEngine) SweepExpiredNodes(ctx context.Context) ([]string, error) {
	nowUnix := e.clock.Now().Unix()
	cutoff := nowUnix - AutoDismissAfterSec
	rows, err := e.store.Reader().QueryContext(ctx, `
		SELECT id FROM flow_nodes
		WHERE resolution_state = ? AND status IN ('failed', 'infra_error', 'skipped')
		  AND updated_at <= ?
		ORDER BY id ASC;`,
		ResolutionUnresolved, cutoff,
	)
	if err != nil {
		return nil, fmt.Errorf("flow: query expired unresolved nodes: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if serr := rows.Scan(&id); serr != nil {
			cerr := rows.Close()
			return nil, errors.Join(fmt.Errorf("flow: scan expired node id: %w", serr), cerr)
		}
		ids = append(ids, id)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr := rows.Close()
		return nil, errors.Join(fmt.Errorf("flow: iterate expired node ids: %w", rerr), cerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("flow: close expired node rows: %w", cerr)
	}

	var swept []string
	for _, id := range ids {
		res, uerr := e.store.Writer().ExecContext(ctx, `
			UPDATE flow_nodes SET resolution_state = ?, updated_at = ?
			WHERE id = ? AND resolution_state = ? AND status IN ('failed', 'infra_error', 'skipped') AND updated_at <= ?;`,
			ResolutionAutoDismissed, nowUnix, id, ResolutionUnresolved, cutoff,
		)
		if uerr != nil {
			return swept, fmt.Errorf("flow: auto-dismiss node %s: %w", id, uerr)
		}
		n, aerr := res.RowsAffected()
		if aerr != nil {
			return swept, fmt.Errorf("flow: auto-dismiss rows affected %s: %w", id, aerr)
		}
		if n != 1 {
			continue
		}
		if rerr := e.resolveNodeOutbox(ctx, id, nowUnix); rerr != nil {
			return swept, rerr
		}
		swept = append(swept, id)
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
