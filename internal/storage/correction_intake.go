package storage

import (
	"context"
	"database/sql"
	"reflect"
	"time"
	"unicode/utf8"

	"github.com/korjavin/chekky/internal/corrections"
)

// HumanMessage is already authorized by the caller. SenderChat must be false:
// a compatibility fake from on a sender_chat message is not an actual human.
// Empty Text consumes the own next-message slot without retaining non-text data.
// Reply is present even for an unmapped/wrong reply; never omit it to seek fallback.
type HumanMessage struct {
	ChatID, MessageID, UpdateID, AuthorUserID int64
	ChatType                                  string
	SenderChat                                bool
	Date                                      time.Time
	Text                                      string
	Reply                                     *MessageKey
}

type MessageKey struct{ ChatID, MessageID int64 }
type ReferenceKind string

const (
	SummaryReference           ReferenceKind = "summary"
	CorrectionSummaryReference ReferenceKind = "correction_summary"
	ClarificationReference     ReferenceKind = "clarification"
)

type SentReference struct {
	ChatID, MessageID, SourceID int64
	Kind                        ReferenceKind
}

type CorrectionEvent struct {
	ID         int64
	Message    HumanMessage
	SourceID   *int64
	Resolution string
	State      string
	Attempts   int
	Token      string
	LeaseUntil *time.Time
	NextAt     time.Time
	Reason     Reason
}

func registerCorrectionSource(ctx context.Context, tx *sql.Tx, id int64, ambiguous bool) error {
	// Eligibility comes only from the first captured metadata, never a caller's
	// attempted enrichment of a historical metadata-free source.
	captured, e := readSourceMetadata(ctx, tx, id)
	if e == sql.ErrNoRows {
		return nil
	}
	if e != nil {
		return safeLedger(ctx, e)
	}
	metadata := captured
	if metadata.SenderKind != "user" || metadata.SenderChat != nil || metadata.SenderUserID == nil || *metadata.SenderUserID <= 0 {
		return nil
	}
	source, e := readSource(ctx, tx, id)
	if e != nil {
		return safeLedger(ctx, e)
	}
	// The caller opted this accepted photo/PDF into eligibility. Documents may
	// have image/*, generic or absent MIME (existing ingress uses a filename
	// hint then verifies bytes); do not change that immutable source contract.
	if source.Kind != "photo" && source.Kind != "document" {
		return nil
	}
	// A source journal prevents redelivery from rearming a consumed slot.
	r, e := tx.ExecContext(ctx, `INSERT INTO correction_slot_sources(source_id,author_id) VALUES(?,?) ON CONFLICT(source_id) DO NOTHING`, id, *metadata.SenderUserID)
	if e != nil {
		return safeLedger(ctx, e)
	}
	n, e := r.RowsAffected()
	if e != nil {
		return safeLedger(ctx, e)
	}
	if n == 0 {
		return nil
	}
	var newer int
	if e = tx.QueryRowContext(ctx, `SELECT count(*) FROM correction_conversations WHERE chat_id=? AND author_id=? AND message_id>?`, source.Key.ChatID, *metadata.SenderUserID, source.Key.MessageID).Scan(&newer); e != nil {
		return safeLedger(ctx, e)
	}
	if newer != 0 {
		return nil
	}
	if e = conversationMessage(ctx, tx, source.Key.ChatID, *metadata.SenderUserID, source.Key.MessageID); e != nil {
		return e
	}
	if source.MediaGroupID != nil {
		var members int
		if e = tx.QueryRowContext(ctx, `SELECT count(*) FROM correction_slot_sources c JOIN sources s ON s.id=c.source_id WHERE c.author_id=? AND s.chat_id=? AND s.media_group_id=?`, *metadata.SenderUserID, source.Key.ChatID, *source.MediaGroupID).Scan(&members); e != nil {
			return safeLedger(ctx, e)
		}
		if members > 1 {
			ambiguous = true
		}
	}
	var previousID int64
	var previousAmbiguous bool
	e = tx.QueryRowContext(ctx, `SELECT source_id,ambiguous FROM correction_slots WHERE chat_id=? AND author_id=?`, source.Key.ChatID, *metadata.SenderUserID).Scan(&previousID, &previousAmbiguous)
	if e != nil && e != sql.ErrNoRows {
		return safeLedger(ctx, e)
	}
	if e == nil {
		previous, e := readSource(ctx, tx, previousID)
		if e != nil {
			return safeLedger(ctx, e)
		}
		if source.MediaGroupID != nil && previous.MediaGroupID != nil && *source.MediaGroupID == *previous.MediaGroupID {
			ambiguous = true
		}
		// Message order in this chat is unaffected by Telegram's update-ID reset.
		if source.Key.MessageID < previous.Key.MessageID {
			return nil
		}
	}
	_, e = tx.ExecContext(ctx, `INSERT INTO correction_slots(chat_id,author_id,source_id,ambiguous) VALUES(?,?,?,?) ON CONFLICT(chat_id,author_id) DO UPDATE SET source_id=excluded.source_id,ambiguous=excluded.ambiguous,question_event_id=NULL,anchor_at=NULL`, source.Key.ChatID, *metadata.SenderUserID, id, ambiguous)
	return safeLedger(ctx, e)
}

