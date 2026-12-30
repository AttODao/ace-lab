package gate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/db"
	"github.com/AttODao/ace-lab/internal/notify"
	"github.com/AttODao/ace-lab/internal/procutil"
	"github.com/oklog/ulid/v2"
)

var safePreApplyRefRE = regexp.MustCompile(`^[A-Za-z0-9._/:@+-]+$`)

// ValidatePreApplyRef enforces strict single-token safety for {pre_apply_ref} rollback substitution.
func ValidatePreApplyRef(ref string) error {
	if ref == "" {
		return fmt.Errorf("%w: empty ref", ErrUnsafePreApplyRef)
	}
	if strings.HasPrefix(ref, "-") {
		return fmt.Errorf("%w: leading '-' forbidden", ErrUnsafePreApplyRef)
	}
	if strings.Contains(ref, "..") {
		return fmt.Errorf("%w: '..' forbidden", ErrUnsafePreApplyRef)
	}
	if !safePreApplyRefRE.MatchString(ref) {
		return fmt.Errorf("%w: invalid characters in %q", ErrUnsafePreApplyRef, ref)
	}
	return nil
}

// ProbeOutcome records the execution result of one [[post_apply_probes]] entry.
type ProbeOutcome struct {
	Name               string `json:"name"`
	PreApplyRef        string `json:"pre_apply_ref"`
	VerificationStatus string `json:"verification_status"` // "passed" | "rolled_back" | "failed"
	HandoffCardID      string `json:"handoff_card_id,omitempty"`
	Error              string `json:"error,omitempty"`
}

// RunPostApplyProbe executes pre_capture_cmd -> apply_cmd -> probe_cmd (bounded by timeout_sec)
// and safely validates {pre_apply_ref} before invoking rollback_cmd.
func (g *GateRunner) RunPostApplyProbe(
	ctx context.Context,
	sessionID, worktreePath string,
	probe config.PostApplyProbeSpec,
) (ProbeOutcome, string, error) {
	return g.runPostApplyProbe(ctx, sessionID, 0, worktreePath, probe, nil)
}

