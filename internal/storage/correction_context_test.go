package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/corrections"
)

func TestMigration006CorrectionHistoryUpgradesWithoutReplay(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "chekky.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(`CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY,sha256 TEXT NOT NULL,applied_at INTEGER NOT NULL) STRICT`); err != nil {
		t.Fatal(err)
	}
	for v, name := range []string{"001_foundation.sql", "002_telegram_inbox.sql", "003_receipt_results.sql", "004_source_metadata.sql", "005_archive_jobs_notifications.sql", "006_corrections.sql"} {
		body, e := migrations.ReadFile("migrations/" + name)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = db.Exec(string(body)); e != nil {
			t.Fatal(e)
		}
		if _, e = db.Exec(`INSERT INTO schema_migrations VALUES(?,?,1)`, v+1, fmt.Sprintf("%x", sha256.Sum256(body))); e != nil {
			t.Fatal(e)
		}
	}
	old := &Store{db: db}
	source := sourceFixture()
	id := recordSource(t, old, source)
	if _, err = db.Exec(`INSERT INTO correction_events(id,chat_id,message_id,update_id,author_id,message_date,text,source_id,resolution,state) VALUES(1,?,21,1001,42,?,'synthetic request',?,'reply','done')`, source.Key.ChatID, source.ReceivedAt.UnixMicro(), id); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO correction_outcomes(event_id,kind,question,version,raw_interpretation,delivery_state,delivery_token,attempted_at,delivery_reason) VALUES(1,'clarification','Изменить категорию на одежду?','haiku-correction-v1.categories-v1',?,'sent','legacy-token',?,'sent')`, []byte("synthetic legacy evidence"), workNow.UnixMicro()); err != nil {
		t.Fatal(err)
	}
	before, err := old.CorrectionOutcome(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	oldEvent, err := old.CorrectionEvent(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	old.Close()
	s := openTest(t, dir)
	after, err := s.CorrectionOutcome(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	event, err := s.CorrectionEvent(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) || !reflect.DeepEqual(oldEvent, event) {
		t.Fatal("migration rewrote or replayed old evidence")
	}
	var questions int
	if err = s.db.QueryRow(`SELECT count(*) FROM correction_questions`).Scan(&questions); err != nil || questions != 0 {
		t.Fatal("migration manufactured question timestamp", err)
	}
}

func TestCorrectionAnswerCursorRollbackAndProposalRevisionFence(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	source, _, _ := correctionBaseline(t, s, dir)
	claim := correctionClaim(t, s, source, 20)
	base := effective(t, s, source.ID)
	proposal := &corrections.Proposal{Snapshot: base, Patch: corrections.Patch{Category: corrections.Field{Present: true, Value: ptr("clothing")}}}
	stale := *proposal
	stale.Snapshot.Revision.Overlay++
	if _, err := s.FinishCorrectionProposal(ctx, claim, "Изменить категорию на одежду?", &stale, correctionEvidence, workNow); err != corrections.ErrConflict {
		t.Fatal("proposal revision not fenced", err)
	}
	if _, err := s.FinishCorrectionProposal(ctx, claim, "Изменить категорию на одежду?", proposal, correctionEvidence, workNow); err != nil {
		t.Fatal(err)
	}
	a, err := s.MarkCorrectionOutputAttempted(ctx, claim.EventID, workNow)
	if err != nil {
		t.Fatal(err)
	}
	d := DeliveryOutcome{State: DeliverySent, Reason: DeliveryReasonSent, SentAt: workNow, SentReference: &SentReference{ChatID: source.Key.ChatID, SourceID: source.ID, MessageID: 91, Kind: ClarificationReference}}
	if err = s.RecordCorrectionOutput(ctx, a, d, workNow); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = openTest(t, dir)
	m := correctionMessage(source, 77, 21, 0)
	m.Date = workNow.Add(600 * time.Second)
	m.Text = "Да"
	offset, err := s.TelegramOffset(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`CREATE TRIGGER context_cursor_fail BEFORE UPDATE ON telegram_cursor BEGIN SELECT RAISE(ABORT,'synthetic cursor failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err = s.AcceptCorrectionMessage(ctx, offset, m.UpdateID+1, m); err != ErrLedger {
		t.Fatal("cursor rollback", err)
	}
	var consumed, answers int
	if err = s.db.QueryRow(`SELECT consumed FROM correction_questions WHERE event_id=?`, claim.EventID).Scan(&consumed); err != nil {
		t.Fatal(err)
	}
	if err = s.db.QueryRow(`SELECT count(*) FROM correction_answers`).Scan(&answers); err != nil {
		t.Fatal(err)
	}
	if consumed != 0 || answers != 0 {
		t.Fatal("question consumed without cursor")
	}
	if _, err = s.db.Exec(`DROP TRIGGER context_cursor_fail`); err != nil {
		t.Fatal(err)
	}
	event := acceptCorrection(t, s, m)
	answer, err := s.CorrectionAnswerContext(ctx, event.ID)
	if err != nil || answer == nil || answer.Proposal == nil || answer.Proposal.Snapshot.Revision != base.Revision {
		t.Fatal("answer durable context", err)
	}
	// Reopening and redelivery retain one answer and never rearm the slot.
	s.Close()
	s = openTest(t, dir)
	duplicate := acceptCorrection(t, s, m)
	if duplicate.ID != event.ID {
		t.Fatal("duplicate answer event")
	}
	answer.Proposal.Patch.Category.Value = ptr("health")
	again, err := s.CorrectionAnswerContext(ctx, event.ID)
	if err != nil || *again.Proposal.Patch.Category.Value != "clothing" {
		t.Fatal("caller mutated stored proposal")
	}
	for _, q := range []string{`UPDATE correction_questions SET consumed=0`, `UPDATE correction_proposals SET proposal_json='{}'`, `DELETE FROM correction_answers`, `DELETE FROM correction_questions`} {
		if _, err = s.db.Exec(q); err == nil {
			t.Fatal("context history mutable", q)
		}
	}
}