func validReference(r SentReference) bool {
	return r.ChatID < 0 && r.MessageID > 0 && r.SourceID > 0 && (r.Kind == SummaryReference || r.Kind == CorrectionSummaryReference || r.Kind == ClarificationReference)
}

func recordSentReference(ctx context.Context, tx *sql.Tx, r SentReference) error {
	if !validReference(r) {
		return corrections.ErrInvalid
	}
	var old SentReference
	e := tx.QueryRowContext(ctx, `SELECT chat_id,message_id,source_id,kind FROM bot_message_references WHERE chat_id=? AND message_id=?`, r.ChatID, r.MessageID).Scan(&old.ChatID, &old.MessageID, &old.SourceID, &old.Kind)
	if e == nil {
		if old != r {
			return corrections.ErrConflict
		}
		return nil
	}
	if e != sql.ErrNoRows {
		return safeLedger(ctx, e)
	}
	var id int64
	if e = tx.QueryRowContext(ctx, `SELECT id FROM sources WHERE id=? AND chat_id=?`, r.SourceID, r.ChatID).Scan(&id); e != nil {
		return lookupError(ctx, e, corrections.ErrInvalid)
	}
	_, e = tx.ExecContext(ctx, `INSERT INTO bot_message_references(chat_id,message_id,source_id,kind) VALUES(?,?,?,?)`, r.ChatID, r.MessageID, r.SourceID, r.Kind)
	return safeLedger(ctx, e)
}

// BotMessageReference reads only confirmed numeric mappings. Missing references
// return nil,nil; no username, nested reply or payload guessing is performed.
func (s *Store) BotMessageReference(ctx context.Context, key MessageKey) (*SentReference, error) {
	var r SentReference
	e := s.db.QueryRowContext(ctx, `SELECT chat_id,message_id,source_id,kind FROM bot_message_references WHERE chat_id=? AND message_id=?`, key.ChatID, key.MessageID).Scan(&r.ChatID, &r.MessageID, &r.SourceID, &r.Kind)
	if e == sql.ErrNoRows {
		return nil, nil
	}
	if e != nil {
		return nil, safeLedger(ctx, e)
	}
	return &r, nil
}

const correctionEventColumns = `id,chat_id,message_id,update_id,author_id,message_date,text,reply_chat_id,reply_message_id,source_id,resolution,state,attempts,token,lease_until,next_at,reason`

func scanCorrectionEvent(row receiptScanner) (CorrectionEvent, error) {
	var e CorrectionEvent
	var date, next int64
	var chat, msg, lease *int64
	var token *string
	err := row.Scan(&e.ID, &e.Message.ChatID, &e.Message.MessageID, &e.Message.UpdateID, &e.Message.AuthorUserID, &date, &e.Message.Text, &chat, &msg, &e.SourceID, &e.Resolution, &e.State, &e.Attempts, &token, &lease, &next, &e.Reason)
	e.Message.Date = time.UnixMicro(date).UTC()
	if chat != nil && msg != nil {
		e.Message.Reply = &MessageKey{*chat, *msg}
	}
	if token != nil {
		e.Token = *token
	}
	if lease != nil {
		t := time.UnixMicro(*lease).UTC()
		e.LeaseUntil = &t
	}
	e.NextAt = time.UnixMicro(next).UTC()
	return e, err
}

