package flow

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/AttODao/ace-lab/internal/acp"
	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/oklog/ulid/v2"
)

// Skip actor tags persisted in flow_nodes.error_summary so operators, resume and retry logic
// can tell an automatic cascade skip apart from a manual skip.
const (
	SkipActorAutoCascade = "auto_cascade"
	SkipActorMCP         = "mcp_skip"
	SkipActorUI          = "ui_skip"

	// autoCascadeSummaryPrefix tags error_summary values written by the executor's automatic
	// skip cascade.
	autoCascadeSummaryPrefix = "[" + SkipActorAutoCascade + "]"
	// autoCascadeSkipSummary is the summary written when an upstream failure auto-skips a probe.
	autoCascadeSkipSummary = autoCascadeSummaryPrefix + " upstream probe failed"
	// legacyAutoCascadeSkipSummary is the untagged summary written by older builds; it is
	// still recognized as an auto-cascade skip so upgrades keep restoring those nodes.
	legacyAutoCascadeSkipSummary = "upstream probe failed"
)

// isAutoCascadeSkipped reports whether a persisted error_summary identifies an automatic
// failure-cascade skip (current "[auto_cascade] ..." tag or the legacy untagged summary),
// never a manual operator skip ([ui_skip]/[mcp_skip]).
func isAutoCascadeSkipped(summary string) bool {
	if strings.HasPrefix(summary, autoCascadeSummaryPrefix) {
		return true
	}
	return strings.TrimSpace(summary) == legacyAutoCascadeSkipSummary
}

// formatSkipSummary renders the "[actor] reason" tag stored in flow_nodes.error_summary.
// The reason is always secret-scrubbed so raw credentials can never be persisted from any
// caller.
func formatSkipSummary(actor, reason string) string {
	actor = strings.TrimSpace(actor)
	if actor == "" {
		actor = SkipActorUI
	}
	if reason = strings.TrimSpace(procutil.ScrubSecrets(reason)); reason != "" {
		return "[" + actor + "] " + reason
	}
	return "[" + actor + "]"
}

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
	var strikes int
	if addStrike {
		if err := e.store.Writer().QueryRowContext(ctx, `
			UPDATE flow_nodes
			SET status = ?, resolution_state = ?, completed_order = NULL,
			    consecutive_gate_failures = consecutive_gate_failures + 1,
			    error_summary = ?, updated_at = ?
			WHERE id = ? AND run_id = ?
			RETURNING consecutive_gate_failures;`,
			status, ResolutionUnresolved, errMsg, nowUnix, nodeID, runID,
		).Scan(&strikes); err != nil {
			return 0, fmt.Errorf("flow: record node %s failure: %w", nodeID, err)
		}
	} else {
		if err := e.store.Writer().QueryRowContext(ctx, `
			UPDATE flow_nodes
			SET status = ?, resolution_state = ?, completed_order = NULL,
			    error_summary = ?, updated_at = ?
			WHERE id = ? AND run_id = ?
			RETURNING consecutive_gate_failures;`,
			status, ResolutionUnresolved, errMsg, nowUnix, nodeID, runID,
		).Scan(&strikes); err != nil {
			return 0, fmt.Errorf("flow: record node %s status %s: %w", nodeID, status, err)
		}
	}
	if e.outbox != nil && (status == "failed" || status == "infra_error") {
		fc, ferr := e.loadFlowFailureContext(ctx, runID, nodeID)
		if ferr != nil {
			return strikes, ferr
		}
		payload, merr := json.Marshal(buildFlowFailurePayload(fc, runID, nodeID, status, errMsg, strikes))
		if merr != nil {
			return strikes, fmt.Errorf("flow: marshal failure outbox payload: %w", merr)
		}
		var sidPtr *string
		if fc.originSessionID != "" {
			sid := fc.originSessionID
			sidPtr = &sid
		}
		// Tier 1 escalates once the node exhausts its strike budget or fails for infra reasons;
		// earlier retriable failures stay tier 2 so they do not page the operator immediately.
		tier := 2
		if strikes >= 3 || status == "infra_error" {
			tier = 1
		}
		if _, _, err := e.outbox.Enqueue(ctx, notify.EnqueueParams{
			EventDedupKey:     fmt.Sprintf("flow_node:%s:%d:%s", nodeID, strikes, ulid.Make().String()),
			ExternalUpsertKey: "flow_node:" + nodeID,
			Tier:              tier,
			SessionID:         sidPtr,
			PayloadJSON:       string(payload),
		}); err != nil {
			return strikes, fmt.Errorf("flow: enqueue failure outbox: %w", err)
		}
	}
	e.publishFlowProgress(ctx, runID, fmt.Sprintf("flow %s node %s %s", runID, nodeID, status))
	return strikes, nil
}

// flowFailureContext carries the run and node metadata enriched into flow failure outbox payloads.
type flowFailureContext struct {
	runTitle        string
	projectID       string
	originSessionID string
	nodeTitle       string
	nodeKind        string
}

// loadFlowFailureContext reads run and node titles for a failure notification. Missing rows are
// tolerated (the caller falls back to raw IDs) so a notification is still emitted for orphaned nodes.
func (e *FlowEngine) loadFlowFailureContext(ctx context.Context, runID, nodeID string) (flowFailureContext, error) {
	var fc flowFailureContext
	qerr := e.store.Reader().QueryRowContext(ctx,
		`SELECT title, COALESCE(primary_project_id, ''), COALESCE(origin_session_id, '') FROM flow_runs WHERE id = ?;`,
		runID,
	).Scan(&fc.runTitle, &fc.projectID, &fc.originSessionID)
	if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
		return fc, fmt.Errorf("flow: read run %s for failure payload: %w", runID, qerr)
	}
	nerr := e.store.Reader().QueryRowContext(ctx,
		`SELECT title, node_kind FROM flow_nodes WHERE id = ? AND run_id = ?;`,
		nodeID, runID,
	).Scan(&fc.nodeTitle, &fc.nodeKind)
	if nerr != nil && !errors.Is(nerr, sql.ErrNoRows) {
		return fc, fmt.Errorf("flow: read node %s for failure payload: %w", nodeID, nerr)
	}
	return fc, nil
}

