package db

import (
	"context"
	crand "crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/oklog/ulid/v2"
)

const (
	// DefaultPeerMailboxMaxRoundTrips is the default per-pair round-trip cap for peer mailbox exchanges.
	DefaultPeerMailboxMaxRoundTrips = 3
	// MaxPeerMailboxRoundTrips is the hard upper bound for per-pair peer mailbox round-trips.
	MaxPeerMailboxRoundTrips = 50
	// DefaultPeerMailboxListLimit is the default page size for ListPeerMailboxMessages.
	DefaultPeerMailboxListLimit = 50
	// MaxPeerMailboxListLimit caps the page size for ListPeerMailboxMessages.
	MaxPeerMailboxListLimit = 200
	// MaxPeerMailboxBodyBytes caps a single peer mailbox message body at 16 KiB.
	MaxPeerMailboxBodyBytes = 16384
)

// PeerMailboxMessage represents one persisted peer mailbox message between two nodes in a Flow run.
type PeerMailboxMessage struct {
	ID         string `json:"id"`
	RunID      string `json:"run_id"`
	FromNodeID string `json:"from_node_id"`
	ToNodeID   string `json:"to_node_id"`
	RoundTrip  int    `json:"round_trip"`
	Verdict    string `json:"verdict,omitempty"`
	Body       string `json:"body"`
	CreatedAt  int64  `json:"created_at"`
}

// PeerMailboxAuditEvent optionally attaches an audit event to be inserted atomically inside the
// same BEGIN IMMEDIATE writer transaction as flow_mailbox_messages.
// When Build is provided, it is invoked inside the writer transaction with the finalized message
// (monotonic ID, computed RoundTrip, normalized Verdict, CreatedAt) and the session's turn_seq
// (>= 1). Otherwise Event is inserted directly. On commit, EventSeq and Event are populated for
// post-commit notification.
type PeerMailboxAuditEvent struct {
	SessionID string
	Build     func(msg PeerMailboxMessage, turnSeq int) (EventRecord, error)
	Event     EventRecord
	EventSeq  int64
}

// IsValidPeerMailboxVerdict reports whether verdict is an allowed normalized peer mailbox verdict.
func IsValidPeerMailboxVerdict(verdict string) bool {
	switch verdict {
	case "", "GO", "CONDITIONAL_GO", "NO_GO":
		return true
	default:
		return false
	}
}

func isActiveFlowMailboxStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "queued", "running":
		return true
	default:
		return false
	}
}