func (g *GateRunner) runPostApplyProbe(
	ctx context.Context,
	sessionID string,
	turnSeq int,
	worktreePath string,
	probe config.PostApplyProbeSpec,
	onProbeStarted func(probeName string, pid int),
) (ProbeOutcome, string, error) {
	po := ProbeOutcome{Name: probe.Name}

	// Step 1: capture pre_apply_ref. Strip at most a single trailing CRLF/LF so embedded
	// newline injection attempts ("v1\ntouch /tmp/pwn") remain intact and are rejected.
	preOut := runShellProcess(ctx, ulid.Make().String(), worktreePath, []string{"sh", "-lc", probe.PreCaptureCmd}, g.clock, 0, 0, DefaultExecCancelGrace, nil, nil, nil, false)
	if preOut.Status != ExecStatusPassed {
		po.VerificationStatus = "failed"
		po.Error = fmt.Sprintf("pre_capture_cmd failed (exit %d): %s", preOut.ExitCode, strings.TrimSpace(preOut.Stderr))
		cardID := g.emitProbeHandoffCard(ctx, sessionID, turnSeq, probe.Name, "", po.Error)
		po.HandoffCardID = cardID
		return po, cardID, errors.New(po.Error)
	}
	preRef := strings.TrimSuffix(preOut.Output, "\n")
	preRef = strings.TrimSuffix(preRef, "\r")
	po.PreApplyRef = preRef

	// Validate {pre_apply_ref} unconditionally before any apply/probe/rollback execution.
	if verr := ValidatePreApplyRef(preRef); verr != nil {
		po.VerificationStatus = "failed"
		po.Error = verr.Error()
		cardID := g.emitProbeHandoffCard(ctx, sessionID, turnSeq, probe.Name, preRef, "unsafe pre_apply_ref rejected before rollback execution: "+verr.Error())
		po.HandoffCardID = cardID
		return po, cardID, verr
	}

	// Step 2: apply_cmd.
	if strings.TrimSpace(probe.ApplyCmd) != "" {
		appOut := runShellProcess(ctx, ulid.Make().String(), worktreePath, []string{"sh", "-lc", probe.ApplyCmd}, g.clock, 0, 0, DefaultExecCancelGrace, nil, nil, nil, false)
		if appOut.Status != ExecStatusPassed {
			po.VerificationStatus = "failed"
			po.Error = fmt.Sprintf("apply_cmd failed (exit %d): %s", appOut.ExitCode, strings.TrimSpace(appOut.Stderr))
			cardID := g.emitProbeHandoffCard(ctx, sessionID, turnSeq, probe.Name, preRef, po.Error)
			po.HandoffCardID = cardID
			return po, cardID, errors.New(po.Error)
		}
	}

	// Step 3: probe_cmd with clock-driven timeout_sec and PGID enforcement.
	timeoutSec := probe.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 30
	}
	var startedCB func(int)
	if onProbeStarted != nil {
		startedCB = func(pid int) { onProbeStarted(probe.Name, pid) }
	}
	pOut := runShellProcess(
		ctx,
		ulid.Make().String(),
		worktreePath,
		[]string{"sh", "-lc", probe.ProbeCmd},
		g.clock,
		0,
		time.Duration(timeoutSec)*time.Second,
		DefaultExecCancelGrace,
		startedCB,
		nil,
		nil,
		false,
	)
	if pOut.Status == ExecStatusPassed {
		po.VerificationStatus = "passed"
		return po, "", nil
	}

	probeReason := fmt.Sprintf("probe_cmd failed (status=%s exit=%d)", pOut.Status, pOut.ExitCode)
	if errors.Is(pOut.Err, context.DeadlineExceeded) {
		probeReason = fmt.Sprintf("probe_cmd timed out after %ds", timeoutSec)
	}

	// Step 4: rollback_cmd using strictly validated single-token {pre_apply_ref} with bounded timeout.
	rollbackCmd := strings.ReplaceAll(probe.RollbackCmd, "{pre_apply_ref}", preRef)
	rbCtx, rbCancel := context.WithTimeout(context.Background(), time.Duration(timeoutSec)*time.Second)
	defer rbCancel()
	rbOut := runShellProcess(rbCtx, ulid.Make().String(), worktreePath, []string{"sh", "-lc", rollbackCmd}, config.RealClock{}, 0, 0, DefaultExecCancelGrace, nil, nil, nil, false)
	if rbOut.Status == ExecStatusPassed {
		po.VerificationStatus = "rolled_back"
		po.Error = probeReason + "; rolled back to " + preRef
		if g.store != nil && sessionID != "" {
			payloadBytes, merr := json.Marshal(struct {
				Kind        string `json:"kind"`
				Probe       string `json:"probe"`
				PreApplyRef string `json:"pre_apply_ref"`
				Reason      string `json:"reason"`
			}{
				Kind:        "post_apply_rollback",
				Probe:       probe.Name,
				PreApplyRef: preRef,
				Reason:      probeReason,
			})
			if merr != nil {
				return po, "", errors.Join(errors.New(po.Error), fmt.Errorf("gate: marshal post_apply_rollback payload: %w", merr))
			}
			payloadStr := string(payloadBytes)
			summary := procutil.TruncateUTF8Bytes(
				fmt.Sprintf("post_apply_probe %s rolled back to %s: %s", probe.Name, preRef, probeReason),
				db.MaxEventSummaryBytes,
			)
			nowUnix := g.clock.Now().Unix()
			seq, ierr := g.store.InsertEvent(rbCtx, db.EventRecord{
				SessionID:         sessionID,
				TurnSeq:           turnSeq,
				Layer:             1,
				Kind:              "probe_result",
				SummaryText:       summary,
				ErrorOrCmdExcerpt: probeReason,
				PayloadJSON:       &payloadStr,
				CreatedAt:         nowUnix,
			})
			if ierr != nil && !errors.Is(ierr, db.ErrSessionNotFound) {
				return po, "", errors.Join(errors.New(po.Error), fmt.Errorf("gate: insert post_apply_rollback event: %w", ierr))
			}
			if ierr == nil && g.bus != nil {
				g.bus.Publish(notify.Event{
					Seq:       seq,
					SessionID: sessionID,
					TurnSeq:   turnSeq,
					Layer:     1,
					Kind:      "probe_result",
					Summary:   summary,
					Payload:   payloadStr,
					CreatedAt: nowUnix,
				})
			}
		}
		return po, "", errors.New(po.Error)
	}

	po.VerificationStatus = "failed"
	po.Error = fmt.Sprintf("%s; rollback_cmd failed (exit %d) for ref %s", probeReason, rbOut.ExitCode, preRef)
	cardID := g.emitProbeHandoffCard(ctx, sessionID, turnSeq, probe.Name, preRef, po.Error)
	po.HandoffCardID = cardID
	return po, cardID, errors.New(po.Error)
}