// AcceptCorrectionMessage commits event, selected target (possibly nil), slot
// consumption, unresolved output intent, and polling cursor in ONE transaction.
// Existing intent identity is immutable. A duplicate with a fresh cursor is a
// no-op event and cannot consume a second slot. The expected cursor still fences
// competing pollers. Caller authorizes group/human before this private persistence.
func (s *Store) AcceptCorrectionMessage(ctx context.Context, expectedOffset, nextOffset int64, m HumanMessage) (*CorrectionEvent, error) {
	date, valid := notificationMicros(m.Date)
	if expectedOffset < 0 || nextOffset < 0 || m.ChatID >= 0 || m.MessageID <= 0 || m.UpdateID < 0 || m.AuthorUserID <= 0 || m.SenderChat || (m.ChatType != "group" && m.ChatType != "supergroup") || !valid || date <= 0 || len(m.Text) > corrections.MaxTextBytes || !utf8.ValidString(m.Text) || (m.Reply != nil && (m.Reply.ChatID >= 0 || m.Reply.MessageID <= 0)) {
		return nil, corrections.ErrInvalid
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return nil, safeLedger(ctx, e)
	}
	defer tx.Rollback()
	var current int64
	if e = tx.QueryRowContext(ctx, `SELECT next_offset FROM telegram_cursor WHERE singleton=1`).Scan(&current); e != nil {
		return nil, safeLedger(ctx, e)
	}
	if current != expectedOffset {
		return nil, corrections.ErrConflict
	}
	old, e := scanCorrectionEvent(tx.QueryRowContext(ctx, `SELECT `+correctionEventColumns+` FROM correction_events WHERE (chat_id=? AND message_id=?) OR update_id=?`, m.ChatID, m.MessageID, m.UpdateID))
	if e == nil {
		prior := old.Message
		prior.ChatType = m.ChatType
		incoming := m
		incoming.Date = time.UnixMicro(date).UTC()
		if !reflect.DeepEqual(prior, incoming) {
			return nil, corrections.ErrConflict
		}
		if _, e = tx.ExecContext(ctx, `UPDATE telegram_cursor SET next_offset=? WHERE singleton=1`, nextOffset); e != nil {
			return nil, safeLedger(ctx, e)
		}
		if e = tx.Commit(); e != nil {
			return nil, safeLedger(ctx, e)
		}
		return &old, nil
	}
	if e != sql.ErrNoRows {
		return nil, safeLedger(ctx, e)
	}
	var consumedChat, consumedMessage, consumedUpdate, consumedAuthor, consumedDate int64
	e = tx.QueryRowContext(ctx, `SELECT chat_id,message_id,update_id,author_id,message_date FROM correction_consumed_messages WHERE (chat_id=? AND message_id=?) OR update_id=?`, m.ChatID, m.MessageID, m.UpdateID).Scan(&consumedChat, &consumedMessage, &consumedUpdate, &consumedAuthor, &consumedDate)
	if e == nil {
		if m.Text != "" || consumedChat != m.ChatID || consumedMessage != m.MessageID || consumedUpdate != m.UpdateID || consumedAuthor != m.AuthorUserID || consumedDate != date {
			return nil, corrections.ErrConflict
		}
		if _, e = tx.ExecContext(ctx, `UPDATE telegram_cursor SET next_offset=? WHERE singleton=1`, nextOffset); e != nil {
			return nil, safeLedger(ctx, e)
		}
		return nil, safeLedger(ctx, tx.Commit())
	}
	if e != sql.ErrNoRows {
		return nil, safeLedger(ctx, e)
	}
	if m.Text == "" {
		if _, e = tx.ExecContext(ctx, `INSERT INTO correction_consumed_messages(chat_id,message_id,update_id,author_id,message_date) VALUES(?,?,?,?,?)`, m.ChatID, m.MessageID, m.UpdateID, m.AuthorUserID, date); e != nil {
			return nil, safeLedger(ctx, e)
		}
	}
	var slotID int64
	var ambiguous bool
	var slotQuestion, anchor *int64
	e = tx.QueryRowContext(ctx, `SELECT source_id,ambiguous,question_event_id,anchor_at FROM correction_slots WHERE chat_id=? AND author_id=?`, m.ChatID, m.AuthorUserID).Scan(&slotID, &ambiguous, &slotQuestion, &anchor)
	if e != nil && e != sql.ErrNoRows {
		return nil, safeLedger(ctx, e)
	}
	if _, e = tx.ExecContext(ctx, `DELETE FROM correction_slots WHERE chat_id=? AND author_id=?`, m.ChatID, m.AuthorUserID); e != nil {
		return nil, safeLedger(ctx, e)
	}
	if e = conversationMessage(ctx, tx, m.ChatID, m.AuthorUserID, m.MessageID); e != nil {
		return nil, e
	}
	var event *CorrectionEvent
	if m.Text != "" {
		resolution := "unresolved"
		var sourceID *int64
		var questionID *int64
		if m.Reply != nil {
			resolution = "invalid_reply"
			if m.Reply.ChatID == m.ChatID {
				var id int64
				e = tx.QueryRowContext(ctx, `SELECT r.source_id FROM bot_message_references r JOIN sources s ON s.id=r.source_id AND s.chat_id=r.chat_id WHERE r.chat_id=? AND r.message_id=?`, m.ChatID, m.Reply.MessageID).Scan(&id)
				if e == nil {
					sourceID = &id
					resolution = "reply"
				} else if e != sql.ErrNoRows {
					return nil, safeLedger(ctx, e)
				}
				if sourceID == nil {
					// Only a durable resolved message by this actual human can
					// supply a source. Never inspect a recursive Telegram quote.
					e = tx.QueryRowContext(ctx, `SELECT source_id FROM correction_events WHERE chat_id=? AND message_id=? AND author_id=? AND source_id IS NOT NULL`, m.ChatID, m.Reply.MessageID, m.AuthorUserID).Scan(&id)
					if e == nil {
						sourceID = &id
						resolution = "reply"
					} else if e != sql.ErrNoRows {
						return nil, safeLedger(ctx, e)
					}
				}
				if sourceID != nil {
					var q int64
					e = tx.QueryRowContext(ctx, `SELECT q.event_id FROM correction_questions q JOIN correction_events e ON e.id=q.event_id WHERE q.chat_id=? AND q.message_id=? AND e.source_id=? AND q.consumed=0 AND q.sent_at<=?`, m.ChatID, m.Reply.MessageID, *sourceID, date).Scan(&q)
					if e == nil {
						questionID = &q
					} else if e != sql.ErrNoRows {
						return nil, safeLedger(ctx, e)
					}
				}
			}
		} else if slotID != 0 {
			source, e := readSource(ctx, tx, slotID)
			if e != nil {
				return nil, safeLedger(ctx, e)
			}
			delta := m.Date.Sub(source.ReceivedAt)
			if anchor != nil {
				delta = m.Date.Sub(time.UnixMicro(*anchor))
			}
			switch {
			case delta < 0 || delta > corrections.Window:
				resolution = "expired"
			case ambiguous:
				resolution = "ambiguous"
			default:
				sourceID = &slotID
				resolution = "next"
				questionID = slotQuestion
			}
		}
		var replyChat, replyMsg any
		if m.Reply != nil {
			replyChat, replyMsg = m.Reply.ChatID, m.Reply.MessageID
		}
		r, e := tx.ExecContext(ctx, `INSERT INTO correction_events(chat_id,message_id,update_id,author_id,message_date,text,reply_chat_id,reply_message_id,source_id,resolution) VALUES(?,?,?,?,?,?,?,?,?,?)`, m.ChatID, m.MessageID, m.UpdateID, m.AuthorUserID, date, m.Text, replyChat, replyMsg, sourceID, resolution)
		if e != nil {
			return nil, safeLedger(ctx, e)
		}
		id, e := r.LastInsertId()
		if e != nil {
			return nil, safeLedger(ctx, e)
		}
		if questionID != nil {
			// One answer owns a question across explicit/implicit routes and
			// restarts; another member cannot steal the initiator's own slot.
			r, err := tx.ExecContext(ctx, `UPDATE correction_questions SET consumed=1 WHERE event_id=? AND consumed=0`, *questionID)
			if err != nil {
				return nil, safeLedger(ctx, err)
			}
			n, err := r.RowsAffected()
			if err != nil {
				return nil, safeLedger(ctx, err)
			}
			if n == 1 {
				if _, e = tx.ExecContext(ctx, `INSERT INTO correction_answers(event_id,question_event_id) VALUES(?,?)`, id, *questionID); e != nil {
					return nil, safeLedger(ctx, e)
				}
			}
			if _, e = tx.ExecContext(ctx, `DELETE FROM correction_slots WHERE question_event_id=?`, *questionID); e != nil {
				return nil, safeLedger(ctx, e)
			}
		}
		if sourceID == nil {
			if _, e = tx.ExecContext(ctx, `INSERT INTO correction_outcomes(event_id,kind,version) VALUES(?,'unresolved','intake-v1')`, id); e != nil {
				return nil, safeLedger(ctx, e)
			}
			if _, e = tx.ExecContext(ctx, `UPDATE correction_events SET state='done' WHERE id=?`, id); e != nil {
				return nil, safeLedger(ctx, e)
			}
		}
		v, e := scanCorrectionEvent(tx.QueryRowContext(ctx, `SELECT `+correctionEventColumns+` FROM correction_events WHERE id=?`, id))
		if e != nil {
			return nil, safeLedger(ctx, e)
		}
		event = &v
	}
	if _, e = tx.ExecContext(ctx, `UPDATE telegram_cursor SET next_offset=? WHERE singleton=1`, nextOffset); e != nil {
		return nil, safeLedger(ctx, e)
	}
	if e = tx.Commit(); e != nil {
		return nil, safeLedger(ctx, e)
	}
	return event, nil
}

func (s *Store) CorrectionEvent(ctx context.Context, id int64) (CorrectionEvent, error) {
	e, err := scanCorrectionEvent(s.db.QueryRowContext(ctx, `SELECT `+correctionEventColumns+` FROM correction_events WHERE id=?`, id))
	return e, lookupError(ctx, err, ErrWorkNotFound)
}