// oneLineExcerpt collapses all whitespace runs in s into single spaces and truncates to maxRunes.
func oneLineExcerpt(s string, maxRunes int) string {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	return procutil.TruncateRunes(strings.Join(fields, " "), maxRunes)
}

// buildFlowFailurePayload renders the rich outbox/webhook payload for a failed or infra_error node.
// Every string field is secret-scrubbed before it reaches the outbox.
func buildFlowFailurePayload(fc flowFailureContext, runID, nodeID, status, errMsg string, strikes int) map[string]any {
	runTitle := strings.TrimSpace(procutil.ScrubSecrets(fc.runTitle))
	if runTitle == "" {
		runTitle = runID
	}
	nodeTitle := strings.TrimSpace(procutil.ScrubSecrets(fc.nodeTitle))
	if nodeTitle == "" {
		nodeTitle = nodeID
	}
	projectID := strings.TrimSpace(fc.projectID)
	source := projectID
	if source == "" {
		source = "flow"
	}
	scrubbedErr := procutil.ScrubSecrets(errMsg)

	title := fmt.Sprintf("%s / %s (%s)", procutil.TruncateRunes(runTitle, 60), procutil.TruncateRunes(nodeTitle, 60), status)
	if projectID != "" {
		title = fmt.Sprintf("[%s] %s", projectID, title)
	}
	title = procutil.TruncateRunes(title, 200)

	summary := oneLineExcerpt(scrubbedErr, 240)
	if summary == "" {
		summary = fmt.Sprintf("Node %s ended with %s (strikes=%d)", nodeTitle, status, strikes)
	}

	var body strings.Builder
	fmt.Fprintf(&body, "Flow: %s (%s)\n", runTitle, runID)
	fmt.Fprintf(&body, "Node: %s (%s) kind=%s\n", nodeTitle, nodeID, fc.nodeKind)
	fmt.Fprintf(&body, "Status: %s\n", status)
	fmt.Fprintf(&body, "Strikes: %d\n", strikes)
	if strings.TrimSpace(scrubbedErr) != "" {
		fmt.Fprintf(&body, "Error: %s\n", scrubbedErr)
	}

	return map[string]any{
		"type":       "error",
		"kind":       "flow_failed",
		"source":     source,
		"title":      title,
		"summary":    summary,
		"body":       body.String(),
		"run_id":     runID,
		"node_id":    nodeID,
		"status":     status,
		"error":      scrubbedErr,
		"run_title":  runTitle,
		"node_title": nodeTitle,
		"project_id": projectID,
		"node_kind":  fc.nodeKind,
		"strikes":    strikes,
	}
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
	cancelledNow := false
	if uerr != nil {
		stopErrs = append(stopErrs, fmt.Errorf("flow: mark run cancelled: %w", uerr))
	} else if n, aerr := res.RowsAffected(); aerr != nil {
		stopErrs = append(stopErrs, fmt.Errorf("flow: cancel run rows affected: %w", aerr))
	} else if n == 0 {
		stopErrs = append(stopErrs, fmt.Errorf("%w: cannot cancel completed run %s", ErrInvalidNodeState, runID))
	} else {
		cancelledNow = true
	}
	// A cancelled run no longer needs operator attention: auto-dismiss its unresolved failed/skipped
	// nodes and resolve their outbox notifications so sinks clear the alert.
	if cancelledNow {
		if derr := e.autoDismissRunNodes(context.Background(), runID, nowUnix); derr != nil {
			stopErrs = append(stopErrs, fmt.Errorf("flow: auto-dismiss cancelled run %s nodes: %w", runID, derr))
		}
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
		wakeCh:      make(chan struct{}, 1),
		nodes:       make(map[string]NodeSpec),
		nodeCancels: map[string]context.CancelFunc{nodeID: nodeCancel},
		nodeDone:    map[string]chan struct{}{nodeID: ndone},
		stopped:     make(map[string]bool),
		skipped:     make(map[string]bool),
		nodeWT:      make(map[string]string),
		finalizing:  true,
	}

	e.mu.Lock()
	if _, active := e.activeRuns[runID]; active {
		e.mu.Unlock()
		nodeCancel()
		retryCancel()
		return NodeView{}, fmt.Errorf("%w: cannot retry node %s while run %s is active", ErrFlowRunAlreadyRunning, nodeID, runID)
	}
	spec, ok := e.nodeMeta[nodeMetaKey(runID, nodeID)]
	if ok {
		spec = cloneNodeSpec(spec)
	}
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
		UPDATE flow_nodes SET status = 'running', completed_order = NULL, updated_at = ?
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
	var restoreErr error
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
		restoreErr = e.restoreAutoCascadeSkippedDownstream(context.Background(), runID, nodeID)
	}

	ferr := e.finalizeRunAfterRetry(context.Background(), runID, ar.canceled.Load())
	if jerr := errors.Join(restoreErr, ferr); jerr != nil {
		return NodeView{}, errors.Join(execErr, jerr)
	}

	updated, gerr := e.checkNodeExists(context.Background(), runID, nodeID)
	if gerr != nil {
		return NodeView{}, gerr
	}
	return updated, execErr
}

