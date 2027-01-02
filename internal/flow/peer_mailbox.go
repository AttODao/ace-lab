package flow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/procutil"
)

var (
	// ErrPeerMailboxUnauthorized is returned when callerSessionID does not match the
	// persisted flow_nodes.worker_session_id for the authenticated flow node.
	ErrPeerMailboxUnauthorized = errors.New("flow: peer mailbox caller session mismatch")
	// ErrPeerMailboxInvalid is returned when a peer mailbox request fails input validation.
	ErrPeerMailboxInvalid = errors.New("flow: invalid peer mailbox request")
	// ErrPeerRoundTripCapExceeded aliases db.ErrPeerRoundTripCapExceeded for callers.
	ErrPeerRoundTripCapExceeded = db.ErrPeerRoundTripCapExceeded
)

func isActivePeerMailboxStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "queued", "running":
		return true
	default:
		return false
	}
}

// SendPeerMessage validates caller session authorization, peer node membership, UTF-8 / invisible
// Unicode safety, size bounds, secret scrubbing, and verdict normalization, persists the message
// atomically under the pair round-trip cap, and records a peer_mailbox_message audit event.
// Any rejection fails closed with zero database writes.
func (e *FlowEngine) SendPeerMessage(
	ctx context.Context,
	callerSessionID, runID, fromNodeID, toNodeID, verdict, body string,
	maxRoundTrips int,
) (db.PeerMailboxMessage, error) {
	if e == nil || e.store == nil {
		return db.PeerMailboxMessage{}, errors.New("flow: nil flow engine")
	}
	callerSessionID = strings.TrimSpace(callerSessionID)
	runID = strings.TrimSpace(runID)
	fromNodeID = strings.TrimSpace(fromNodeID)
	toNodeID = strings.TrimSpace(toNodeID)

	if callerSessionID == "" {
		return db.PeerMailboxMessage{}, fmt.Errorf("%w: empty caller session id", ErrPeerMailboxUnauthorized)
	}
	if runID == "" || fromNodeID == "" || toNodeID == "" {
		return db.PeerMailboxMessage{}, fmt.Errorf("%w: run_id, from_node_id, and to_node_id are required", ErrPeerMailboxInvalid)
	}
	if fromNodeID == toNodeID {
		return db.PeerMailboxMessage{}, fmt.Errorf("%w: cannot send peer message to self (%s)", ErrPeerMailboxInvalid, fromNodeID)
	}
	if !utf8.ValidString(body) {
		return db.PeerMailboxMessage{}, fmt.Errorf("%w: body must be valid UTF-8", ErrPeerMailboxInvalid)
	}
	if rep := procutil.InspectInvisibleUnicode(body); rep.Count > 0 {
		return db.PeerMailboxMessage{}, fmt.Errorf("%w: body contains %d disallowed invisible unicode rune(s) (%s)",
			ErrPeerMailboxInvalid, rep.Count, strings.Join(rep.Categories, ","))
	}
	if strings.TrimSpace(body) == "" {
		return db.PeerMailboxMessage{}, fmt.Errorf("%w: body must be non-empty", ErrPeerMailboxInvalid)
	}
	if len(body) > db.MaxPeerMailboxBodyBytes {
		return db.PeerMailboxMessage{}, fmt.Errorf("%w: body exceeds %d bytes", ErrPeerMailboxInvalid, db.MaxPeerMailboxBodyBytes)
	}
	scrubbed := procutil.ScrubSecrets(body)
	if strings.TrimSpace(scrubbed) == "" {
		return db.PeerMailboxMessage{}, fmt.Errorf("%w: body must be non-empty after scrubbing", ErrPeerMailboxInvalid)
	}
	if len(scrubbed) > db.MaxPeerMailboxBodyBytes {
		return db.PeerMailboxMessage{}, fmt.Errorf("%w: scrubbed body exceeds %d bytes", ErrPeerMailboxInvalid, db.MaxPeerMailboxBodyBytes)
	}

	normVerdict := strings.ToUpper(strings.TrimSpace(verdict))
	if !db.IsValidPeerMailboxVerdict(normVerdict) {
		return db.PeerMailboxMessage{}, fmt.Errorf("%w: unsupported verdict %q", ErrPeerMailboxInvalid, verdict)
	}
	if maxRoundTrips < 0 || maxRoundTrips > db.MaxPeerMailboxRoundTrips {
		return db.PeerMailboxMessage{}, fmt.Errorf("%w: max_round_trips must be between 0 and %d, got %d",
			ErrPeerMailboxInvalid, db.MaxPeerMailboxRoundTrips, maxRoundTrips)
	}

	rv, err := e.GetRun(ctx, runID)
	if err != nil {
		return db.PeerMailboxMessage{}, err
	}
	var (
		fromNode    NodeView
		toNode      NodeView
		hasFromNode bool
		hasToNode   bool
	)
	for _, nv := range rv.Nodes {
		if nv.ID == fromNodeID {
			fromNode = nv
			hasFromNode = true
		}
		if nv.ID == toNodeID {
			toNode = nv
			hasToNode = true
		}
	}
	if !hasFromNode {
		return db.PeerMailboxMessage{}, fmt.Errorf("%w: %s", ErrFlowNodeNotFound, fromNodeID)
	}
	if !hasToNode {
		return db.PeerMailboxMessage{}, fmt.Errorf("%w: %s", ErrFlowNodeNotFound, toNodeID)
	}
	if fromNode.WorkerSessionID == nil || strings.TrimSpace(*fromNode.WorkerSessionID) != callerSessionID {
		return db.PeerMailboxMessage{}, fmt.Errorf("%w: caller session %q does not own node (%s, %s)",
			ErrPeerMailboxUnauthorized, callerSessionID, runID, fromNodeID)
	}
	if !isActivePeerMailboxStatus(rv.Status) {
		return db.PeerMailboxMessage{}, fmt.Errorf("%w: flow run %s is in terminal status %q",
			ErrInvalidNodeState, runID, rv.Status)
	}
	if !isActivePeerMailboxStatus(fromNode.Status) {
		return db.PeerMailboxMessage{}, fmt.Errorf("%w: sender node (%s, %s) is in terminal status %q",
			ErrInvalidNodeState, runID, fromNodeID, fromNode.Status)
	}
	if !isActivePeerMailboxStatus(toNode.Status) {
		return db.PeerMailboxMessage{}, fmt.Errorf("%w: recipient node (%s, %s) is in terminal status %q",
			ErrInvalidNodeState, runID, toNodeID, toNode.Status)
	}

	effectiveMaxRT := maxRoundTrips
	if effectiveMaxRT == 0 {
		if rv.MaxPeerRoundTrips > 0 {
			effectiveMaxRT = rv.MaxPeerRoundTrips
			if effectiveMaxRT > db.MaxPeerMailboxRoundTrips {
				effectiveMaxRT = db.MaxPeerMailboxRoundTrips
			}
		} else {
			effectiveMaxRT = db.DefaultPeerMailboxMaxRoundTrips
		}
	}

	nowUnix := e.clock.Now().Unix()
	auditSpec := &db.PeerMailboxAuditEvent{
		SessionID: callerSessionID,
		Build: func(msg db.PeerMailboxMessage, turnSeq int) (db.EventRecord, error) {
			return buildPeerMailboxAuditEventRecord(callerSessionID, turnSeq, msg)
		},
	}
	persisted, err := e.store.InsertPeerMailboxMessage(ctx, db.PeerMailboxMessage{
		RunID:      runID,
		FromNodeID: fromNodeID,
		ToNodeID:   toNodeID,
		Verdict:    normVerdict,
		Body:       scrubbed,
		CreatedAt:  nowUnix,
	}, effectiveMaxRT, auditSpec)
	if err != nil {
		if errors.Is(err, db.ErrPeerMailboxInactiveState) {
			return db.PeerMailboxMessage{}, fmt.Errorf("%w: %v", ErrInvalidNodeState, err)
		}
		return db.PeerMailboxMessage{}, err
	}

	if e.bus != nil && auditSpec.EventSeq > 0 {
		payloadStr := ""
		if auditSpec.Event.PayloadJSON != nil {
			payloadStr = *auditSpec.Event.PayloadJSON
		}
		e.bus.Publish(notify.Event{
			Seq:       auditSpec.EventSeq,
			SessionID: auditSpec.Event.SessionID,
			TurnSeq:   auditSpec.Event.TurnSeq,
			Layer:     auditSpec.Event.Layer,
			Kind:      auditSpec.Event.Kind,
			Summary:   auditSpec.Event.SummaryText,
			Payload:   payloadStr,
			CreatedAt: auditSpec.Event.CreatedAt,
		})
	}
	return persisted, nil
}

