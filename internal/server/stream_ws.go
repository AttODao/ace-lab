package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/coder/websocket"
)

type notifyEventAlias = notify.Event

// ActiveWSClients returns the number of currently tracked WebSocket connections.
func (s *Server) ActiveWSClients() int {
	s.wsMu.Lock()
	defer s.wsMu.Unlock()
	return len(s.wsClients)
}

// BroadcastReconnectHint concurrently notifies all active WebSocket clients and closes them
// with StatusGoingAway before graceful shutdown.
func (s *Server) BroadcastReconnectHint(retryMS int) {
	payload, err := json.Marshal(map[string]any{
		"type":     "reconnect_hint",
		"retry_ms": retryMS,
	})
	if err != nil {
		s.reportErr(fmt.Errorf("server: marshal reconnect_hint: %w", err))
		return
	}
	s.wsMu.Lock()
	conns := make([]*websocket.Conn, 0, len(s.wsClients))
	for c := range s.wsClients {
		conns = append(conns, c)
	}
	s.wsMu.Unlock()
	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Add(1)
		go func(conn *websocket.Conn) {
			defer wg.Done()
			wctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			if werr := conn.Write(wctx, websocket.MessageText, payload); werr != nil && !isBenignDisconnectErr(werr) {
				s.reportErr(werr)
			}
			cancel()
			if cerr := conn.Close(websocket.StatusGoingAway, "server shutting down"); cerr != nil && !isBenignDisconnectErr(cerr) {
				s.reportErr(cerr)
			}
		}(c)
	}
	wg.Wait()
}

func (s *Server) trackWS(c *websocket.Conn) {
	s.wsMu.Lock()
	s.wsClients[c] = struct{}{}
	s.wsMu.Unlock()
}

func (s *Server) untrackWS(c *websocket.Conn) {
	s.wsMu.Lock()
	delete(s.wsClients, c)
	s.wsMu.Unlock()
}

type streamEventFrame struct {
	Type      string `json:"type"`
	Seq       int64  `json:"seq"`
	SessionID string `json:"session_id"`
	TurnSeq   int    `json:"turn_seq"`
	Layer     int    `json:"layer"`
	Kind      string `json:"kind"`
	Summary   string `json:"summary"`
	Payload   string `json:"payload,omitempty"`
	CreatedAt int64  `json:"created_at"`
}