// nextPeerMailboxULIDTx generates a strictly monotonically increasing ULID while holding the
// serialized BEGIN IMMEDIATE writer transaction and the store ULID mutex, ensuring committed IDs
// never invert relative to SQLite commit order (even within the same millisecond or across DB
// reopens under a non-advancing clock).
func (s *Store) nextPeerMailboxULIDTx(ctx context.Context, tx *sql.Tx) (string, error) {
	s.peerMailboxULIDMu.Lock()
	defer s.peerMailboxULIDMu.Unlock()

	if s.peerMailboxULIDEntropy == nil {
		s.peerMailboxULIDEntropy = ulid.Monotonic(crand.Reader, 0)
	}
	ms := ulid.Timestamp(s.clock.Now())
	if ms < s.peerMailboxULIDLastMs {
		ms = s.peerMailboxULIDLastMs
	}

	var maxExisting string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), '') FROM flow_mailbox_messages;`).Scan(&maxExisting); err != nil {
		return "", fmt.Errorf("db: query max peer mailbox id: %w", err)
	}
	if maxExisting != "" {
		if prev, perr := ulid.ParseStrict(maxExisting); perr == nil && prev.Time() > ms {
			ms = prev.Time()
		}
	}

	id, err := ulid.New(ms, s.peerMailboxULIDEntropy)
	if err != nil {
		if errors.Is(err, ulid.ErrMonotonicOverflow) {
			ms++
			id, err = ulid.New(ms, s.peerMailboxULIDEntropy)
		}
		if err != nil {
			return "", fmt.Errorf("db: generate monotonic peer mailbox ulid: %w", err)
		}
	}
	if maxExisting != "" && id.String() <= maxExisting {
		if prev, perr := ulid.ParseStrict(maxExisting); perr == nil {
			if prev.Time()+1 > ms {
				ms = prev.Time() + 1
			} else {
				ms++
			}
			id, err = ulid.New(ms, s.peerMailboxULIDEntropy)
			if err != nil {
				return "", fmt.Errorf("db: advance monotonic peer mailbox ulid: %w", err)
			}
		}
	}
	s.peerMailboxULIDLastMs = ms
	return id.String(), nil
}

// InsertPeerMailboxMessage atomically computes the unordered-pair {from_node_id, to_node_id}
// 1-based round-trip count inside a BEGIN IMMEDIATE writer transaction, generates a monotonic
// ULID inside that serialized transaction when msg.ID is empty, enforces
// round_trip <= maxRoundTrips (defaulting to DefaultPeerMailboxMaxRoundTrips when 0, capped at
// MaxPeerMailboxRoundTrips), persists the message, and optionally inserts an audit event in the
// same transaction. Any rejection or audit failure rolls back the entire transaction with zero
// rows persisted.
func (s *Store) InsertPeerMailboxMessage(ctx context.Context, msg PeerMailboxMessage, maxRoundTrips int, audit ...*PeerMailboxAuditEvent) (out PeerMailboxMessage, retErr error) {
	if s == nil || s.writer == nil {
		return PeerMailboxMessage{}, errors.New("db: nil store")
	}
	if len(audit) > 1 {
		return PeerMailboxMessage{}, fmt.Errorf("%w: at most one audit event may be attached", ErrInvalidPeerMailboxMessage)
	}
	var auditSpec *PeerMailboxAuditEvent
	if len(audit) == 1 {
		auditSpec = audit[0]
	}

	msg.RunID = strings.TrimSpace(msg.RunID)
	msg.FromNodeID = strings.TrimSpace(msg.FromNodeID)
	msg.ToNodeID = strings.TrimSpace(msg.ToNodeID)
	msg.Verdict = strings.ToUpper(strings.TrimSpace(msg.Verdict))
	msg.ID = strings.TrimSpace(msg.ID)

	if msg.RunID == "" {
		return PeerMailboxMessage{}, fmt.Errorf("%w: run_id is required", ErrInvalidPeerMailboxMessage)
	}
	if msg.FromNodeID == "" || msg.ToNodeID == "" {
		return PeerMailboxMessage{}, fmt.Errorf("%w: from_node_id and to_node_id are required", ErrInvalidPeerMailboxMessage)
	}
	if msg.FromNodeID == msg.ToNodeID {
		return PeerMailboxMessage{}, fmt.Errorf("%w: from_node_id and to_node_id must differ", ErrInvalidPeerMailboxMessage)
	}
	if !IsValidPeerMailboxVerdict(msg.Verdict) {
		return PeerMailboxMessage{}, fmt.Errorf("%w: unsupported verdict %q", ErrInvalidPeerMailboxMessage, msg.Verdict)
	}
	if !utf8.ValidString(msg.Body) {
		return PeerMailboxMessage{}, fmt.Errorf("%w: body must be valid UTF-8", ErrInvalidPeerMailboxMessage)
	}
	if strings.TrimSpace(msg.Body) == "" {
		return PeerMailboxMessage{}, fmt.Errorf("%w: body must be non-empty", ErrInvalidPeerMailboxMessage)
	}
	if len(msg.Body) > MaxPeerMailboxBodyBytes {
		return PeerMailboxMessage{}, fmt.Errorf("%w: body exceeds %d bytes", ErrInvalidPeerMailboxMessage, MaxPeerMailboxBodyBytes)
	}
	if maxRoundTrips < 0 || maxRoundTrips > MaxPeerMailboxRoundTrips {
		return PeerMailboxMessage{}, fmt.Errorf("%w: max_round_trips %d out of range [0, %d]", ErrInvalidPeerMailboxMessage, maxRoundTrips, MaxPeerMailboxRoundTrips)
	}
	if maxRoundTrips == 0 {
		maxRoundTrips = DefaultPeerMailboxMaxRoundTrips
	}

	// s.writer is opened with _txlock=immediate and MaxOpenConns(1), so BeginTx acquires
	// an immediate SQLite write lock (BEGIN IMMEDIATE) that serializes concurrent sends.
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return PeerMailboxMessage{}, fmt.Errorf("db: begin InsertPeerMailboxMessage tx: %w", err)
	}
	defer rollbackInto(tx, &retErr)

	var runStatus string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM flow_runs WHERE id = ?;`, msg.RunID).Scan(&runStatus); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return PeerMailboxMessage{}, fmt.Errorf("%w: %s", ErrFlowRunNotFound, msg.RunID)
		}
		return PeerMailboxMessage{}, fmt.Errorf("db: query flow_run status for %s: %w", msg.RunID, err)
	}
	if !isActiveFlowMailboxStatus(runStatus) {
		return PeerMailboxMessage{}, fmt.Errorf("%w: flow run %s has terminal status %q", ErrPeerMailboxInactiveState, msg.RunID, runStatus)
	}

	for _, nodeCheck := range []struct {
		label  string
		nodeID string
	}{
		{"sender", msg.FromNodeID},
		{"recipient", msg.ToNodeID},
	} {
		var nodeStatus string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM flow_nodes WHERE run_id = ? AND id = ?;`, msg.RunID, nodeCheck.nodeID).Scan(&nodeStatus); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return PeerMailboxMessage{}, fmt.Errorf("%w: (%s, %s)", ErrFlowNodeNotFound, msg.RunID, nodeCheck.nodeID)
			}
			return PeerMailboxMessage{}, fmt.Errorf("db: query %s node status (%s, %s): %w", nodeCheck.label, msg.RunID, nodeCheck.nodeID, err)
		}
		if !isActiveFlowMailboxStatus(nodeStatus) {
			return PeerMailboxMessage{}, fmt.Errorf("%w: %s node (%s, %s) has terminal status %q", ErrPeerMailboxInactiveState, nodeCheck.label, msg.RunID, nodeCheck.nodeID, nodeStatus)
		}
	}

	var sameDirCount, maxPairRT int
	if err := tx.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN from_node_id = ? AND to_node_id = ? THEN 1 ELSE 0 END), 0),
			COALESCE(MAX(round_trip), 0)
		FROM flow_mailbox_messages
		WHERE run_id = ?
		  AND ((from_node_id = ? AND to_node_id = ?) OR (from_node_id = ? AND to_node_id = ?));`,
		msg.FromNodeID, msg.ToNodeID,
		msg.RunID,
		msg.FromNodeID, msg.ToNodeID,
		msg.ToNodeID, msg.FromNodeID,
	).Scan(&sameDirCount, &maxPairRT); err != nil {
		return PeerMailboxMessage{}, fmt.Errorf("db: count peer mailbox round trips: %w", err)
	}

	roundTrip := sameDirCount + 1
	if maxPairRT > roundTrip {
		roundTrip = maxPairRT
	}
	if roundTrip > maxRoundTrips {
		return PeerMailboxMessage{}, fmt.Errorf("%w: pair {%s, %s} round_trip %d exceeds max %d",
			ErrPeerRoundTripCapExceeded, msg.FromNodeID, msg.ToNodeID, roundTrip, maxRoundTrips)
	}
	msg.RoundTrip = roundTrip

	if msg.CreatedAt <= 0 {
		msg.CreatedAt = s.clock.Now().Unix()
	}
	if msg.ID == "" {
		id, uerr := s.nextPeerMailboxULIDTx(ctx, tx)
		if uerr != nil {
			return PeerMailboxMessage{}, uerr
		}
		msg.ID = id
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO flow_mailbox_messages (
			id, run_id, from_node_id, to_node_id, round_trip, verdict, body, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?);`,
		msg.ID, msg.RunID, msg.FromNodeID, msg.ToNodeID, msg.RoundTrip, msg.Verdict, msg.Body, msg.CreatedAt,
	); err != nil {
		return PeerMailboxMessage{}, fmt.Errorf("db: insert flow_mailbox_messages %s: %w", msg.ID, err)
	}

	var (
		auditSeq int64
		auditEv  EventRecord
	)
	if auditSpec != nil {
		sessionID := strings.TrimSpace(auditSpec.SessionID)
		if sessionID == "" {
			sessionID = strings.TrimSpace(auditSpec.Event.SessionID)
		}
		turnSeq := 1
		if sessionID != "" {
			var storedTurnCount int
			if qerr := tx.QueryRowContext(ctx, `SELECT turn_count FROM sessions WHERE id = ?;`, sessionID).Scan(&storedTurnCount); qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
				return PeerMailboxMessage{}, fmt.Errorf("db: query session turn_count for peer mailbox audit: %w", qerr)
			} else if qerr == nil && storedTurnCount > 0 {
				turnSeq = storedTurnCount
			}
		}
		if auditSpec.Build != nil {
			built, berr := auditSpec.Build(msg, turnSeq)
			if berr != nil {
				return PeerMailboxMessage{}, berr
			}
			auditEv = built
		} else {
			auditEv = auditSpec.Event
			if auditEv.SessionID == "" {
				auditEv.SessionID = sessionID
			}
			if auditEv.TurnSeq <= 0 {
				auditEv.TurnSeq = turnSeq
			}
			if auditEv.CreatedAt <= 0 {
				auditEv.CreatedAt = msg.CreatedAt
			}
		}
		seq, ierr := s.InsertEventTx(ctx, tx, auditEv)
		if ierr != nil {
			return PeerMailboxMessage{}, fmt.Errorf("db: insert peer mailbox audit event: %w", ierr)
		}
		auditSeq = seq
	}

	if err := tx.Commit(); err != nil {
		return PeerMailboxMessage{}, fmt.Errorf("db: commit InsertPeerMailboxMessage tx: %w", err)
	}
	if auditSpec != nil {
		auditSpec.EventSeq = auditSeq
		auditSpec.Event = auditEv
	}
	return msg, nil
}

// ListPeerMailboxMessages returns messages addressed to (runID, toNodeID) ordered by id ASC.
// When sinceID is non-empty, only messages with id > sinceID are returned.
func (s *Store) ListPeerMailboxMessages(ctx context.Context, runID, toNodeID, sinceID string, limit int) ([]PeerMailboxMessage, error) {
	if s == nil || s.reader == nil {
		return nil, errors.New("db: nil store")
	}
	runID = strings.TrimSpace(runID)
	toNodeID = strings.TrimSpace(toNodeID)
	sinceID = strings.TrimSpace(sinceID)
	if runID == "" || toNodeID == "" {
		return nil, fmt.Errorf("%w: run_id and to_node_id are required", ErrInvalidPeerMailboxMessage)
	}
	if limit <= 0 {
		limit = DefaultPeerMailboxListLimit
	}
	if limit > MaxPeerMailboxListLimit {
		limit = MaxPeerMailboxListLimit
	}

	var (
		query string
		args  []any
	)
	if sinceID != "" {
		query = `
			SELECT id, run_id, from_node_id, to_node_id, round_trip, verdict, body, created_at
			FROM flow_mailbox_messages
			WHERE run_id = ? AND to_node_id = ? AND id > ?
			ORDER BY id ASC
			LIMIT ?;`
		args = []any{runID, toNodeID, sinceID, limit}
	} else {
		query = `
			SELECT id, run_id, from_node_id, to_node_id, round_trip, verdict, body, created_at
			FROM flow_mailbox_messages
			WHERE run_id = ? AND to_node_id = ?
			ORDER BY id ASC
			LIMIT ?;`
		args = []any{runID, toNodeID, limit}
	}

	rows, err := s.reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("db: list flow_mailbox_messages: %w", err)
	}
	out := make([]PeerMailboxMessage, 0)
	for rows.Next() {
		var m PeerMailboxMessage
		if serr := rows.Scan(&m.ID, &m.RunID, &m.FromNodeID, &m.ToNodeID, &m.RoundTrip, &m.Verdict, &m.Body, &m.CreatedAt); serr != nil {
			if cerr := rows.Close(); cerr != nil {
				return nil, errors.Join(fmt.Errorf("db: scan flow_mailbox_messages: %w", serr), cerr)
			}
			return nil, fmt.Errorf("db: scan flow_mailbox_messages: %w", serr)
		}
		out = append(out, m)
	}
	if rerr := rows.Err(); rerr != nil {
		if cerr := rows.Close(); cerr != nil {
			return nil, errors.Join(fmt.Errorf("db: iterate flow_mailbox_messages: %w", rerr), cerr)
		}
		return nil, fmt.Errorf("db: iterate flow_mailbox_messages: %w", rerr)
	}
	if cerr := rows.Close(); cerr != nil {
		return nil, fmt.Errorf("db: close flow_mailbox_messages rows: %w", cerr)
	}
	return out, nil
}
