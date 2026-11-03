package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/korjavin/chekky/internal/corrections"
)

const MaxCorrectionAttempts = 3

type CorrectionClaim struct {
	EventID int64
	Token   string
	// True only when durable capture/latest extraction is terminal without a
	// useful baseline. Finish with clarification/failed; do not call an interpreter
	// with a fabricated blank snapshot. Pending recognition is never claimed.
	BaselineUnavailable bool
}

// CorrectionOutcome is a private durable decision/output intent. Exactly one
// exists per event. Key is based on event/revision, never question/summary text.
// NoCorrection and Failed are silent; Unresolved uses the runtime's fixed guidance.
type CorrectionOutcome struct {
	EventID           int64
	SourceID          *int64
	ChatID, MessageID int64
	Revision          *int64
	Kind              string
	Question          *string
	Evidence          InterpretationEvidence
	DeliveryState     DeliveryState
	DeliveryToken     string
	AttemptedAt       *time.Time
	DeliveryReason    DeliveryReason
}

func (o CorrectionOutcome) Key() string {
	if o.Revision != nil {
		return fmt.Sprintf("correction:%d:revision:%d", o.EventID, *o.Revision)
	}
	return fmt.Sprintf("correction:%d:outcome", o.EventID)
}

const correctionOutcomeColumns = `o.event_id,e.source_id,e.chat_id,e.message_id,o.revision,o.kind,o.question,o.version,o.raw_interpretation,o.delivery_state,o.delivery_token,o.attempted_at,o.delivery_reason`

func scanCorrectionOutcome(row receiptScanner) (CorrectionOutcome, error) {
	var o CorrectionOutcome
	var token *string
	var attempted *int64
	e := row.Scan(&o.EventID, &o.SourceID, &o.ChatID, &o.MessageID, &o.Revision, &o.Kind, &o.Question, &o.Evidence.Version, &o.Evidence.Raw, &o.DeliveryState, &token, &attempted, &o.DeliveryReason)
	if token != nil {
		o.DeliveryToken = *token
	}
	if attempted != nil {
		t := time.UnixMicro(*attempted).UTC()
		o.AttemptedAt = &t
	}
	return o, e
}
func readCorrectionOutcome(ctx context.Context, db sourceReader, eventID int64) (CorrectionOutcome, error) {
	return scanCorrectionOutcome(db.QueryRowContext(ctx, `SELECT `+correctionOutcomeColumns+` FROM correction_outcomes o JOIN correction_events e ON e.id=o.event_id WHERE o.event_id=?`, eventID))
}

func (s *Store) CorrectionOutcome(ctx context.Context, eventID int64) (CorrectionOutcome, error) {
	o, e := readCorrectionOutcome(ctx, s.db, eventID)
	return o, lookupError(ctx, e, ErrWorkNotFound)
}