// restoreAutoCascadeSkippedDownstream requeues downstream nodes that were auto-skipped by
// the failure cascade now that nodeID succeeded, so finalizeRunAfterRetry can reopen the
// run. A node is restored only when it carries an auto-cascade tag (current or legacy), is
// not still blocked by another unresolved failed/infra_error upstream, and every one of its
// auto-cascade skipped parents has already been restored. A select node absorbs failed
// branches, so the blocked traversal stops there and select dependents can come back.
func (e *FlowEngine) restoreAutoCascadeSkippedDownstream(ctx context.Context, runID, nodeID string) error {
	rv, err := e.GetRun(ctx, runID)
	if err != nil {
		return err
	}
	type nodeSnapshot struct {
		status       string
		errorSummary string
		kind         string
	}
	snap := make(map[string]nodeSnapshot, len(rv.Nodes))
	dependents := make(map[string][]string, len(rv.Nodes))
	parents := make(map[string][]string, len(rv.Nodes))
	for _, edge := range rv.Edges {
		dependents[edge.From] = append(dependents[edge.From], edge.To)
		parents[edge.To] = append(parents[edge.To], edge.From)
	}
	for _, nv := range rv.Nodes {
		snap[nv.ID] = nodeSnapshot{
			status:       nv.Status,
			errorSummary: nv.ErrorSummary,
			kind:         nv.Kind,
		}
	}

	// stillBlocked marks every descendant of an unresolved failed/infra_error node,
	// stopping at select nodes because a select absorbs failed branches.
	stillBlocked := make(map[string]bool, len(snap))
	blockedSeen := make(map[string]bool, len(snap))
	var blockedQueue []string
	for _, nv := range rv.Nodes {
		if (nv.Status == "failed" || nv.Status == "infra_error") && nv.ResolutionState != ResolutionSuperseded {
			blockedSeen[nv.ID] = true
			blockedQueue = append(blockedQueue, nv.ID)
		}
	}
	for len(blockedQueue) > 0 {
		cur := blockedQueue[0]
		blockedQueue = blockedQueue[1:]
		for _, nxt := range dependents[cur] {
			if blockedSeen[nxt] {
				continue
			}
			blockedSeen[nxt] = true
			if snap[nxt].kind == NodeKindSelect {
				// Select nodes absorb failed branches: never mark them blocked and never
				// traverse the failure past them.
				continue
			}
			stillBlocked[nxt] = true
			blockedQueue = append(blockedQueue, nxt)
		}
	}

	restored := map[string]bool{nodeID: true}
	nowUnix := e.clock.Now().Unix()
	for {
		progressed := false
		seen := map[string]bool{nodeID: true}
		queue := []string{nodeID}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, nxt := range dependents[cur] {
				if seen[nxt] {
					continue
				}
				seen[nxt] = true
				if restored[nxt] {
					queue = append(queue, nxt)
					continue
				}
				st := snap[nxt]
				if st.status != "skipped" || !isAutoCascadeSkipped(st.errorSummary) || stillBlocked[nxt] {
					continue
				}
				parentsRestored := true
				for _, up := range parents[nxt] {
					upState := snap[up]
					if upState.status == "skipped" && isAutoCascadeSkipped(upState.errorSummary) && !restored[up] {
						parentsRestored = false
						break
					}
				}
				if !parentsRestored {
					continue
				}
				// Strict WHERE guard: only a still-skipped auto-cascade row is requeued, so a
				// manual skip (or a concurrently changed node) can never be overwritten.
				res, uerr := e.store.Writer().ExecContext(ctx, `
					UPDATE flow_nodes
					SET status = 'queued', completed_order = NULL, error_summary = '', updated_at = ?
					WHERE id = ? AND run_id = ? AND status = 'skipped'
					  AND (error_summary LIKE '[auto_cascade]%' OR error_summary = 'upstream probe failed');`,
					nowUnix, nxt, runID,
				)
				if uerr != nil {
					return fmt.Errorf("flow: restore auto-cascade skipped node %s: %w", nxt, uerr)
				}
				affected, aerr := res.RowsAffected()
				if aerr != nil {
					return fmt.Errorf("flow: restore auto-cascade skipped node %s rows affected: %w", nxt, aerr)
				}
				if affected == 0 {
					// The row is no longer an auto-cascade skip: leave it alone and never
					// propagate restoration through it.
					continue
				}
				restored[nxt] = true
				queue = append(queue, nxt)
				progressed = true
			}
		}
		if !progressed {
			break
		}
	}
	return nil
}

func isNodeSatisfied(status, resolutionState string) bool {
	if status == "done" || status == "skipped" {
		return true
	}
	return (status == "failed" || status == "infra_error") && resolutionState == ResolutionSuperseded
}

func (e *FlowEngine) finalizeRunAfterRetry(ctx context.Context, runID string, canceled bool) error {
	nowUnix := e.clock.Now().Unix()
	if canceled {
		if _, err := e.store.Writer().ExecContext(ctx,
			`UPDATE flow_runs SET status = 'cancelled', finished_at = ? WHERE id = ?;`,
			nowUnix, runID,
		); err != nil {
			return fmt.Errorf("flow: finalize run %s after retry: %w", runID, err)
		}
		e.persistFlowMilestoneEvent(ctx, runID, fmt.Sprintf("flow %s cancelled", runID))
		return nil
	}

	rv, err := e.GetRun(ctx, runID)
	if err != nil {
		return err
	}
	allSatisfied := true
	for _, nv := range rv.Nodes {
		if !isNodeSatisfied(nv.Status, nv.ResolutionState) {
			allSatisfied = false
			break
		}
	}
	if allSatisfied {
		if _, err := e.store.Writer().ExecContext(ctx,
			`UPDATE flow_runs SET status = 'completed', finished_at = ? WHERE id = ?;`,
			nowUnix, runID,
		); err != nil {
			return fmt.Errorf("flow: finalize run %s after retry: %w", runID, err)
		}
		if err := e.autoDismissRunNodes(ctx, runID, nowUnix); err != nil {
			return err
		}
		if err := e.autoDismissPriorFailedRunNodes(ctx, runID, nowUnix); err != nil {
			return err
		}
		e.persistFlowMilestoneEvent(ctx, runID, fmt.Sprintf("flow %s completed", runID))
		return nil
	}

	if hasUnblockedQueuedNodeInRunView(rv) {
		if _, err := e.store.Writer().ExecContext(ctx,
			`UPDATE flow_runs SET status = 'queued', finished_at = NULL WHERE id = ?;`,
			runID,
		); err != nil {
			return fmt.Errorf("flow: reopen run %s after retry: %w", runID, err)
		}
		return nil
	}

	if _, err := e.store.Writer().ExecContext(ctx,
		`UPDATE flow_runs SET status = 'failed', finished_at = ? WHERE id = ?;`,
		nowUnix, runID,
	); err != nil {
		return fmt.Errorf("flow: finalize run %s after retry: %w", runID, err)
	}
	e.persistFlowMilestoneEvent(ctx, runID, fmt.Sprintf("flow %s failed", runID))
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
	e.publishFlowProgress(ctx, runID, fmt.Sprintf("flow %s node %s acked", runID, nodeID))
	return nil
}