func (s *Server) handleStreamWS(w http.ResponseWriter, r *http.Request) {
	afterSeq, err := parseAfterSeq(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}

	// Subscribe BEFORE websocket.Accept and BEFORE taking the SQLite snapshot so events
	// published during upgrade, snapshot replay, or onReplaySnapshot are buffered seamlessly
	// with zero gaps and zero duplicates.
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		if !s.isAllowedOriginForRequest(origin, r) {
			writeJSONError(w, http.StatusForbidden, "origin_rejected", "cross-origin WebSocket request rejected")
			return
		}
	}

	principal := authPrincipalFromContext(r.Context())
	filterSessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
	if principal != nil && principal.SessionID != "" {
		if filterSessionID != "" && filterSessionID != principal.SessionID {
			writeJSONError(w, http.StatusForbidden, "session_scope_mismatch", "ticket/token is bound to a different session")
			return
		}
		filterSessionID = principal.SessionID
	}

	sub := s.bus.Subscribe(s.streamBufSize)
	defer sub.Close()

	var patterns []string
	if len(s.allowedOrigins) > 0 {
		patterns = append([]string(nil), s.allowedOriginPatterns...)
	} else if host := strings.ToLower(strings.TrimSpace(r.Host)); host != "" && isLoopbackHost(host) {
		scheme := "http"
		if s.requestIsHTTPS(r) {
			scheme = "https"
		}
		patterns = []string{scheme + "://" + host}
	}
	acceptOpts := &websocket.AcceptOptions{OriginPatterns: patterns}
	conn, err := websocket.Accept(w, r, acceptOpts)
	if err != nil {
		s.reportErr(fmt.Errorf("server: ws accept: %w", err))
		return
	}
	s.trackWS(conn)
	defer func() {
		s.untrackWS(conn)
		if cerr := conn.CloseNow(); cerr != nil && !isBenignDisconnectErr(cerr) {
			s.reportErr(cerr)
		}
	}()

	ctx := conn.CloseRead(r.Context())

	const replayPageSize = 500
	cursor := afterSeq
	snapshotMaxSeq := afterSeq
	var snapshot []eventView
	for {
		batch, qerr := s.queryEventsAfter(ctx, cursor, replayPageSize)
		if qerr != nil {
			if cerr := conn.Close(websocket.StatusInternalError, "snapshot query failed"); cerr != nil && !isBenignDisconnectErr(cerr) {
				s.reportErr(cerr)
			}
			return
		}
		for _, ev := range batch {
			snapshot = append(snapshot, ev)
			if ev.Seq > snapshotMaxSeq {
				snapshotMaxSeq = ev.Seq
			}
		}
		if len(batch) < replayPageSize {
			break
		}
		cursor = batch[len(batch)-1].Seq
	}

	// Deterministic overlap test hook fired strictly between SQLite snapshot and live loop entry.
	if s.onReplaySnapshot != nil {
		s.onReplaySnapshot()
	}

	for _, ev := range snapshot {
		if filterSessionID != "" && ev.SessionID != filterSessionID {
			continue
		}
		if werr := s.writeWSJSON(ctx, conn, streamEventFrame{
			Type:      "event",
			Seq:       ev.Seq,
			SessionID: ev.SessionID,
			TurnSeq:   ev.TurnSeq,
			Layer:     ev.Layer,
			Kind:      ev.Kind,
			Summary:   ev.SummaryText,
			Payload:   ev.PayloadJSON,
			CreatedAt: ev.CreatedAt,
		}); werr != nil {
			if ctx.Err() == nil && errors.Is(werr, context.DeadlineExceeded) {
				if cerr := conn.Close(websocket.StatusPolicyViolation, "slow consumer write timeout"); cerr != nil && !isBenignDisconnectErr(cerr) {
					s.reportErr(cerr)
				}
			}
			return
		}
	}

	if s.onStreamSubscribed != nil {
		s.onStreamSubscribed()
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.bgCtx.Done():
			return
		case ev, ok := <-sub.C():
			if !ok {
				status := websocket.StatusNormalClosure
				reason := "stream closed"
				if sub.Evicted() {
					status = websocket.StatusPolicyViolation
					reason = "slow consumer evicted"
				}
				if cerr := conn.Close(status, reason); cerr != nil && !isBenignDisconnectErr(cerr) {
					s.reportErr(cerr)
				}
				return
			}
			// Deduplicate strictly against snapshotMaxSeq (never advancing on live frames)
			// so out-of-order concurrent live commits are never dropped.
			if ev.Seq > 0 && ev.Seq <= snapshotMaxSeq {
				continue
			}
			if filterSessionID != "" && ev.SessionID != filterSessionID {
				continue
			}
			frameType := "event"
			if ev.Seq == 0 && ev.Kind == "stream_delta" {
				frameType = "stream_delta"
			} else if ev.Seq == 0 && ev.Kind == "swarm_member_delta" {
				frameType = "swarm_member_delta"
			} else if ev.Seq == 0 && ev.Kind == "warning" {
				frameType = "warning"
			}
			if werr := s.writeWSJSON(ctx, conn, streamEventFrame{
				Type:      frameType,
				Seq:       ev.Seq,
				SessionID: ev.SessionID,
				TurnSeq:   ev.TurnSeq,
				Layer:     ev.Layer,
				Kind:      ev.Kind,
				Summary:   ev.Summary,
				Payload:   ev.Payload,
				CreatedAt: ev.CreatedAt,
			}); werr != nil {
				if ctx.Err() == nil && errors.Is(werr, context.DeadlineExceeded) {
					if cerr := conn.Close(websocket.StatusPolicyViolation, "slow consumer write timeout"); cerr != nil && !isBenignDisconnectErr(cerr) {
						s.reportErr(cerr)
					}
				}
				return
			}
		}
	}
}