// ClaimNextCorrection serializes each source in durable intake order. Pending
// recognition does not spend an interpreter attempt. Terminal capture/extraction
// without a useful result is claimable for clarification/operator failure, with
// BaselineUnavailable=true. Expired claims can be
// reclaimed up to three attempts; exhausted interrupted work becomes silent
// failed, never a user mistake. Lease bounds are (0,10min]. No provider is called.
func (s *Store) ClaimNextCorrection(ctx context.Context, now, leaseUntil time.Time) (*CorrectionClaim, error) {
	if !validWorkTime(now) || !validWorkTime(leaseUntil) || !leaseUntil.After(now) || leaseUntil.Sub(now) > 10*time.Minute {
		return nil, corrections.ErrInvalid
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return nil, safeLedger(ctx, e)
	}
	defer tx.Rollback()
	_, e = tx.ExecContext(ctx, `INSERT INTO correction_outcomes(event_id,kind,version) SELECT id,'failed','lease-expired-v1' FROM correction_events WHERE state='running' AND lease_until<=? AND attempts>=?`, now.UnixMicro(), MaxCorrectionAttempts)
	if e != nil {
		return nil, safeLedger(ctx, e)
	}
	_, e = tx.ExecContext(ctx, `UPDATE correction_events SET state='done',token=NULL,lease_until=NULL,reason='lease_expired' WHERE state='running' AND lease_until<=? AND attempts>=?`, now.UnixMicro(), MaxCorrectionAttempts)
	if e != nil {
		return nil, safeLedger(ctx, e)
	}
	var id int64
	var unavailable bool
	e = tx.QueryRowContext(ctx, `SELECT e.id,NOT EXISTS(SELECT 1 FROM active_receipt_results a WHERE a.source_id=e.source_id) FROM correction_events e WHERE e.source_id IS NOT NULL AND e.attempts<? AND e.next_at<=? AND (e.state='pending' OR (e.state='running' AND e.lease_until<=?)) AND (
	 EXISTS(SELECT 1 FROM active_receipt_results a WHERE a.source_id=e.source_id)
	 OR EXISTS(SELECT 1 FROM sources s JOIN telegram_inbox i ON i.source_id=s.id WHERE s.id=e.source_id AND s.status!='stored' AND (i.outcome='oversize' OR (i.outcome='fetch_failed' AND i.fetch_attempts>=?)))
	 OR EXISTS(SELECT 1 FROM work_jobs j WHERE j.source_id=e.source_id AND j.kind='extraction' AND j.state IN ('done','parked') AND NOT EXISTS(SELECT 1 FROM work_jobs newer WHERE newer.source_id=j.source_id AND newer.kind='extraction' AND newer.id>j.id))
	 OR (NOT EXISTS(SELECT 1 FROM work_jobs j WHERE j.source_id=e.source_id AND j.kind='extraction') AND EXISTS(SELECT 1 FROM receipt_results r WHERE r.source_id=e.source_id AND r.status IN ('empty','unsupported') AND r.attempt_id=(SELECT max(a.id) FROM receipt_attempts a WHERE a.source_id=e.source_id)))
	) AND NOT EXISTS(SELECT 1 FROM correction_events earlier WHERE earlier.source_id=e.source_id AND earlier.id<e.id AND earlier.state!='done') ORDER BY e.id LIMIT 1`, MaxCorrectionAttempts, now.UnixMicro(), now.UnixMicro(), MaxFetchAttempts).Scan(&id, &unavailable)
	if e == sql.ErrNoRows {
		if e = tx.Commit(); e != nil {
			return nil, safeLedger(ctx, e)
		}
		return nil, nil
	}
	if e != nil {
		return nil, safeLedger(ctx, e)
	}
	token, e := workToken()
	if e != nil {
		return nil, e
	}
	_, e = tx.ExecContext(ctx, `UPDATE correction_events SET state='running',attempts=attempts+1,token=?,lease_until=?,reason='' WHERE id=?`, token, leaseUntil.UnixMicro(), id)
	if e != nil {
		return nil, safeLedger(ctx, e)
	}
	if e = tx.Commit(); e != nil {
		return nil, safeLedger(ctx, e)
	}
	return &CorrectionClaim{EventID: id, Token: token, BaselineUnavailable: unavailable}, nil
}

func liveCorrectionClaim(ctx context.Context, tx *sql.Tx, c CorrectionClaim, now time.Time) (CorrectionEvent, error) {
	if c.EventID <= 0 || !validWorkToken(c.Token) {
		return CorrectionEvent{}, corrections.ErrInvalid
	}
	event, e := scanCorrectionEvent(tx.QueryRowContext(ctx, `SELECT `+correctionEventColumns+` FROM correction_events WHERE id=? AND state='running' AND token=? AND lease_until>?`, c.EventID, c.Token, now.UnixMicro()))
	return event, lookupError(ctx, e, ErrStaleClaim)
}

func finishCorrection(ctx context.Context, tx *sql.Tx, id int64, kind string, revision *int64, question *string, evidence InterpretationEvidence) error {
	_, e := tx.ExecContext(ctx, `INSERT INTO correction_outcomes(event_id,revision,kind,question,version,raw_interpretation) VALUES(?,?,?,?,?,?)`, id, revision, kind, question, evidence.Version, evidence.Raw)
	if e != nil {
		return safeLedger(ctx, e)
	}
	_, e = tx.ExecContext(ctx, `UPDATE correction_events SET state='done',token=NULL,lease_until=NULL WHERE id=?`, id)
	return safeLedger(ctx, e)
}

// FinishCorrection persists one clarification, silent no_correction, or silent
// operator failure. Clarification is bounded to 2048 UTF-8 bytes; no partial apply.
func (s *Store) FinishCorrection(ctx context.Context, claim CorrectionClaim, kind string, question *string, evidence InterpretationEvidence, now time.Time) (CorrectionOutcome, error) {
	return s.finishCorrectionProposal(ctx, claim, kind, question, nil, evidence, now)
}

// FinishCorrectionProposal stores a proposed patch and its complete trusted
// baseline atomically with the question; it never applies that patch.
func (s *Store) FinishCorrectionProposal(ctx context.Context, claim CorrectionClaim, question string, proposal *corrections.Proposal, evidence InterpretationEvidence, now time.Time) (CorrectionOutcome, error) {
	return s.finishCorrectionProposal(ctx, claim, "clarification", &question, proposal, evidence, now)
}

