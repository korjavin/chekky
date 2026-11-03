package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/korjavin/chekky/internal/corrections"
)

// conversationMessage is an ordering barrier, including messages that consumed
// a slot without text. A late worker/send must not resurrect older conversation.
func conversationMessage(ctx context.Context, tx *sql.Tx, chat, author, message int64) error {
	_, e := tx.ExecContext(ctx, `INSERT INTO correction_conversations(chat_id,author_id,message_id) VALUES(?,?,?) ON CONFLICT(chat_id,author_id) DO UPDATE SET message_id=max(message_id,excluded.message_id)`, chat, author, message)
	return safeLedger(ctx, e)
}

func saveQuestion(ctx context.Context, tx *sql.Tx, eventID int64, key MessageKey, sent time.Time, openSlot bool) error {
	event, e := scanCorrectionEvent(tx.QueryRowContext(ctx, `SELECT `+correctionEventColumns+` FROM correction_events WHERE id=?`, eventID))
	if e != nil {
		return safeLedger(ctx, e)
	}
	if event.SourceID == nil || key.ChatID != event.Message.ChatID {
		return corrections.ErrInvalid
	}
	// A bad timestamp must not roll back confirmed delivery/reference history.
	if !validWorkTime(sent) || sent.Before(event.Message.Date) {
		return nil
	}
	var existing int
	if e = tx.QueryRowContext(ctx, `SELECT count(*) FROM correction_questions WHERE event_id=?`, eventID).Scan(&existing); e != nil {
		return safeLedger(ctx, e)
	}
	if existing != 0 {
		return nil
	}
	_, e = tx.ExecContext(ctx, `INSERT INTO correction_questions(event_id,chat_id,message_id,sent_at) VALUES(?,?,?,?)`, eventID, key.ChatID, key.MessageID, sent.UnixMicro())
	if e != nil {
		return safeLedger(ctx, e)
	}
	if !openSlot {
		return nil
	}
	// A newer human attachment/message supersedes only implicit context. The
	// question mapping remains available to an explicit reply from any member.
	_, e = tx.ExecContext(ctx, `INSERT INTO correction_slots(chat_id,author_id,source_id,ambiguous,question_event_id,anchor_at)
	 SELECT ?,?,?,0,?,? WHERE NOT EXISTS(SELECT 1 FROM correction_conversations WHERE chat_id=? AND author_id=? AND message_id>?)
	 ON CONFLICT(chat_id,author_id) DO UPDATE SET source_id=excluded.source_id,ambiguous=0,question_event_id=excluded.question_event_id,anchor_at=excluded.anchor_at`, event.Message.ChatID, event.Message.AuthorUserID, *event.SourceID, eventID, sent.UnixMicro(), event.Message.ChatID, event.Message.AuthorUserID, event.Message.MessageID)
	return safeLedger(ctx, e)
}

// CorrectionAnswerContext returns only the question atomically consumed by this
// new event. Superseded questions never disappear from explicit reply history.
func (s *Store) CorrectionAnswerContext(ctx context.Context, eventID int64) (*corrections.AnswerContext, error) {
	var out corrections.AnswerContext
	var date int64
	var raw []byte
	e := s.db.QueryRowContext(ctx, `SELECT o.question,e.text,e.message_date,p.proposal_json,
	 p.proposal_json IS NULL AND (EXISTS(SELECT 1 FROM correction_revisions r WHERE r.source_id=e.source_id AND r.event_id>e.id) OR (SELECT count(*) FROM receipt_results r WHERE r.source_id=e.source_id AND r.useful=1)>1),
	 o.version='haiku-correction-v1.categories-v1'
	 FROM correction_answers a JOIN correction_outcomes o ON o.event_id=a.question_event_id JOIN correction_events e ON e.id=o.event_id LEFT JOIN correction_proposals p ON p.event_id=e.id WHERE a.event_id=?`, eventID).Scan(&out.Question, &out.OriginalText, &date, &raw, &out.RecoveryUnsafe, &out.Legacy)
	if e == sql.ErrNoRows {
		return nil, nil
	}
	if e != nil {
		return nil, safeLedger(ctx, e)
	}
	out.OriginalTime = time.UnixMicro(date).UTC()
	if raw != nil {
		out.Proposal = &corrections.Proposal{}
		if json.Unmarshal(raw, out.Proposal) != nil {
			return nil, corrections.ErrInvalid
		}
	}
	return &out, nil
}

// RecoverClarificationContext is called ONLY after ingress authenticates the
// quoted bot identity. Existing confirmed reference + unique exact sent outcome
// are mandatory. It links a NEW explicit answer; never opens an implicit slot,
// rewrites an old outcome or replays its original request.
func (s *Store) RecoverClarificationContext(ctx context.Context, key MessageKey, question string, sent time.Time) error {
	if len(question) == 0 || len(question) > 2048 || !validWorkTime(sent) {
		return nil
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return safeLedger(ctx, e)
	}
	defer tx.Rollback()
	var exists int
	if e = tx.QueryRowContext(ctx, `SELECT count(*) FROM correction_questions WHERE chat_id=? AND message_id=?`, key.ChatID, key.MessageID).Scan(&exists); e != nil {
		return safeLedger(ctx, e)
	}
	if exists != 0 {
		return nil
	}
	rows, e := tx.QueryContext(ctx, `SELECT o.event_id FROM correction_outcomes o JOIN correction_events e ON e.id=o.event_id JOIN bot_message_references r ON r.source_id=e.source_id AND r.chat_id=e.chat_id WHERE r.chat_id=? AND r.message_id=? AND r.kind='clarification' AND o.kind='clarification' AND o.delivery_state='sent' AND o.question=? AND e.message_date<=? AND e.message_id<? LIMIT 2`, key.ChatID, key.MessageID, question, sent.UnixMicro(), key.MessageID)
	if e != nil {
		return safeLedger(ctx, e)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if e = rows.Scan(&id); e != nil {
			rows.Close()
			return safeLedger(ctx, e)
		}
		ids = append(ids, id)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return safeLedger(ctx, e)
	}
	if len(ids) != 1 {
		return nil
	}
	if e = saveQuestion(ctx, tx, ids[0], key, sent, false); e != nil {
		return e
	}
	return safeLedger(ctx, tx.Commit())
}