type probeQuickReply struct {
	ID             string `json:"id"`
	Label          string `json:"label"`
	ReplyText      string `json:"reply_text"`
	Intent         string `json:"intent"`
	ActionMode     string `json:"action_mode"`
	RunVerifyProbe bool   `json:"run_verify_probe"`
}

type probeHandoffCardPayload struct {
	CardID       string            `json:"card_id"`
	Title        string            `json:"title"`
	Reason       string            `json:"reason"`
	QuickReplies []probeQuickReply `json:"quick_replies"`
}

// insertHandoffCardWithBlobRefsTx inserts a pending handoff card and synchronizes its blob_refs
// ledger rows from the free-form card_json payload inside the same writer transaction, so CAS
// blobs referenced anywhere in the card payload are never garbage collected.
func insertHandoffCardWithBlobRefsTx(ctx context.Context, store *db.Store, cardID, sessionID, cardJSON string, createdAt int64) (retErr error) {
	tx, err := store.Writer().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("gate: begin handoff card tx: %w", err)
	}
	defer func() {
		if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
			retErr = errors.Join(retErr, fmt.Errorf("gate: rollback handoff card tx: %w", rerr))
		}
	}()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO handoff_cards(id, session_id, status, card_json, created_at) VALUES (?, ?, 'pending', ?, ?);`,
		cardID, sessionID, cardJSON, createdAt,
	); err != nil {
		return fmt.Errorf("gate: insert handoff card %s: %w", cardID, err)
	}
	if serr := db.SyncBlobRefsTx(ctx, tx, db.BlobRefOwnerHandoffCard, cardID, []string{cardJSON}, createdAt); serr != nil {
		return serr
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("gate: commit handoff card tx: %w", err)
	}
	return nil
}

func (g *GateRunner) emitProbeHandoffCard(ctx context.Context, sessionID string, turnSeq int, probeName, preApplyRef, reason string) string {
	cardID := ulid.Make().String()
	nowUnix := g.clock.Now().Unix()
	title := procutil.TruncateRunes(fmt.Sprintf("Post-apply probe %s requires manual recovery", probeName), 120)
	payload := probeHandoffCardPayload{
		CardID: cardID,
		Title:  title,
		Reason: reason,
		QuickReplies: []probeQuickReply{
			{
				ID:             "recovered",
				Label:          "Recovered",
				ReplyText:      "Manual recovery completed for ref " + preApplyRef,
				Intent:         "confirm",
				ActionMode:     "send",
				RunVerifyProbe: false,
			},
			{
				ID:             "hold",
				Label:          "Hold",
				ReplyText:      "Pause session for manual inspection.",
				Intent:         "defer",
				ActionMode:     "send",
				RunVerifyProbe: false,
			},
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	if g.store != nil && sessionID != "" {
		if err := insertHandoffCardWithBlobRefsTx(ctx, g.store, cardID, sessionID, string(raw), nowUnix); err != nil {
			return ""
		}
		payloadStr := string(raw)
		if _, err := g.store.InsertEvent(ctx, db.EventRecord{
			SessionID:   sessionID,
			TurnSeq:     turnSeq,
			Layer:       1,
			Kind:        "handoff_card",
			SummaryText: title,
			PayloadJSON: &payloadStr,
			CreatedAt:   nowUnix,
		}); err != nil {
			return cardID
		}
		g.setSessionAttention(ctx, sessionID, "handoff", reason)
	}
	if g.outbox != nil {
		var sidPtr *string
		if sessionID != "" {
			s := sessionID
			sidPtr = &s
		}
		// handoff_cards.card_json and events.payload_json keep the raw card payload, but the
		// outbox carries a self-describing notification envelope for sink renderers.
		envelope, merr := json.Marshal(map[string]any{
			"type":    "handoff",
			"kind":    "question",
			"source":  "ace-lab",
			"title":   title,
			"summary": reason,
			"body":    reason,
			"card":    payload,
		})
		if merr != nil {
			return cardID
		}
		if _, _, err := g.outbox.Enqueue(ctx, notify.EnqueueParams{
			EventDedupKey:     "handoff:" + cardID,
			ExternalUpsertKey: "session:" + sessionID,
			Tier:              1,
			SessionID:         sidPtr,
			PayloadJSON:       string(envelope),
		}); err != nil {
			return cardID
		}
	}
	if g.bus != nil {
		g.bus.Publish(notify.Event{
			SessionID: sessionID,
			Kind:      "handoff",
			Summary:   reason,
			Payload:   string(raw),
			CreatedAt: nowUnix,
		})
	}
	return cardID
}