func (s *Server) writeWSJSON(ctx context.Context, conn *websocket.Conn, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, s.streamWriteTimeout)
	defer cancel()
	return conn.Write(wctx, websocket.MessageText, data)
}

func (s *Server) recordAndPublishEvent(ctx context.Context, ev db.EventRecord) (int64, error) {
	if ev.CreatedAt == 0 {
		ev.CreatedAt = s.clock.Now().Unix()
	}
	ev.SummaryText = procutil.TruncateUTF8Bytes(ev.SummaryText, db.MaxEventSummaryBytes)
	seq, err := s.store.InsertEvent(ctx, ev)
	if err != nil {
		return 0, err
	}
	payload := ""
	if ev.PayloadJSON != nil {
		payload = *ev.PayloadJSON
	}
	s.bus.Publish(notifyEventFromRecord(seq, ev.SessionID, ev.TurnSeq, ev.Layer, ev.Kind, ev.SummaryText, payload, ev.CreatedAt))
	return seq, nil
}

func (s *Server) resolveOutbox(ctx context.Context, upsertKey string) (int64, error) {
	if s.outbox != nil {
		return s.outbox.Resolve(ctx, upsertKey)
	}
	res, err := s.store.Writer().ExecContext(ctx,
		`UPDATE outbox_notifications SET resolved_at = ? WHERE external_upsert_key = ? AND resolved_at IS NULL;`,
		s.clock.Now().Unix(), upsertKey,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Server) latestEventSeq(ctx context.Context, sessionID string) int64 {
	var seq int64
	if err := s.store.Reader().QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) FROM events WHERE session_id = ?;`,
		sessionID,
	).Scan(&seq); err != nil {
		s.reportErr(err)
		return 0
	}
	return seq
}

func (s *Server) publishEventsAfter(ctx context.Context, sessionID string, afterSeq int64) {
	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT seq, session_id, turn_seq, layer, kind, summary_text, COALESCE(payload_json, ''), COALESCE(payload_blob_sha256, ''), created_at
		FROM events
		WHERE session_id = ? AND seq > ?
		ORDER BY seq ASC;`,
		sessionID, afterSeq,
	)
	if err != nil {
		s.reportErr(err)
		return
	}
	type scannedEvent struct {
		ev      notifyEventAlias
		blobSHA string
	}
	var events []scannedEvent
	for rows.Next() {
		var item scannedEvent
		if serr := rows.Scan(&item.ev.Seq, &item.ev.SessionID, &item.ev.TurnSeq, &item.ev.Layer, &item.ev.Kind, &item.ev.Summary, &item.ev.Payload, &item.blobSHA, &item.ev.CreatedAt); serr != nil {
			s.reportErr(errors.Join(serr, rows.Close()))
			return
		}
		events = append(events, item)
	}
	if rerr := rows.Err(); rerr != nil {
		s.reportErr(errors.Join(rerr, rows.Close()))
		return
	}
	if cerr := rows.Close(); cerr != nil {
		s.reportErr(cerr)
		return
	}
	for _, item := range events {
		if item.ev.Kind == "assistant_message" {
			var payloadJSON, payloadBlobSHA *string
			if item.ev.Payload != "" {
				pj := item.ev.Payload
				payloadJSON = &pj
			}
			if item.blobSHA != "" {
				sha := item.blobSHA
				payloadBlobSHA = &sha
			}
			item.ev.Summary = s.hydrateAssistantText(ctx, item.ev.Summary, payloadJSON, payloadBlobSHA)
		}
		s.bus.Publish(item.ev)
	}
}

func notifyEventFromRecord(seq int64, sessionID string, turnSeq, layer int, kind, summary, payload string, createdAt int64) notifyEventAlias {
	return notifyEventAlias{
		Seq:       seq,
		SessionID: sessionID,
		TurnSeq:   turnSeq,
		Layer:     layer,
		Kind:      kind,
		Summary:   summary,
		Payload:   payload,
		CreatedAt: createdAt,
	}
}
