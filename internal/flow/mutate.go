package flow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/oklog/ulid/v2"
)

func (e *FlowEngine) markNodeDone(ctx context.Context, runID, nodeID string) error {
	nowUnix := e.clock.Now().Unix()
	if _, err := e.store.Writer().ExecContext(ctx, `
		UPDATE flow_nodes
		SET status = 'done',
		    completed_order = (SELECT COALESCE(MAX(completed_order), 0) + 1 FROM flow_nodes WHERE run_id = ?),
		    error_summary = NULL,
		    updated_at = ?
		WHERE id = ? AND run_id = ?;`,
		runID, nowUnix, nodeID, runID,
	); err != nil {
		return fmt.Errorf("flow: mark node %s done: %w", nodeID, err)
	}
	if e.bus != nil {
		e.bus.Publish(notify.Event{
			Kind:      "flow_node_done",
			Summary:   fmt.Sprintf("flow %s node %s done", runID, nodeID),
			Payload:   nodeID,
			CreatedAt: nowUnix,
		})
	}
	e.publishFlowProgress(ctx, runID, fmt.Sprintf("flow %s node %s done", runID, nodeID))
	return nil
}

func (e *FlowEngine) markNodeSupersededDone(ctx context.Context, runID, nodeID string) error {
	nowUnix := e.clock.Now().Unix()
	if _, err := e.store.Writer().ExecContext(ctx, `
		UPDATE flow_nodes
		SET status = 'done',
		    resolution_state = ?,
		    completed_order = (SELECT COALESCE(MAX(completed_order), 0) + 1 FROM flow_nodes WHERE run_id = ?),
		    error_summary = NULL,
		    updated_at = ?
		WHERE id = ? AND run_id = ?;`,
		ResolutionSuperseded, runID, nowUnix, nodeID, runID,
	); err != nil {
		return fmt.Errorf("flow: mark node %s superseded done: %w", nodeID, err)
	}
	if err := e.resolveNodeOutbox(ctx, nodeID, nowUnix); err != nil {
		return err
	}
	e.publishFlowProgress(ctx, runID, fmt.Sprintf("flow %s node %s superseded_done", runID, nodeID))
	return nil
}

func (e *FlowEngine) recordNodeFailure(ctx context.Context, runID, nodeID, status, errMsg string, addStrike bool) (int, error) {
	nowUnix := e.clock.Now().Unix()
	if addStrike {
		if _, err := e.store.Writer().ExecContext(ctx, `
			UPDATE flow_nodes
			SET status = ?, resolution_state = ?, consecutive_gate_failures = consecutive_gate_failures + 1,
			    error_summary = ?, updated_at = ?
			WHERE id = ? AND run_id = ?;`,
			status, ResolutionUnresolved, errMsg, nowUnix, nodeID, runID,
		); err != nil {
			return 0, fmt.Errorf("flow: record node %s failure: %w", nodeID, err)
		}
	} else {
		if _, err := e.store.Writer().ExecContext(ctx, `
			UPDATE flow_nodes
			SET status = ?, resolution_state = ?, error_summary = ?, updated_at = ?
			WHERE id = ? AND run_id = ?;`,
			status, ResolutionUnresolved, errMsg, nowUnix, nodeID, runID,
		); err != nil {
			return 0, fmt.Errorf("flow: record node %s status %s: %w", nodeID, status, err)
		}
	}
	var strikes int
	if err := e.store.Reader().QueryRowContext(ctx,
		`SELECT consecutive_gate_failures FROM flow_nodes WHERE id = ? AND run_id = ?;`,
		nodeID, runID,
	).Scan(&strikes); err != nil {
		return 0, fmt.Errorf("flow: read strikes for node %s: %w", nodeID, err)
	}
	if e.outbox != nil && (status == "failed" || status == "infra_error") {
		payload, merr := json.Marshal(map[string]any{
			"run_id":  runID,
			"node_id": nodeID,
			"status":  status,
			"error":   errMsg,
		})
		if merr != nil {
			return strikes, fmt.Errorf("flow: marshal failure outbox payload: %w", merr)
		}
		if _, _, err := e.outbox.Enqueue(ctx, notify.EnqueueParams{
			EventDedupKey:     fmt.Sprintf("flow_node:%s:%d:%s", nodeID, strikes, ulid.Make().String()),
			ExternalUpsertKey: "flow_node:" + nodeID,
			Tier:              1,
			PayloadJSON:       string(payload),
		}); err != nil {
			return strikes, fmt.Errorf("flow: enqueue failure outbox: %w", err)
		}
	}
	e.publishFlowProgress(ctx, runID, fmt.Sprintf("flow %s node %s %s", runID, nodeID, status))
	return strikes, nil
}