func (s *Store) finishCorrectionProposal(ctx context.Context, claim CorrectionClaim, kind string, question *string, proposal *corrections.Proposal, evidence InterpretationEvidence, now time.Time) (CorrectionOutcome, error) {
	if !validWorkTime(now) || !validInterpretation(evidence) || (kind != "clarification" && kind != "no_correction" && kind != "failed") || (kind == "clarification" && (question == nil || len(*question) > 2048 || !utf8.ValidString(*question) || strings.TrimSpace(*question) == "")) || (kind != "clarification" && question != nil) {
		return CorrectionOutcome{}, corrections.ErrInvalid
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return CorrectionOutcome{}, safeLedger(ctx, e)
	}
	defer tx.Rollback()
	old, e := readCorrectionOutcome(ctx, tx, claim.EventID)
	if e == nil {
		return old, nil
	}
	if e != sql.ErrNoRows {
		return CorrectionOutcome{}, safeLedger(ctx, e)
	}
	event, e := liveCorrectionClaim(ctx, tx, claim, now)
	if e != nil {
		return CorrectionOutcome{}, e
	}
	var proposalJSON []byte
	if proposal != nil {
		if kind != "clarification" || event.SourceID == nil || proposal.Snapshot.Revision.SourceID != *event.SourceID {
			return CorrectionOutcome{}, corrections.ErrInvalid
		}
		current, _, err := effectiveReceipt(ctx, tx, *event.SourceID)
		if err != nil {
			return CorrectionOutcome{}, err
		}
		if current.Revision != proposal.Snapshot.Revision {
			return CorrectionOutcome{}, corrections.ErrConflict
		}
		if _, err = proposal.Patch.ResolveItems(current.Items, func(int) string { return "validation-only" }); err != nil {
			return CorrectionOutcome{}, err
		}
		// Persist the actual current baseline, never a caller-supplied item list.
		proposalJSON, e = json.Marshal(corrections.Proposal{Snapshot: current, Patch: proposal.Patch})
		if e != nil || len(proposalJSON) > 262144 {
			return CorrectionOutcome{}, corrections.ErrInvalid
		}
	}
	if e = finishCorrection(ctx, tx, claim.EventID, kind, nil, question, evidence); e != nil {
		return CorrectionOutcome{}, e
	}
	if proposalJSON != nil {
		if _, e = tx.ExecContext(ctx, `INSERT INTO correction_proposals(event_id,proposal_json) VALUES(?,?)`, claim.EventID, proposalJSON); e != nil {
			return CorrectionOutcome{}, safeLedger(ctx, e)
		}
	}
	out, e := readCorrectionOutcome(ctx, tx, claim.EventID)
	if e != nil {
		return CorrectionOutcome{}, safeLedger(ctx, e)
	}
	if e = tx.Commit(); e != nil {
		return CorrectionOutcome{}, safeLedger(ctx, e)
	}
	return out, nil
}

// RetryCorrection retains a bounded provider attempt, with a closed operator
// reason. It also releases a revision conflict for bounded reinterpretation.
func (s *Store) RetryCorrection(ctx context.Context, claim CorrectionClaim, retry Retry, now time.Time) error {
	if !validWorkTime(now) || !validWorkTime(retry.NextAt) || !retry.NextAt.After(now) || retry.NextAt.Sub(now) > 24*time.Hour {
		return corrections.ErrInvalid
	}
	switch retry.Reason {
	case ReasonTimeout, ReasonUnavailable, ReasonRateLimited, ReasonProviderFailure, ReasonAuth, ReasonConfig:
	default:
		return corrections.ErrInvalid
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return safeLedger(ctx, e)
	}
	defer tx.Rollback()
	event, e := liveCorrectionClaim(ctx, tx, claim, now)
	if e != nil {
		return e
	}
	if event.Attempts >= MaxCorrectionAttempts {
		if e = finishCorrection(ctx, tx, event.ID, "failed", nil, nil, InterpretationEvidence{Version: "attempts-exhausted-v1"}); e != nil {
			return e
		}
	} else {
		_, e = tx.ExecContext(ctx, `UPDATE correction_events SET state='pending',token=NULL,lease_until=NULL,next_at=?,reason=? WHERE id=?`, retry.NextAt.UnixMicro(), retry.Reason, event.ID)
		if e != nil {
			return safeLedger(ctx, e)
		}
	}
	return safeLedger(ctx, tx.Commit())
}