// SkipNode marks a non-done node as skipped (stopping it first if running) with an atomic completed_order.
func (e *FlowEngine) SkipNode(ctx context.Context, runID, nodeID string) error {
	return e.SkipNodeWithReason(ctx, runID, nodeID, SkipActorUI, "")
}

// SkipNodeWithReason marks a non-done node as skipped, recording who skipped it and why in
// flow_nodes.error_summary as "[actor] reason". An MCP skip must carry a reason and may not
// silently kill a running exec node; it has to be stopped first.
func (e *FlowEngine) SkipNodeWithReason(ctx context.Context, runID, nodeID, actor, reason string) error {
	actor = strings.TrimSpace(actor)
	if actor == "" {
		actor = SkipActorUI
	}
	reason = strings.TrimSpace(procutil.ScrubSecrets(reason))
	if actor == SkipActorMCP && reason == "" {
		return fmt.Errorf("%w: skipping node %s requires a reason", ErrInvalidNodeState, nodeID)
	}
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

	// Claim the node under a single ar.mu critical section so the MCP exec guard cannot race
	// a node that becomes active between the guard check and the skipped/stopped claim.
	var wasSkipped, wasStopped, hasActive bool
	if ar != nil {
		ar.mu.Lock()
		wasSkipped = ar.skipped[nodeID]
		wasStopped = ar.stopped[nodeID]
		hasActive = ar.nodeCancels[nodeID] != nil || ar.nodeDone[nodeID] != nil
		if actor == SkipActorMCP && nv.Kind == NodeKindExec && (nv.Status == "running" || hasActive) {
			ar.mu.Unlock()
			return fmt.Errorf("%w: cannot skip running exec node %s without stopping it first", ErrInvalidNodeState, nodeID)
		}
		ar.skipped[nodeID] = true
		ar.stopped[nodeID] = true
		ar.mu.Unlock()
	} else if actor == SkipActorMCP && nv.Kind == NodeKindExec && nv.Status == "running" {
		return fmt.Errorf("%w: cannot skip running exec node %s without stopping it first", ErrInvalidNodeState, nodeID)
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
	// An MCP skip targets an explicit exec node: fail closed if the row became running or done
	// between the guard above and this write.
	skipQuery := `
		UPDATE flow_nodes
		SET status = 'skipped',
		    completed_order = COALESCE(completed_order, (SELECT COALESCE(MAX(completed_order), 0) + 1 FROM flow_nodes WHERE run_id = ?)),
		    error_summary = ?,
		    updated_at = ?
		WHERE id = ? AND run_id = ? AND status != 'done';`
	if actor == SkipActorMCP && nv.Kind == NodeKindExec {
		skipQuery = `
		UPDATE flow_nodes
		SET status = 'skipped',
		    completed_order = COALESCE(completed_order, (SELECT COALESCE(MAX(completed_order), 0) + 1 FROM flow_nodes WHERE run_id = ?)),
		    error_summary = ?,
		    updated_at = ?
		WHERE id = ? AND run_id = ? AND status NOT IN ('done', 'running');`
	}
	res, err := e.store.Writer().ExecContext(ctx, skipQuery,
		runID, formatSkipSummary(actor, reason), nowUnix, nodeID, runID,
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
	e.mu.Lock()
	activeAR := e.activeRuns[runID]
	var waitDone chan struct{}
	injectedLive := false
	if activeAR != nil {
		activeAR.mu.Lock()
		if !activeAR.finalizing {
			activeAR.skipped[nodeID] = true
			activeAR.stopped[nodeID] = true
			activeAR.stateTransitions = append(activeAR.stateTransitions, nodeStateTransition{
				nodeID: nodeID,
				status: "skipped",
			})
			injectedLive = true
			activeAR.mu.Unlock()
			e.mu.Unlock()
			activeAR.signalWake()
		} else {
			waitDone = activeAR.done
			activeAR.mu.Unlock()
			e.mu.Unlock()
		}
	} else {
		e.mu.Unlock()
	}

	if waitDone != nil {
		select {
		case <-waitDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	e.publishFlowProgress(ctx, runID, fmt.Sprintf("flow %s node %s skipped", runID, nodeID))
	if !injectedLive {
		if rerr := e.reconcileRunAfterSkip(ctx, runID); rerr != nil {
			return rerr
		}
	}
	return nil
}

func (e *FlowEngine) reconcileRunAfterSkip(ctx context.Context, runID string) (retErr error) {
	e.mu.Lock()
	_, active := e.activeRuns[runID]
	e.mu.Unlock()
	if active {
		return nil
	}

	tx, err := e.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("flow: begin reconcile skip tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				retErr = errors.Join(retErr, fmt.Errorf("flow: rollback reconcile skip tx: %w", rerr))
			}
		}
	}()

	var runStatus string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM flow_runs WHERE id = ?;`, runID).Scan(&runStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("flow: query run status after skip %s: %w", runID, err)
	}
	if runStatus == "completed" || runStatus == "cancelled" || runStatus == "running" {
		return nil
	}

	allNodes, allEdges, err := loadRunGraphTx(ctx, tx, runID)
	if err != nil {
		return err
	}
	if len(allNodes) == 0 {
		return nil
	}

	allSatisfied := true
	for _, info := range allNodes {
		if !isNodeSatisfied(info.status, info.resolutionState) {
			allSatisfied = false
			break
		}
	}

	completedNow := false
	nowUnix := e.clock.Now().Unix()
	if allSatisfied {
		res, uerr := tx.ExecContext(ctx,
			`UPDATE flow_runs SET status = 'completed', finished_at = ? WHERE id = ? AND status = ?;`,
			nowUnix, runID, runStatus,
		)
		if uerr != nil {
			return fmt.Errorf("flow: complete run %s after skip: %w", runID, uerr)
		}
		n, aerr := res.RowsAffected()
		if aerr != nil {
			return fmt.Errorf("flow: complete run %s rows affected: %w", runID, aerr)
		}
		completedNow = (n == 1)
	} else if runStatus == "failed" {
		parents := make(map[string][]string, len(allNodes))
		for _, es := range allEdges {
			parents[es.To] = append(parents[es.To], es.From)
		}
		if hasUnblockedQueuedNode(allNodes, parents) {
			if _, uerr := tx.ExecContext(ctx,
				`UPDATE flow_runs SET status = 'queued', finished_at = NULL WHERE id = ? AND status = 'failed';`,
				runID,
			); uerr != nil {
				return fmt.Errorf("flow: reopen run %s after skip: %w", runID, uerr)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("flow: commit reconcile skip tx: %w", err)
	}
	committed = true

	if completedNow {
		if derr := e.autoDismissRunNodes(ctx, runID, nowUnix); derr != nil {
			return derr
		}
		if derr := e.autoDismissPriorFailedRunNodes(ctx, runID, nowUnix); derr != nil {
			return derr
		}
		e.persistFlowMilestoneEvent(ctx, runID, fmt.Sprintf("flow %s completed", runID))
	}
	return nil
}

func cloneNodeSpec(n NodeSpec) NodeSpec {
	c := n
	c.Argv = slices.Clone(n.Argv)
	c.Env = maps.Clone(n.Env)
	c.DependsOn = slices.Clone(n.DependsOn)
	return c
}

func cloneNodeSpecs(in []NodeSpec) []NodeSpec {
	out := make([]NodeSpec, len(in))
	for i, n := range in {
		out[i] = cloneNodeSpec(n)
	}
	return out
}

type existingNodeInfo struct {
	id              string
	waveIndex       int
	kind            string
	status          string
	resolutionState string
}

func buildRunProgressAnalyzers(
	nodes map[string]existingNodeInfo,
	parents map[string][]string,
) (isBlocked func(id string) bool, isFailSkippable func(id string) bool) {
	blockedMemo := make(map[string]bool, len(nodes))
	failSkippableMemo := make(map[string]bool, len(nodes))
	blockedVisiting := make(map[string]bool)
	failVisiting := make(map[string]bool)

	isFailSkippable = func(id string) bool {
		if v, ok := failSkippableMemo[id]; ok {
			return v
		}
		if failVisiting[id] {
			return false
		}
		failVisiting[id] = true
		defer delete(failVisiting, id)

		info, ok := nodes[id]
		if !ok {
			failSkippableMemo[id] = false
			return false
		}
		switch info.status {
		case "failed", "infra_error":
			failSkippableMemo[id] = true
			return true
		case "queued", "skipped":
			if info.kind == NodeKindSelect {
				failSkippableMemo[id] = false
				return false
			}
			hasFail := false
			for _, p := range parents[id] {
				if isFailSkippable(p) {
					hasFail = true
				} else if isBlocked(p) {
					failSkippableMemo[id] = false
					return false
				}
			}
			failSkippableMemo[id] = hasFail
			return hasFail
		default:
			failSkippableMemo[id] = false
			return false
		}
	}

	isBlocked = func(id string) bool {
		if v, ok := blockedMemo[id]; ok {
			return v
		}
		if blockedVisiting[id] {
			return true
		}
		blockedVisiting[id] = true
		defer delete(blockedVisiting, id)

		info, ok := nodes[id]
		if !ok {
			blockedMemo[id] = true
			return true
		}
		switch info.status {
		case "done":
			blockedMemo[id] = false
			return false
		case "skipped":
			for _, p := range parents[id] {
				if isBlocked(p) {
					blockedMemo[id] = true
					return true
				}
			}
			blockedMemo[id] = false
			return false
		case "queued":
			if info.kind == NodeKindSelect {
				hasUnblockedBranch := false
				for _, p := range parents[id] {
					if !isBlocked(p) {
						hasUnblockedBranch = true
						continue
					}
					if !isFailSkippable(p) {
						blockedMemo[id] = true
						return true
					}
				}
				res := !hasUnblockedBranch
				blockedMemo[id] = res
				return res
			}
			for _, p := range parents[id] {
				if isBlocked(p) {
					blockedMemo[id] = true
					return true
				}
			}
			blockedMemo[id] = false
			return false
		default:
			blockedMemo[id] = true
			return true
		}
	}

	return isBlocked, isFailSkippable
}

func hasUnblockedQueuedNode(nodes map[string]existingNodeInfo, parents map[string][]string) bool {
	isBlocked, _ := buildRunProgressAnalyzers(nodes, parents)
	for id, info := range nodes {
		if info.status == "queued" && !isBlocked(id) {
			return true
		}
	}
	return false
}

func hasUnblockedQueuedNodeInRunView(rv RunView) bool {
	nodes := make(map[string]existingNodeInfo, len(rv.Nodes))
	for _, nv := range rv.Nodes {
		nodes[nv.ID] = existingNodeInfo{
			id:              nv.ID,
			waveIndex:       nv.WaveIndex,
			kind:            nv.Kind,
			status:          nv.Status,
			resolutionState: nv.ResolutionState,
		}
	}
	parents := make(map[string][]string, len(rv.Nodes))
	for _, es := range rv.Edges {
		parents[es.To] = append(parents[es.To], es.From)
	}
	return hasUnblockedQueuedNode(nodes, parents)
}

// shouldReopenFailedRun reports whether at least one newly added node in newNodeSet
// can make progress in a previously failed run (has no blocked/failed/canceled upstream
// ancestor in existingNodes; for NodeKindSelect, at least one branch is unblocked and
// remaining branches are either unblocked or failure-skippable).
func shouldReopenFailedRun(
	existingNodes map[string]existingNodeInfo,
	newNodeSet map[string]NodeSpec,
	parents map[string][]string,
) bool {
	combined := make(map[string]existingNodeInfo, len(existingNodes)+len(newNodeSet))
	for id, info := range existingNodes {
		combined[id] = info
	}
	for id, spec := range newNodeSet {
		combined[id] = existingNodeInfo{
			id:     id,
			kind:   spec.Kind,
			status: "queued",
		}
	}
	isBlocked, _ := buildRunProgressAnalyzers(combined, parents)
	for id := range newNodeSet {
		if !isBlocked(id) {
			return true
		}
	}
	return false
}

// AddNodes dynamically appends new DAG nodes and dependency edges to an existing non-cancelled
// flow run atomically in SQLite, and injects them live into an active ExecuteRun/ResumeRun when
// possible (returning injectedLive=true). If the run is finalized or inactive, completed runs
// (and failed runs with at least one unblocked new node) transition back to 'queued'.
func (e *FlowEngine) AddNodes(ctx context.Context, runID string, nodes []NodeSpec, extraEdges []EdgeSpec) (out RunView, injectedLive bool, retErr error) {
	if verr := validateSafeToken("run id", runID); verr != nil {
		return RunView{}, false, verr
	}
	if len(nodes) == 0 {
		return RunView{}, false, fmt.Errorf("%w: AddNodes requires at least one node", ErrInvalidNodeSpec)
	}
	allowedKinds := e.registeredKinds()
	normNodes := make([]NodeSpec, len(nodes))
	newNodeSet := make(map[string]NodeSpec, len(nodes))
	for i, n := range nodes {
		if verr := validateSafeToken("node id", n.ID); verr != nil {
			return RunView{}, false, verr
		}
		if n.ProjectID != "" {
			if verr := validateSafeToken("project id", n.ProjectID); verr != nil {
				return RunView{}, false, verr
			}
		}
		if _, dup := newNodeSet[n.ID]; dup {
			return RunView{}, false, fmt.Errorf("%w: duplicate node id %q", ErrInvalidNodeSpec, n.ID)
		}
		kind := n.Kind
		if kind == "" {
			kind = NodeKindAgent
		}
		if !allowedKinds[kind] {
			return RunView{}, false, fmt.Errorf("%w: invalid node kind %q", ErrInvalidNodeSpec, n.Kind)
		}
		if n.Effort != "" && !config.IsValidEffortLevel(n.Effort) {
			return RunView{}, false, fmt.Errorf("%w: invalid effort %q on node %q", ErrInvalidNodeSpec, n.Effort, n.ID)
		}
		if n.FallbackEffort != "" && !config.IsValidEffortLevel(n.FallbackEffort) {
			return RunView{}, false, fmt.Errorf("%w: invalid fallback_effort %q on node %q", ErrInvalidNodeSpec, n.FallbackEffort, n.ID)
		}
		lockClass := n.LockClass
		if lockClass == "" {
			lockClass = "light"
		}
		norm := cloneNodeSpec(n)
		norm.Kind = kind
		norm.LockClass = lockClass
		norm.EngineID = strings.TrimSpace(norm.EngineID)
		norm.ModelID = strings.TrimSpace(norm.ModelID)
		norm.Effort = strings.TrimSpace(norm.Effort)
		norm.FallbackEngineID = strings.TrimSpace(norm.FallbackEngineID)
		norm.FallbackModelID = strings.TrimSpace(norm.FallbackModelID)
		norm.FallbackEffort = strings.TrimSpace(norm.FallbackEffort)
		normNodes[i] = norm
		newNodeSet[norm.ID] = norm
	}

	tx, err := e.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return RunView{}, false, fmt.Errorf("flow: begin AddNodes tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				retErr = errors.Join(retErr, fmt.Errorf("flow: rollback AddNodes tx: %w", rerr))
			}
		}
	}()

	var runStatus string
	var totalWaves int
	err = tx.QueryRowContext(ctx,
		`SELECT status, total_waves FROM flow_runs WHERE id = ?;`, runID,
	).Scan(&runStatus, &totalWaves)
	if errors.Is(err, sql.ErrNoRows) {
		return RunView{}, false, fmt.Errorf("%w: %s", ErrFlowRunNotFound, runID)
	}
	if err != nil {
		return RunView{}, false, fmt.Errorf("flow: query flow_run %s: %w", runID, err)
	}
	if runStatus == "cancelled" {
		return RunView{}, false, fmt.Errorf("%w: cannot add nodes to cancelled run %s", ErrInvalidNodeState, runID)
	}

	existingNodes, existingEdges, err := loadRunGraphTx(ctx, tx, runID)
	if err != nil {
		return RunView{}, false, err
	}

	for _, n := range normNodes {
		if _, exists := existingNodes[n.ID]; exists {
			return RunView{}, false, fmt.Errorf("%w: node id %q already exists in run %s", ErrInvalidNodeSpec, n.ID, runID)
		}
	}

	newEdges, newWaves, maxNewWave, parents, err := validateAndPlanAddedGraph(runID, existingNodes, existingEdges, normNodes, newNodeSet, extraEdges)
	if err != nil {
		return RunView{}, false, err
	}

	newTotalWaves := max(totalWaves, maxNewWave)
	if newTotalWaves > totalWaves {
		if _, err := tx.ExecContext(ctx,
			`UPDATE flow_runs SET total_waves = ? WHERE id = ?;`,
			newTotalWaves, runID,
		); err != nil {
			return RunView{}, false, fmt.Errorf("flow: update flow_runs.total_waves: %w", err)
		}
	}

	nowUnix := e.clock.Now().Unix()
	for _, n := range normNodes {
		var projPtr, repoPtr, resLockPtr sql.NullString
		if n.ProjectID != "" {
			projPtr = sql.NullString{String: n.ProjectID, Valid: true}
		}
		if n.RepoPath != "" {
			repoPtr = sql.NullString{String: n.RepoPath, Valid: true}
		}
		if n.ResourceLock != "" {
			resLockPtr = sql.NullString{String: n.ResourceLock, Valid: true}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO flow_nodes(
				id, run_id, wave_index, node_kind, project_id, repo_path, lock_class, resource_lock,
				title, prompt_spec, engine_id, model_id, effort,
				fallback_engine_id, fallback_model_id, fallback_effort,
				status, resolution_state, consecutive_gate_failures, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', ?, 0, ?);`,
			n.ID, runID, newWaves[n.ID], n.Kind, projPtr, repoPtr, n.LockClass, resLockPtr,
			n.Title, n.PromptSpec, n.EngineID, n.ModelID, n.Effort,
			n.FallbackEngineID, n.FallbackModelID, n.FallbackEffort,
			ResolutionUnresolved, nowUnix,
		); err != nil {
			// flow_nodes is keyed by (run_id, id); while a deployment still carries the legacy
			// single-column PRIMARY KEY on flow_nodes.id, cross-run reuse of a logical node id
			// surfaces as a raw UNIQUE violation. Map it to ErrInvalidNodeSpec so callers see a
			// stable validation error instead of a storage failure.
			if strings.Contains(err.Error(), "UNIQUE constraint failed: flow_nodes.id") {
				return RunView{}, false, fmt.Errorf("%w: node id %q already exists (run %s)", ErrInvalidNodeSpec, n.ID, runID)
			}
			return RunView{}, false, fmt.Errorf("flow: insert flow_node %s: %w", n.ID, err)
		}
		var argvJSON, envJSON string
		if len(n.Argv) > 0 {
			b, merr := json.Marshal(n.Argv)
			if merr != nil {
				return RunView{}, false, fmt.Errorf("flow: marshal argv for %s: %w", n.ID, merr)
			}
			argvJSON = string(b)
		}
		if len(n.Env) > 0 {
			b, merr := json.Marshal(n.Env)
			if merr != nil {
				return RunView{}, false, fmt.Errorf("flow: marshal env for %s: %w", n.ID, merr)
			}
			envJSON = string(b)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR REPLACE INTO flow_node_meta(run_id, node_id, backend, argv_json, env_json) VALUES (?, ?, ?, ?, ?);`,
			runID, n.ID, n.Backend, argvJSON, envJSON,
		); err != nil {
			return RunView{}, false, fmt.Errorf("flow: insert flow_node_meta %s: %w", n.ID, err)
		}
	}

	for _, edge := range newEdges {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO flow_edges(run_id, from_node_id, to_node_id) VALUES (?, ?, ?);`,
			runID, edge.From, edge.To,
		); err != nil {
			return RunView{}, false, fmt.Errorf("flow: insert flow_edge %s->%s: %w", edge.From, edge.To, err)
		}
	}

	shouldReopen := runStatus == "completed" ||
		(runStatus == "failed" && shouldReopenFailedRun(existingNodes, newNodeSet, parents))
	if shouldReopen {
		if _, err := tx.ExecContext(ctx,
			`UPDATE flow_runs SET status = 'queued', finished_at = NULL WHERE id = ?;`,
			runID,
		); err != nil {
			return RunView{}, false, fmt.Errorf("flow: reopen flow_run %s: %w", runID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return RunView{}, false, fmt.Errorf("flow: commit AddNodes tx: %w", err)
	}
	committed = true

	e.mu.Lock()
	for _, n := range normNodes {
		e.nodeMeta[nodeMetaKey(runID, n.ID)] = cloneNodeSpec(n)
	}
	ar := e.activeRuns[runID]
	var waitDone chan struct{}
	if ar != nil {
		ar.mu.Lock()
		if !ar.finalizing {
			for _, n := range normNodes {
				ar.nodes[n.ID] = cloneNodeSpec(n)
			}
			ar.pendingAdds = append(ar.pendingAdds, pendingAddBatch{
				nodes: cloneNodeSpecs(normNodes),
				edges: slices.Clone(newEdges),
				waves: maps.Clone(newWaves),
			})
			injectedLive = true
			ar.mu.Unlock()
			e.mu.Unlock()
			ar.signalWake()
		} else {
			waitDone = ar.done
			ar.mu.Unlock()
			e.mu.Unlock()
		}
	} else {
		e.mu.Unlock()
	}

	if waitDone != nil {
		select {
		case <-waitDone:
			if rerr := e.reopenFinalizedRunIfNeeded(ctx, runID, newNodeSet); rerr != nil {
				return RunView{}, false, rerr
			}
		case <-ctx.Done():
			return RunView{}, false, ctx.Err()
		}
	}

	e.publishFlowProgress(ctx, runID, fmt.Sprintf("flow %s added %d node(s)", runID, len(normNodes)))
	rv, err := e.GetRun(ctx, runID)
	if err != nil {
		return RunView{}, injectedLive, err
	}
	return rv, injectedLive, nil
}

func loadRunGraphTx(ctx context.Context, tx *sql.Tx, runID string) (map[string]existingNodeInfo, []EdgeSpec, error) {
	existingNodes := make(map[string]existingNodeInfo)
	nrows, err := tx.QueryContext(ctx,
		`SELECT id, wave_index, node_kind, status, resolution_state FROM flow_nodes WHERE run_id = ?;`,
		runID,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("flow: query existing nodes for %s: %w", runID, err)
	}
	for nrows.Next() {
		var info existingNodeInfo
		if serr := nrows.Scan(&info.id, &info.waveIndex, &info.kind, &info.status, &info.resolutionState); serr != nil {
			cerr := nrows.Close()
			return nil, nil, errors.Join(fmt.Errorf("flow: scan existing node: %w", serr), cerr)
		}
		existingNodes[info.id] = info
	}
	if rerr := nrows.Err(); rerr != nil {
		cerr := nrows.Close()
		return nil, nil, errors.Join(fmt.Errorf("flow: iterate existing nodes: %w", rerr), cerr)
	}
	if cerr := nrows.Close(); cerr != nil {
		return nil, nil, fmt.Errorf("flow: close existing node rows: %w", cerr)
	}

	var existingEdges []EdgeSpec
	erows, err := tx.QueryContext(ctx,
		`SELECT from_node_id, to_node_id FROM flow_edges WHERE run_id = ?;`,
		runID,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("flow: query existing edges for %s: %w", runID, err)
	}
	for erows.Next() {
		var es EdgeSpec
		if serr := erows.Scan(&es.From, &es.To); serr != nil {
			cerr := erows.Close()
			return nil, nil, errors.Join(fmt.Errorf("flow: scan existing edge: %w", serr), cerr)
		}
		existingEdges = append(existingEdges, es)
	}
	if rerr := erows.Err(); rerr != nil {
		cerr := erows.Close()
		return nil, nil, errors.Join(fmt.Errorf("flow: iterate existing edges: %w", rerr), cerr)
	}
	if cerr := erows.Close(); cerr != nil {
		return nil, nil, fmt.Errorf("flow: close existing edge rows: %w", cerr)
	}
	return existingNodes, existingEdges, nil
}

func validateAndPlanAddedGraph(
	runID string,
	existingNodes map[string]existingNodeInfo,
	existingEdges []EdgeSpec,
	normNodes []NodeSpec,
	newNodeSet map[string]NodeSpec,
	extraEdges []EdgeSpec,
) ([]EdgeSpec, map[string]int, int, map[string][]string, error) {
	newEdgeSeen := make(map[EdgeSpec]bool)
	var newEdges []EdgeSpec
	addNewEdge := func(from, to string) error {
		if _, ok := newNodeSet[to]; !ok {
			return fmt.Errorf("%w: edge %s -> %s cannot target non-new node %q", ErrInvalidNodeSpec, from, to, to)
		}
		_, fromExisting := existingNodes[from]
		_, fromNew := newNodeSet[from]
		if !fromExisting && !fromNew {
			return fmt.Errorf("%w: edge %s -> %s references unknown node %q in run %s", ErrInvalidNodeSpec, from, to, from, runID)
		}
		if from == to {
			return fmt.Errorf("%w: self-loop on node %q", ErrFlowCycleDetected, from)
		}
		es := EdgeSpec{From: from, To: to}
		if newEdgeSeen[es] {
			return nil
		}
		newEdgeSeen[es] = true
		newEdges = append(newEdges, es)
		return nil
	}
	for _, n := range normNodes {
		for _, dep := range n.DependsOn {
			if err := addNewEdge(dep, n.ID); err != nil {
				return nil, nil, 0, nil, err
			}
		}
	}
	for _, es := range extraEdges {
		if err := addNewEdge(es.From, es.To); err != nil {
			return nil, nil, 0, nil, err
		}
	}
	sort.Slice(newEdges, func(i, j int) bool {
		if newEdges[i].From != newEdges[j].From {
			return newEdges[i].From < newEdges[j].From
		}
		return newEdges[i].To < newEdges[j].To
	})

	totalCount := len(existingNodes) + len(normNodes)
	allNodes := make(map[string]bool, totalCount)
	inDeg := make(map[string]int, totalCount)
	adj := make(map[string][]string, totalCount)
	parents := make(map[string][]string, totalCount)
	for id := range existingNodes {
		allNodes[id] = true
		inDeg[id] = 0
	}
	for _, n := range normNodes {
		allNodes[n.ID] = true
		inDeg[n.ID] = 0
	}
	combinedEdgeSeen := make(map[EdgeSpec]bool, len(existingEdges)+len(newEdges))
	for _, es := range existingEdges {
		if !allNodes[es.From] || !allNodes[es.To] || combinedEdgeSeen[es] {
			continue
		}
		combinedEdgeSeen[es] = true
		adj[es.From] = append(adj[es.From], es.To)
		parents[es.To] = append(parents[es.To], es.From)
		inDeg[es.To]++
	}
	for _, es := range newEdges {
		if combinedEdgeSeen[es] {
			continue
		}
		combinedEdgeSeen[es] = true
		adj[es.From] = append(adj[es.From], es.To)
		parents[es.To] = append(parents[es.To], es.From)
		inDeg[es.To]++
	}

	for _, n := range normNodes {
		if n.Kind == NodeKindSelect && inDeg[n.ID] < 2 {
			return nil, nil, 0, nil, fmt.Errorf("%w: select node %s requires at least 2 upstream dependencies, got %d", ErrInvalidNodeSpec, n.ID, inDeg[n.ID])
		}
	}

	var queue []string
	for id, deg := range inDeg {
		sort.Strings(adj[id])
		if deg == 0 {
			queue = append(queue, id)
		}
	}
	sort.Strings(queue)

	wave := make(map[string]int, totalCount)
	for id, info := range existingNodes {
		wave[id] = max(1, info.waveIndex)
	}
	for _, n := range normNodes {
		wave[n.ID] = 1
	}

	visitedCount := 0
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		visitedCount++
		for _, v := range adj[u] {
			if _, isNew := newNodeSet[v]; isNew {
				if wave[u]+1 > wave[v] {
					wave[v] = wave[u] + 1
				}
			}
			inDeg[v]--
			if inDeg[v] == 0 {
				queue = append(queue, v)
				sort.Strings(queue)
			}
		}
	}
	if visitedCount != len(allNodes) {
		return nil, nil, 0, nil, fmt.Errorf("%w: resolved %d of %d nodes", ErrFlowCycleDetected, visitedCount, len(allNodes))
	}

	newWaves := make(map[string]int, len(normNodes))
	maxNewWave := 1
	for _, n := range normNodes {
		newWaves[n.ID] = wave[n.ID]
		if wave[n.ID] > maxNewWave {
			maxNewWave = wave[n.ID]
		}
	}
	return newEdges, newWaves, maxNewWave, parents, nil
}

func (e *FlowEngine) reopenFinalizedRunIfNeeded(ctx context.Context, runID string, newNodeSet map[string]NodeSpec) (retErr error) {
	tx, err := e.store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("flow: begin reopen finalized run tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				retErr = errors.Join(retErr, fmt.Errorf("flow: rollback reopen finalized run tx: %w", rerr))
			}
		}
	}()

	var status string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM flow_runs WHERE id = ?;`, runID).Scan(&status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("flow: query finalized run status %s: %w", runID, err)
	}
	shouldReopen := false
	switch status {
	case "completed":
		shouldReopen = true
	case "failed":
		allNodes, allEdges, lerr := loadRunGraphTx(ctx, tx, runID)
		if lerr != nil {
			return lerr
		}
		existingNodes := make(map[string]existingNodeInfo, len(allNodes))
		for id, info := range allNodes {
			if _, isNew := newNodeSet[id]; !isNew {
				existingNodes[id] = info
			}
		}
		parents := make(map[string][]string, len(allNodes))
		for _, es := range allEdges {
			parents[es.To] = append(parents[es.To], es.From)
		}
		shouldReopen = shouldReopenFailedRun(existingNodes, newNodeSet, parents)
	}
	if shouldReopen {
		if _, err := tx.ExecContext(ctx,
			`UPDATE flow_runs SET status = 'queued', finished_at = NULL WHERE id = ? AND status = ?;`,
			runID, status,
		); err != nil {
			return fmt.Errorf("flow: reopen finalized run %s: %w", runID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("flow: commit reopen finalized run tx: %w", err)
	}
	committed = true
	return nil
}
