package migrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

type flowRunRow struct {
	runID      string
	sessionID  sql.NullString
	project    sql.NullString
	title      sql.NullString
	repoPath   sql.NullString
	baseRef    sql.NullString
	status     sql.NullString
	createdAt  sql.NullFloat64
	updatedAt  sql.NullFloat64
	finishedAt sql.NullFloat64
}

type flowNodeRow struct {
	nodeID     string
	runID      sql.NullString
	project    sql.NullString
	title      sql.NullString
	kind       sql.NullString
	adapter    sql.NullString
	modelHint  sql.NullString
	status     sql.NullString
	startedAt  sql.NullFloat64
	finishedAt sql.NullFloat64
	updatedAt  sql.NullFloat64
	metaJSON   sql.NullString
}

type flowEdgeRow struct {
	srcNodeID string
	dstNodeID string
	runID     string
	edgeKind  sql.NullString
}

type flowEventRow struct {
	eventID     string
	runID       sql.NullString
	nodeID      sql.NullString
	ts          sql.NullFloat64
	kind        sql.NullString
	payloadJSON string
}

type kanbanTaskRow struct {
	id              string
	title           sql.NullString
	body            sql.NullString
	assignee        sql.NullString
	status          sql.NullString
	createdAt       sql.NullInt64
	rawJSON         string
	runsJSON        string
	commentsJSON    string
	eventsJSON      string
	linksJSON       string
	attachmentsJSON string
}

func readRunsDB(ctx context.Context, runsDB *sql.DB) ([]flowRunRow, []flowNodeRow, []flowEdgeRow, []flowEventRow, error) {
	runs, err := readFlowRunsTable(ctx, runsDB)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	nodes, err := readFlowNodesTable(ctx, runsDB)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	edges, err := readFlowEdgesTable(ctx, runsDB)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	events, err := readFlowEventsTable(ctx, runsDB)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return runs, nodes, edges, events, nil
}

func readFlowRunsTable(ctx context.Context, runsDB *sql.DB) ([]flowRunRow, error) {
	ok, err := tableExists(ctx, runsDB, "runs")
	if err != nil || !ok {
		return nil, err
	}
	cols, cerr := tableColumns(ctx, runsDB, "runs")
	if cerr != nil {
		return nil, cerr
	}
	q := fmt.Sprintf(`
		SELECT %s, %s, %s, %s, %s, %s, %s, %s, %s, %s
		FROM runs
		ORDER BY %s ASC;`,
		colExpr(cols, "run_id", "NULL"),
		colExpr(cols, "session_id", "NULL"),
		colExpr(cols, "project", "NULL"),
		colExpr(cols, "title", "NULL"),
		colExpr(cols, "repo_path", "NULL"),
		colExpr(cols, "base_ref", "NULL"),
		colExpr(cols, "status", "NULL"),
		colExpr(cols, "created_at", "NULL"),
		colExpr(cols, "updated_at", "NULL"),
		colExpr(cols, "finished_at", "NULL"),
		colExpr(cols, "run_id", "rowid"),
	)
	rows, qerr := runsDB.QueryContext(ctx, q)
	if qerr != nil {
		return nil, fmt.Errorf("migrate: query runs.db runs: %w", qerr)
	}
	var runs []flowRunRow
	for rows.Next() {
		var r flowRunRow
		var runID sql.NullString
		if serr := rows.Scan(&runID, &r.sessionID, &r.project, &r.title, &r.repoPath, &r.baseRef, &r.status, &r.createdAt, &r.updatedAt, &r.finishedAt); serr != nil {
			cerr2 := rows.Close()
			return nil, errors.Join(fmt.Errorf("migrate: scan flow run: %w", serr), cerr2)
		}
		if !runID.Valid || strings.TrimSpace(runID.String) == "" {
			continue
		}
		r.runID = runID.String
		r.createdAt = sanitizeNullFloat(r.createdAt)
		r.updatedAt = sanitizeNullFloat(r.updatedAt)
		r.finishedAt = sanitizeNullFloat(r.finishedAt)
		runs = append(runs, r)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr2 := rows.Close()
		return nil, errors.Join(fmt.Errorf("migrate: iterate flow runs: %w", rerr), cerr2)
	}
	if cerr2 := rows.Close(); cerr2 != nil {
		return nil, fmt.Errorf("migrate: close flow runs rows: %w", cerr2)
	}
	return runs, nil
}