// DueCorrectionOutputs enumerates unsent intents only. MarkCorrectionOutputAttempted
// is the durable pre-send gate. Silent outcomes never become output candidates.
func (s *Store) DueCorrectionOutputs(ctx context.Context, limit int) ([]CorrectionOutcome, error) {
	if limit < 1 || limit > 1000 {
		return nil, corrections.ErrInvalid
	}
	rows, e := s.db.QueryContext(ctx, `SELECT `+correctionOutcomeColumns+` FROM correction_outcomes o JOIN correction_events e ON e.id=o.event_id WHERE o.delivery_state='pending' AND o.kind IN ('confirmation','clarification','unresolved') ORDER BY o.event_id LIMIT ?`, limit)
	if e != nil {
		return nil, safeLedger(ctx, e)
	}
	defer rows.Close()
	var outcomes []CorrectionOutcome
	for rows.Next() {
		o, e := scanCorrectionOutcome(rows)
		if e != nil {
			return nil, safeLedger(ctx, e)
		}
		outcomes = append(outcomes, o)
	}
	return outcomes, safeLedger(ctx, rows.Err())
}

type CorrectionOutputAttempt struct {
	Outcome CorrectionOutcome
	Token   string
}

func (s *Store) MarkCorrectionOutputAttempted(ctx context.Context, eventID int64, now time.Time) (CorrectionOutputAttempt, error) {
	if !validWorkTime(now) {
		return CorrectionOutputAttempt{}, corrections.ErrInvalid
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return CorrectionOutputAttempt{}, safeLedger(ctx, e)
	}
	defer tx.Rollback()
	token, e := workToken()
	if e != nil {
		return CorrectionOutputAttempt{}, e
	}
	e = changed(tx.ExecContext(ctx, `UPDATE correction_outcomes SET delivery_state='attempted',delivery_token=?,attempted_at=? WHERE event_id=? AND delivery_state='pending' AND kind IN ('confirmation','clarification','unresolved')`, token, now.UnixMicro(), eventID))
	if e == ErrStaleClaim {
		return CorrectionOutputAttempt{}, ErrNotificationSuppressed
	}
	if e != nil {
		return CorrectionOutputAttempt{}, safeLedger(ctx, e)
	}
	out, e := readCorrectionOutcome(ctx, tx, eventID)
	if e != nil {
		return CorrectionOutputAttempt{}, safeLedger(ctx, e)
	}
	if e = tx.Commit(); e != nil {
		return CorrectionOutputAttempt{}, safeLedger(ctx, e)
	}
	return CorrectionOutputAttempt{Outcome: out, Token: token}, nil
}

// RecordCorrectionOutput never retries ambiguous text. An optional actual sent
// reference commits with success, bound to the durable event's chat/source/kind.
// Unresolved guidance has no source and cannot manufacture a mapping.
func (s *Store) RecordCorrectionOutput(ctx context.Context, a CorrectionOutputAttempt, o DeliveryOutcome, now time.Time) error {
	if !validWorkTime(now) || !validWorkToken(a.Token) || !validDeliveryOutcome(o, now) || (o.SentReference != nil && o.State != DeliverySent) {
		return corrections.ErrInvalid
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return safeLedger(ctx, e)
	}
	defer tx.Rollback()
	out, e := readCorrectionOutcome(ctx, tx, a.Outcome.EventID)
	if e != nil {
		return lookupError(ctx, e, ErrWorkNotFound)
	}
	if out.DeliveryState != DeliveryAttempted || out.DeliveryToken != a.Token || out.AttemptedAt == nil || out.AttemptedAt.After(now) {
		return ErrStaleClaim
	}
	if r := o.SentReference; r != nil {
		expectedKind := CorrectionSummaryReference
		if out.Kind == "clarification" {
			expectedKind = ClarificationReference
		}
		if out.SourceID == nil || r.SourceID != *out.SourceID || r.ChatID != out.ChatID || r.Kind != expectedKind {
			return corrections.ErrInvalid
		}
		if e = recordSentReference(ctx, tx, *r); e != nil {
			return e
		}
		if out.Kind == "clarification" && !o.SentAt.IsZero() {
			// Clock skew cannot erase confirmed sends. Keep the explicit
			// question binding, but do not open a future implicit window.
			if e = saveQuestion(ctx, tx, out.EventID, MessageKey{r.ChatID, r.MessageID}, o.SentAt, !o.SentAt.After(now)); e != nil {
				return e
			}
		}
	}
	_, e = tx.ExecContext(ctx, `UPDATE correction_outcomes SET delivery_state=?,delivery_reason=? WHERE event_id=?`, o.State, o.Reason, out.EventID)
	if e != nil {
		return safeLedger(ctx, e)
	}
	return safeLedger(ctx, tx.Commit())
}