// ReadPeerMailbox authorizes callerSessionID against flow_nodes.worker_session_id for
// (runID, nodeID), verifies active run and reader node states, and returns inbox messages
// addressed to that node ordered by id ASC.
func (e *FlowEngine) ReadPeerMailbox(
	ctx context.Context,
	callerSessionID, runID, nodeID, sinceID string,
	limit int,
) ([]db.PeerMailboxMessage, error) {
	if e == nil || e.store == nil {
		return nil, errors.New("flow: nil flow engine")
	}
	callerSessionID = strings.TrimSpace(callerSessionID)
	runID = strings.TrimSpace(runID)
	nodeID = strings.TrimSpace(nodeID)
	sinceID = strings.TrimSpace(sinceID)

	if callerSessionID == "" {
		return nil, fmt.Errorf("%w: empty caller session id", ErrPeerMailboxUnauthorized)
	}
	if runID == "" || nodeID == "" {
		return nil, fmt.Errorf("%w: run_id and node_id are required", ErrPeerMailboxInvalid)
	}
	rv, err := e.GetRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	var (
		readerNode NodeView
		found      bool
	)
	for _, nv := range rv.Nodes {
		if nv.ID == nodeID {
			readerNode = nv
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("%w: %s", ErrFlowNodeNotFound, nodeID)
	}
	if readerNode.WorkerSessionID == nil || strings.TrimSpace(*readerNode.WorkerSessionID) != callerSessionID {
		return nil, fmt.Errorf("%w: caller session %q does not own node (%s, %s)",
			ErrPeerMailboxUnauthorized, callerSessionID, runID, nodeID)
	}
	if !isActivePeerMailboxStatus(rv.Status) {
		return nil, fmt.Errorf("%w: flow run %s is in terminal status %q",
			ErrInvalidNodeState, runID, rv.Status)
	}
	if !isActivePeerMailboxStatus(readerNode.Status) {
		return nil, fmt.Errorf("%w: reader node (%s, %s) is in terminal status %q",
			ErrInvalidNodeState, runID, nodeID, readerNode.Status)
	}
	return e.store.ListPeerMailboxMessages(ctx, runID, nodeID, sinceID, limit)
}

func buildPeerMailboxAuditEventRecord(sessionID string, turnSeq int, msg db.PeerMailboxMessage) (db.EventRecord, error) {
	payloadBytes, err := json.Marshal(struct {
		ID         string `json:"id"`
		RunID      string `json:"run_id"`
		FromNodeID string `json:"from_node_id"`
		ToNodeID   string `json:"to_node_id"`
		RoundTrip  int    `json:"round_trip"`
		Verdict    string `json:"verdict,omitempty"`
		BodyBytes  int    `json:"body_bytes"`
		CreatedAt  int64  `json:"created_at"`
	}{
		ID:         msg.ID,
		RunID:      msg.RunID,
		FromNodeID: msg.FromNodeID,
		ToNodeID:   msg.ToNodeID,
		RoundTrip:  msg.RoundTrip,
		Verdict:    msg.Verdict,
		BodyBytes:  len(msg.Body),
		CreatedAt:  msg.CreatedAt,
	})
	if err != nil {
		return db.EventRecord{}, fmt.Errorf("flow: marshal peer_mailbox_message payload: %w", err)
	}
	payloadStr := string(payloadBytes)
	verdictPart := ""
	if msg.Verdict != "" {
		verdictPart = " verdict=" + msg.Verdict
	}
	preview := procutil.TruncateUTF8Bytes(strings.TrimSpace(msg.Body), 256)
	summary := procutil.TruncateUTF8Bytes(
		fmt.Sprintf("peer mailbox %s -> %s (round_trip=%d%s): %s", msg.FromNodeID, msg.ToNodeID, msg.RoundTrip, verdictPart, preview),
		db.MaxEventSummaryBytes,
	)

	return db.EventRecord{
		SessionID:   sessionID,
		TurnSeq:     turnSeq,
		Layer:       2,
		Kind:        "peer_mailbox_message",
		SummaryText: summary,
		PayloadJSON: &payloadStr,
		CreatedAt:   msg.CreatedAt,
	}, nil
}