func readFlowNodesTable(ctx context.Context, runsDB *sql.DB) ([]flowNodeRow, error) {
	ok, err := tableExists(ctx, runsDB, "nodes")
	if err != nil || !ok {
		return nil, err
	}
	cols, cerr := tableColumns(ctx, runsDB, "nodes")
	if cerr != nil {
		return nil, cerr
	}
	q := fmt.Sprintf(`
		SELECT %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s
		FROM nodes
		ORDER BY %s ASC;`,
		colExpr(cols, "node_id", "NULL"),
		colExpr(cols, "run_id", "NULL"),
		colExpr(cols, "project", "NULL"),
		colExpr(cols, "title", "NULL"),
		colExpr(cols, "kind", "NULL"),
		colExpr(cols, "adapter", "NULL"),
		colExpr(cols, "model_hint", "NULL"),
		colExpr(cols, "status", "NULL"),
		colExpr(cols, "started_at", "NULL"),
		colExpr(cols, "finished_at", "NULL"),
		colExpr(cols, "updated_at", "NULL"),
		colExpr(cols, "meta_json", "NULL"),
		colExpr(cols, "node_id", "rowid"),
	)
	rows, qerr := runsDB.QueryContext(ctx, q)
	if qerr != nil {
		return nil, fmt.Errorf("migrate: query runs.db nodes: %w", qerr)
	}
	var nodes []flowNodeRow
	for rows.Next() {
		var n flowNodeRow
		var nodeID sql.NullString
		if serr := rows.Scan(&nodeID, &n.runID, &n.project, &n.title, &n.kind, &n.adapter, &n.modelHint, &n.status, &n.startedAt, &n.finishedAt, &n.updatedAt, &n.metaJSON); serr != nil {
			cerr2 := rows.Close()
			return nil, errors.Join(fmt.Errorf("migrate: scan flow node: %w", serr), cerr2)
		}
		if !nodeID.Valid || strings.TrimSpace(nodeID.String) == "" {
			continue
		}
		n.nodeID = nodeID.String
		n.startedAt = sanitizeNullFloat(n.startedAt)
		n.finishedAt = sanitizeNullFloat(n.finishedAt)
		n.updatedAt = sanitizeNullFloat(n.updatedAt)
		nodes = append(nodes, n)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr2 := rows.Close()
		return nil, errors.Join(fmt.Errorf("migrate: iterate flow nodes: %w", rerr), cerr2)
	}
	if cerr2 := rows.Close(); cerr2 != nil {
		return nil, fmt.Errorf("migrate: close flow nodes rows: %w", cerr2)
	}
	return nodes, nil
}

func readFlowEdgesTable(ctx context.Context, runsDB *sql.DB) ([]flowEdgeRow, error) {
	ok, err := tableExists(ctx, runsDB, "edges")
	if err != nil || !ok {
		return nil, err
	}
	cols, cerr := tableColumns(ctx, runsDB, "edges")
	if cerr != nil {
		return nil, cerr
	}
	q := fmt.Sprintf(`
		SELECT %s, %s, %s, %s
		FROM edges
		ORDER BY %s ASC, %s ASC, %s ASC;`,
		colExpr(cols, "src_node_id", "NULL"),
		colExpr(cols, "dst_node_id", "NULL"),
		colExpr(cols, "run_id", "NULL"),
		colExpr(cols, "edge_kind", "NULL"),
		colExpr(cols, "run_id", "rowid"),
		colExpr(cols, "src_node_id", "rowid"),
		colExpr(cols, "dst_node_id", "rowid"),
	)
	rows, qerr := runsDB.QueryContext(ctx, q)
	if qerr != nil {
		return nil, fmt.Errorf("migrate: query runs.db edges: %w", qerr)
	}
	var edges []flowEdgeRow
	for rows.Next() {
		var e flowEdgeRow
		var srcNodeID, dstNodeID, runID sql.NullString
		if serr := rows.Scan(&srcNodeID, &dstNodeID, &runID, &e.edgeKind); serr != nil {
			cerr2 := rows.Close()
			return nil, errors.Join(fmt.Errorf("migrate: scan flow edge: %w", serr), cerr2)
		}
		if !srcNodeID.Valid || strings.TrimSpace(srcNodeID.String) == "" ||
			!dstNodeID.Valid || strings.TrimSpace(dstNodeID.String) == "" ||
			!runID.Valid || strings.TrimSpace(runID.String) == "" {
			continue
		}
		e.srcNodeID = srcNodeID.String
		e.dstNodeID = dstNodeID.String
		e.runID = runID.String
		edges = append(edges, e)
	}
	if rerr := rows.Err(); rerr != nil {
		cerr2 := rows.Close()
		return nil, errors.Join(fmt.Errorf("migrate: iterate flow edges: %w", rerr), cerr2)
	}
	if cerr2 := rows.Close(); cerr2 != nil {
		return nil, fmt.Errorf("migrate: close flow edges rows: %w", cerr2)
	}
	return edges, nil
}