func (e *FlowEngine) ensureNodeSkippedDB(ctx context.Context, runID, nodeID string) error {
	nowUnix := e.clock.Now().Unix()
	if _, err := e.store.Writer().ExecContext(ctx, `
		UPDATE flow_nodes
		SET status = 'skipped',
		    completed_order = COALESCE(completed_order, (SELECT COALESCE(MAX(completed_order), 0) + 1 FROM flow_nodes WHERE run_id = ?)),
		    updated_at = ?
		WHERE id = ? AND run_id = ? AND status != 'done';`,
		runID, nowUnix, nodeID, runID,
	); err != nil {
		return fmt.Errorf("flow: ensure node %s skipped: %w", nodeID, err)
	}
	return nil
}

func (e *FlowEngine) resolveNodeOutbox(ctx context.Context, nodeID string, nowUnix int64) error {
	key := "flow_node:" + nodeID
	var unresolved int
	if qerr := e.store.Reader().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM outbox_notifications WHERE external_upsert_key = ? AND resolved_at IS NULL;`,
		key,
	).Scan(&unresolved); qerr != nil {
		return fmt.Errorf("flow: check unresolved outbox %s: %w", key, qerr)
	}
	if unresolved == 0 {
		return nil
	}
	if e.outbox != nil {
		if _, err := e.outbox.Resolve(ctx, key); err != nil {
			return fmt.Errorf("flow: resolve outbox %s: %w", key, err)
		}
		return nil
	}
	if _, err := e.store.Writer().ExecContext(ctx,
		`UPDATE outbox_notifications SET resolved_at = ? WHERE external_upsert_key = ? AND resolved_at IS NULL;`,
		nowUnix, key,
	); err != nil {
		return fmt.Errorf("flow: update outbox resolved_at %s: %w", key, err)
	}
	return nil
}

// SteerNode delivers mid-turn steer text to a running node via its registered NodeExecutor.
func (e *FlowEngine) SteerNode(ctx context.Context, runID, nodeID, text string) (acp.DeliveryResult, error) {
	nv, err := e.checkNodeExists(ctx, runID, nodeID)
	if err != nil {
		return acp.DeliveryResult{}, err
	}
	exec, ok := e.executorFor(nv.Kind)
	if !ok {
		return acp.DeliveryResult{}, fmt.Errorf("%w: node=%s kind=%s status=%s", ErrNodeNotSteerable, nodeID, nv.Kind, nv.Status)
	}
	return exec.Steer(ctx, runID, nv, text)
}

// CancelRun cancels all running nodes in runID, synchronously stops their executors,
// finalizes flow_runs.status='cancelled', and marks queued/running nodes 'canceled'.
func (e *FlowEngine) CancelRun(ctx context.Context, runID string) error {
	rv, err := e.GetRun(ctx, runID)
	if err != nil {
		return err
	}

	e.mu.Lock()
	ar := e.activeRuns[runID]
	e.mu.Unlock()

	if rv.Status == "completed" && ar == nil {
		return fmt.Errorf("%w: cannot cancel completed run %s", ErrInvalidNodeState, runID)
	}

	if ar != nil {
		ar.canceled.Store(true)
		ar.cancel()
	}

	var stopErrs []error
	for _, nv := range rv.Nodes {
		if exec, ok := e.executorFor(nv.Kind); ok {
			if serr := exec.Stop(ctx, runID, nv); serr != nil {
				stopErrs = append(stopErrs, serr)
			}
		} else if e.backend != nil {
			if serr := e.backend.StopSession(ctx, flowExecSessionID(runID, nv.ID)); serr != nil {
				stopErrs = append(stopErrs, serr)
			}
		}
	}
	if ar != nil {
		<-ar.done
	}

	nowUnix := e.clock.Now().Unix()
	if _, uerr := e.store.Writer().ExecContext(ctx,
		`UPDATE flow_nodes SET status = 'canceled', updated_at = ? WHERE run_id = ? AND status IN ('queued', 'running');`,
		nowUnix, runID,
	); uerr != nil {
		stopErrs = append(stopErrs, fmt.Errorf("flow: mark canceled nodes: %w", uerr))
	}
	res, uerr := e.store.Writer().ExecContext(ctx,
		`UPDATE flow_runs SET status = 'cancelled', finished_at = ? WHERE id = ? AND status != 'completed';`,
		nowUnix, runID,
	)
	if uerr != nil {
		stopErrs = append(stopErrs, fmt.Errorf("flow: mark run cancelled: %w", uerr))
	} else if n, aerr := res.RowsAffected(); aerr != nil {
		stopErrs = append(stopErrs, fmt.Errorf("flow: cancel run rows affected: %w", aerr))
	} else if n == 0 {
		stopErrs = append(stopErrs, fmt.Errorf("%w: cannot cancel completed run %s", ErrInvalidNodeState, runID))
	}
	if len(stopErrs) == 0 && ar == nil {
		e.persistFlowMilestoneEvent(ctx, runID, fmt.Sprintf("flow %s cancelled", runID))
	}
	return errors.Join(stopErrs...)
}

// StopNode cancels one node's context and active executor synchronously and prevents ExecuteRun
// from launching it if queued. Completed ('done') nodes are rejected with ErrInvalidNodeState.
func (e *FlowEngine) StopNode(ctx context.Context, runID, nodeID string) error {
	nv, err := e.checkNodeExists(ctx, runID, nodeID)
	if err != nil {
		return err
	}
	if nv.Status == "done" {
		return fmt.Errorf("%w: cannot stop completed node %s", ErrInvalidNodeState, nodeID)
	}
	return e.stopNode(ctx, runID, nodeID, nv, true)
}

func (e *FlowEngine) stopNode(ctx context.Context, runID, nodeID string, nv NodeView, markCanceled bool) error {
	e.mu.Lock()
	ar := e.activeRuns[runID]
	e.mu.Unlock()

	var nodeCancel context.CancelFunc
	var nodeDone chan struct{}
	if ar != nil {
		ar.mu.Lock()
		ar.stopped[nodeID] = true
		nodeCancel = ar.nodeCancels[nodeID]
		nodeDone = ar.nodeDone[nodeID]
		ar.mu.Unlock()
	}
	if nodeCancel != nil {
		nodeCancel()
	}

	var stopErrs []error
	if exec, ok := e.executorFor(nv.Kind); ok {
		if serr := exec.Stop(ctx, runID, nv); serr != nil {
			stopErrs = append(stopErrs, serr)
		}
	} else if e.backend != nil {
		if serr := e.backend.StopSession(ctx, flowExecSessionID(runID, nodeID)); serr != nil {
			stopErrs = append(stopErrs, serr)
		}
	}
	if nodeDone != nil {
		<-nodeDone
	}

	if markCanceled {
		nowUnix := e.clock.Now().Unix()
		res, uerr := e.store.Writer().ExecContext(ctx,
			`UPDATE flow_nodes SET status = 'canceled', updated_at = ? WHERE id = ? AND run_id = ? AND status != 'done';`,
			nowUnix, nodeID, runID,
		)
		if uerr != nil {
			stopErrs = append(stopErrs, fmt.Errorf("flow: mark node %s canceled: %w", nodeID, uerr))
		} else if n, aerr := res.RowsAffected(); aerr != nil {
			stopErrs = append(stopErrs, fmt.Errorf("flow: stop node %s rows affected: %w", nodeID, aerr))
		} else if n == 0 {
			stopErrs = append(stopErrs, fmt.Errorf("%w: cannot stop completed node %s", ErrInvalidNodeState, nodeID))
		}
	}
	return errors.Join(stopErrs...)
}

// RetryNode retries a failed, infra_error, canceled, or skipped node (never queued/running/done
// and never while the run is active) using an atomic SQLite CAS, and transitions resolution_state
// to "superseded" (clearing outbox_notifications and calling NotificationSink.Resolve) on success.
func (e *FlowEngine) RetryNode(ctx context.Context, runID, nodeID string) (NodeView, error) {
	target, err := e.checkNodeExists(ctx, runID, nodeID)
	if err != nil {
		return NodeView{}, err
	}
	switch target.Status {
	case "failed", "infra_error", "canceled", "skipped":
	default:
		return NodeView{}, fmt.Errorf("%w: cannot retry node %s in status %q", ErrInvalidNodeState, nodeID, target.Status)
	}

	retryCtx, retryCancel := context.WithCancel(ctx)
	nodeCtx, nodeCancel := context.WithCancel(retryCtx)
	ndone := make(chan struct{})
	ar := &activeRun{
		cancel:      retryCancel,
		done:        make(chan struct{}),
		nodes:       make(map[string]NodeSpec),
		nodeCancels: map[string]context.CancelFunc{nodeID: nodeCancel},
		nodeDone:    map[string]chan struct{}{nodeID: ndone},
		stopped:     make(map[string]bool),
		skipped:     make(map[string]bool),
		nodeWT:      make(map[string]string),
	}

	e.mu.Lock()
	if _, active := e.activeRuns[runID]; active {
		e.mu.Unlock()
		nodeCancel()
		retryCancel()
		return NodeView{}, fmt.Errorf("%w: cannot retry node %s while run %s is active", ErrFlowRunAlreadyRunning, nodeID, runID)
	}
	spec, ok := e.nodeMeta[nodeMetaKey(runID, nodeID)]
	e.activeRuns[runID] = ar
	e.mu.Unlock()

	defer func() {
		nodeCancel()
		retryCancel()
		ar.mu.Lock()
		delete(ar.nodeCancels, nodeID)
		delete(ar.nodeDone, nodeID)
		ar.mu.Unlock()
		close(ndone)
		e.mu.Lock()
		delete(e.activeRuns, runID)
		e.mu.Unlock()
		close(ar.done)
	}()

	if !ok {
		spec = nodeSpecFromView(target)
	} else {
		if spec.Backend == "" && target.Backend != "" {
			spec.Backend = target.Backend
		}
		if spec.ResourceLock == "" && target.ResourceLock != "" {
			spec.ResourceLock = target.ResourceLock
		}
		if len(spec.Argv) == 0 && len(target.Argv) > 0 {
			spec.Argv = slices.Clone(target.Argv)
		}
		if len(spec.Env) == 0 && len(target.Env) > 0 {
			spec.Env = maps.Clone(target.Env)
		}
	}
	ar.mu.Lock()
	ar.nodes[nodeID] = spec
	if target.WorktreePath != "" {
		ar.nodeWT[nodeID] = target.WorktreePath
	}
	ar.mu.Unlock()

	nowUnix := e.clock.Now().Unix()
	res, cerr := e.store.Writer().ExecContext(ctx, `
		UPDATE flow_nodes SET status = 'running', updated_at = ?
		WHERE id = ? AND run_id = ? AND status IN ('failed', 'infra_error', 'canceled', 'skipped');`,
		nowUnix, nodeID, runID,
	)
	if cerr != nil {
		return NodeView{}, fmt.Errorf("flow: cas retry node %s: %w", nodeID, cerr)
	}
	affected, aerr := res.RowsAffected()
	if aerr != nil {
		return NodeView{}, fmt.Errorf("flow: cas retry node %s rows affected: %w", nodeID, aerr)
	}
	if affected != 1 {
		return NodeView{}, fmt.Errorf("%w: node %s is no longer retryable", ErrInvalidNodeState, nodeID)
	}

	if _, uerr := e.store.Writer().ExecContext(ctx,
		`UPDATE flow_runs SET status = 'running', finished_at = NULL WHERE id = ?;`, runID,
	); uerr != nil {
		return NodeView{}, fmt.Errorf("flow: mark run %s running for retry: %w", runID, uerr)
	}

	st, execErr := e.executeNode(nodeCtx, ar, runID, spec)
	if st == "done" {
		doneUnix := e.clock.Now().Unix()
		if _, uerr := e.store.Writer().ExecContext(context.Background(), `
			UPDATE flow_nodes SET resolution_state = ?, updated_at = ?
			WHERE id = ? AND run_id = ?;`,
			ResolutionSuperseded, doneUnix, nodeID, runID,
		); uerr != nil {
			return NodeView{}, uerr
		}
		if rerr := e.resolveNodeOutbox(context.Background(), nodeID, doneUnix); rerr != nil {
			return NodeView{}, rerr
		}
		if spec.Kind == NodeKindSelect {
			rv, gerr := e.GetRun(context.Background(), runID)
			if gerr != nil {
				return NodeView{}, gerr
			}
			dependencies := make(map[string][]string, len(rv.Nodes))
			statusOf := make(map[string]string, len(rv.Nodes))
			for _, nv := range rv.Nodes {
				statusOf[nv.ID] = nv.Status
			}
			for _, edge := range rv.Edges {
				dependencies[edge.To] = append(dependencies[edge.To], edge.From)
			}
			if serr := e.supersedeFailedUpstreams(context.Background(), runID, nodeID, dependencies, statusOf, make(map[string]bool)); serr != nil {
				return NodeView{}, serr
			}
		}
	}

	if ferr := e.finalizeRunAfterRetry(context.Background(), runID, ar.canceled.Load()); ferr != nil {
		return NodeView{}, errors.Join(execErr, ferr)
	}

	updated, gerr := e.checkNodeExists(context.Background(), runID, nodeID)
	if gerr != nil {
		return NodeView{}, gerr
	}
	return updated, execErr
}

func (e *FlowEngine) finalizeRunAfterRetry(ctx context.Context, runID string, canceled bool) error {
	nowUnix := e.clock.Now().Unix()
	finalStatus := "completed"
	if canceled {
		finalStatus = "cancelled"
	} else {
		rv, err := e.GetRun(ctx, runID)
		if err != nil {
			return err
		}
		for _, nv := range rv.Nodes {
			if nv.Status == "done" || nv.Status == "skipped" {
				continue
			}
			if (nv.Status == "failed" || nv.Status == "infra_error") && nv.ResolutionState == ResolutionSuperseded {
				continue
			}
			finalStatus = "failed"
			break
		}
	}
	if _, err := e.store.Writer().ExecContext(ctx,
		`UPDATE flow_runs SET status = ?, finished_at = ? WHERE id = ?;`,
		finalStatus, nowUnix, runID,
	); err != nil {
		return fmt.Errorf("flow: finalize run %s after retry: %w", runID, err)
	}
	if finalStatus == "completed" {
		if err := e.autoDismissRunNodes(ctx, runID, nowUnix); err != nil {
			return err
		}
	}
	e.persistFlowMilestoneEvent(ctx, runID, fmt.Sprintf("flow %s %s", runID, finalStatus))
	return nil
}

// AckNode marks a failed/infra_error/skipped node as "acked" and resolves its outbox notification.
func (e *FlowEngine) AckNode(ctx context.Context, runID, nodeID string) error {
	nv, err := e.checkNodeExists(ctx, runID, nodeID)
	if err != nil {
		return err
	}
	switch nv.Status {
	case "failed", "infra_error", "skipped":
	default:
		return fmt.Errorf("%w: cannot ack node %s in status %q", ErrInvalidNodeState, nodeID, nv.Status)
	}
	nowUnix := e.clock.Now().Unix()
	res, err := e.store.Writer().ExecContext(ctx, `
		UPDATE flow_nodes SET resolution_state = ?, updated_at = ?
		WHERE id = ? AND run_id = ? AND status IN ('failed', 'infra_error', 'skipped');`,
		ResolutionAcked, nowUnix, nodeID, runID,
	)
	if err != nil {
		return fmt.Errorf("flow: ack node %s: %w", nodeID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("flow: ack rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: node %s status changed before ack", ErrInvalidNodeState, nodeID)
	}
	if err := e.resolveNodeOutbox(ctx, nodeID, nowUnix); err != nil {
		return err
	}
	e.publishFlowProgress(ctx, runID, fmt.Sprintf("flow %s node %s superseded_done", runID, nodeID))
	return nil
}

// SkipNode marks a non-done node as skipped (stopping it first if running) with an atomic completed_order.
func (e *FlowEngine) SkipNode(ctx context.Context, runID, nodeID string) error {
	nv, err := e.checkNodeExists(ctx, runID, nodeID)
	if err != nil {
		return err
	}
	if nv.Status == "done" {
		return fmt.Errorf("%w: cannot skip completed node %s", ErrInvalidNodeState, nodeID)
	}

	e.mu.Lock()
	ar := e.activeRuns[runID]
	e.mu.Unlock()

	var wasSkipped, wasStopped, hasActive bool
	if ar != nil {
		ar.mu.Lock()
		wasSkipped = ar.skipped[nodeID]
		wasStopped = ar.stopped[nodeID]
		ar.skipped[nodeID] = true
		ar.stopped[nodeID] = true
		hasActive = ar.nodeCancels[nodeID] != nil || ar.nodeDone[nodeID] != nil
		ar.mu.Unlock()
	}
	restoreActive := func() {
		if ar == nil {
			return
		}
		ar.mu.Lock()
		if !wasSkipped {
			delete(ar.skipped, nodeID)
		}
		if !wasStopped {
			delete(ar.stopped, nodeID)
		}
		ar.mu.Unlock()
	}

	if nv.Status == "running" || hasActive {
		if serr := e.stopNode(ctx, runID, nodeID, nv, false); serr != nil {
			restoreActive()
			return serr
		}
	}
	nowUnix := e.clock.Now().Unix()
	res, err := e.store.Writer().ExecContext(ctx, `
		UPDATE flow_nodes
		SET status = 'skipped',
		    completed_order = COALESCE(completed_order, (SELECT COALESCE(MAX(completed_order), 0) + 1 FROM flow_nodes WHERE run_id = ?)),
		    updated_at = ?
		WHERE id = ? AND run_id = ? AND status != 'done';`,
		runID, nowUnix, nodeID, runID,
	)
	if err != nil {
		restoreActive()
		return fmt.Errorf("flow: skip node %s: %w", nodeID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		restoreActive()
		return err
	}
	if n == 0 {
		restoreActive()
		return fmt.Errorf("%w: cannot skip node %s", ErrInvalidNodeState, nodeID)
	}
	if rerr := e.resolveNodeOutbox(ctx, nodeID, nowUnix); rerr != nil {
		return rerr
	}
	e.publishFlowProgress(ctx, runID, fmt.Sprintf("flow %s node %s skipped", runID, nodeID))
	return nil
}