func TestCorrectionLateQuestionSendDoesNotRearmNewConversation(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	source, _, _ := correctionBaseline(t, s, dir)
	claim := correctionClaim(t, s, source, 20)
	question := "Какую сумму указать?"
	if _, err := s.FinishCorrection(ctx, claim, "clarification", &question, correctionEvidence, workNow); err != nil {
		t.Fatal(err)
	}
	// A newer actual human message is durably accepted before the send finishes.
	m := correctionMessage(source, 77, 21, 0)
	m.Date = workNow
	m.Text = "" // authored nontext
	offset, err := s.TelegramOffset(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.AcceptCorrectionMessage(ctx, offset, m.UpdateID+1, m); err != nil {
		t.Fatal(err)
	}
	a, err := s.MarkCorrectionOutputAttempted(ctx, claim.EventID, workNow)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.RecordCorrectionOutput(ctx, a, DeliveryOutcome{State: DeliverySent, Reason: DeliveryReasonSent, SentAt: workNow, SentReference: &SentReference{ChatID: source.Key.ChatID, SourceID: source.ID, MessageID: 91, Kind: ClarificationReference}}, workNow); err != nil {
		t.Fatal(err)
	}
	m = correctionMessage(source, 77, 22, 0)
	m.Date = workNow.Add(time.Second)
	m.Text = "Да"
	if e := acceptCorrection(t, s, m); e.SourceID != nil {
		t.Fatal("late send resurrected implicit context")
	}
	m.MessageID = 23
	m.UpdateID++
	m.Reply = &MessageKey{source.Key.ChatID, 91}
	e := acceptCorrection(t, s, m)
	answer, err := s.CorrectionAnswerContext(ctx, e.ID)
	if err != nil || e.SourceID == nil || answer == nil {
		t.Fatal("older explicit question context lost", err)
	}
}