func readFlowEventsTable(ctx context.Context, runsDB *sql.DB) ([]flowEventRow, error) {
	ok, err := tableExists(ctx, runsDB, "events")
	if err != nil || !ok {
		return nil, err
	}
	rawRows, rerr := readTableAsMaps(ctx, runsDB, "events")
	if rerr != nil {
		return nil, rerr
	}
	seenEventIDs := make(map[string]bool, len(rawRows))
	for _, m := range rawRows {
		if id := strings.TrimSpace(anyToString(m["event_id"])); id != "" {
			seenEventIDs[id] = true
		}
	}
	var events []flowEventRow
	synthCounter := 1
	for _, m := range rawRows {
		evID := strings.TrimSpace(anyToString(m["event_id"]))
		if evID == "" {
			for {
				cand := fmt.Sprintf("evt-%d", synthCounter)
				synthCounter++
				if !seenEventIDs[cand] {
					evID = cand
					seenEventIDs[evID] = true
					break
				}
			}
		}
		encoded, merr := json.Marshal(m)
		if merr != nil {
			return nil, fmt.Errorf("migrate: marshal flow event %s: %w", evID, merr)
		}
		events = append(events, flowEventRow{
			eventID:     evID,
			runID:       anyToNullString(m["run_id"]),
			nodeID:      anyToNullString(m["node_id"]),
			ts:          anyToNullFloat(m["ts"]),
			kind:        anyToNullString(m["kind"]),
			payloadJSON: string(encoded),
		})
	}
	sort.Slice(events, func(i, j int) bool {
		return events[i].eventID < events[j].eventID
	})
	return events, nil
}

func readKanbanDB(ctx context.Context, kanbanDB *sql.DB) ([]kanbanTaskRow, error) {
	ok, err := tableExists(ctx, kanbanDB, "tasks")
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}

	taskMaps, err := readTableAsMaps(ctx, kanbanDB, "tasks")
	if err != nil {
		return nil, err
	}
	related := make(map[string]map[string][]map[string]any)
	for _, tbl := range []string{"task_runs", "task_comments", "task_events", "task_links", "task_attachments"} {
		exists, terr := tableExists(ctx, kanbanDB, tbl)
		if terr != nil {
			return nil, terr
		}
		if !exists {
			continue
		}
		tblRows, rerr := readTableAsMaps(ctx, kanbanDB, tbl)
		if rerr != nil {
			return nil, rerr
		}
		grouped := make(map[string][]map[string]any)
		for _, row := range tblRows {
			tid := strings.TrimSpace(anyToString(row["task_id"]))
			if tid == "" {
				continue
			}
			grouped[tid] = append(grouped[tid], row)
		}
		related[tbl] = grouped
	}

	var out []kanbanTaskRow
	for _, m := range taskMaps {
		id := strings.TrimSpace(anyToString(m["id"]))
		if id == "" {
			continue
		}
		title := anyToNullString(m["title"])
		body := anyToNullString(m["body"])
		description := anyToNullString(m["description"])
		hasRelated := len(related["task_runs"][id]) > 0 ||
			len(related["task_comments"][id]) > 0 ||
			len(related["task_events"][id]) > 0 ||
			len(related["task_links"][id]) > 0 ||
			len(related["task_attachments"][id]) > 0
		if strings.TrimSpace(title.String) == "" &&
			strings.TrimSpace(body.String) == "" &&
			strings.TrimSpace(description.String) == "" &&
			!hasRelated {
			continue
		}
		rawJSON, merr := json.Marshal(m)
		if merr != nil {
			return nil, fmt.Errorf("migrate: marshal kanban task %s: %w", id, merr)
		}
		runsJSON, err := marshalRelated(related["task_runs"][id])
		if err != nil {
			return nil, err
		}
		commentsJSON, err := marshalRelated(related["task_comments"][id])
		if err != nil {
			return nil, err
		}
		eventsJSON, err := marshalRelated(related["task_events"][id])
		if err != nil {
			return nil, err
		}
		linksJSON, err := marshalRelated(related["task_links"][id])
		if err != nil {
			return nil, err
		}
		attachmentsJSON, err := marshalRelated(related["task_attachments"][id])
		if err != nil {
			return nil, err
		}
		out = append(out, kanbanTaskRow{
			id:              id,
			title:           title,
			body:            body,
			assignee:        anyToNullString(m["assignee"]),
			status:          anyToNullString(m["status"]),
			createdAt:       anyToNullInt(m["created_at"]),
			rawJSON:         string(rawJSON),
			runsJSON:        runsJSON,
			commentsJSON:    commentsJSON,
			eventsJSON:      eventsJSON,
			linksJSON:       linksJSON,
			attachmentsJSON: attachmentsJSON,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].id < out[j].id
	})
	return out, nil
}
