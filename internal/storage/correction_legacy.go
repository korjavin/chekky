package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"

	"github.com/korjavin/chekky/internal/notifications"
)

// RecoverBotSummaryReference is optional legacy compatibility, called ONLY for
// an immediate same-chat quote authenticated against Telegram getMe's bot ID.
// It accepts an EXACT immutable confirmed-sent summary payload with exactly one
// distinct source. It never resends history or matches inferred receipt fields.
// The regular intake transaction still owns target selection/slot/cursor.
func (s *Store) RecoverBotSummaryReference(ctx context.Context, key MessageKey, text string) error {
	if key.ChatID >= 0 || key.MessageID <= 0 || text == "" {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return safeLedger(ctx, err)
	}
	defer tx.Rollback()
	var present int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM bot_message_references WHERE chat_id=? AND message_id=?`, key.ChatID, key.MessageID).Scan(&present)
	if err == nil {
		return nil
	}
	if err != sql.ErrNoRows {
		return safeLedger(ctx, err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT source_id,message_id,result_attempt_id,payload FROM work_notifications WHERE chat_id=? AND kind='text' AND state='sent' AND reason='sent' AND result_attempt_id IS NOT NULL AND capture_failure=''`, key.ChatID)
	if err != nil {
		return safeLedger(ctx, err)
	}
	var selected int64
	ambiguous := false
	for rows.Next() {
		var sourceID, messageID, resultID int64
		var raw []byte
		if err = rows.Scan(&sourceID, &messageID, &resultID, &raw); err != nil {
			rows.Close()
			return safeLedger(ctx, err)
		}
		var payload struct{ Action notifications.Action }
		if json.Unmarshal(raw, &payload) != nil {
			continue
		}
		a := payload.Action
		if !a.Valid() || a.Kind != notifications.Reply || a.ChatID != key.ChatID || a.MessageID != messageID || a.SourceID != strconv.FormatInt(sourceID, 10) || a.ResultID != strconv.FormatInt(resultID, 10) || a.Text != text {
			continue
		}
		if selected != 0 && selected != sourceID {
			ambiguous = true
		}
		selected = sourceID
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return safeLedger(ctx, err)
	}
	if selected == 0 || ambiguous {
		return nil
	}
	if err = recordSentReference(ctx, tx, SentReference{ChatID: key.ChatID, MessageID: key.MessageID, SourceID: selected, Kind: SummaryReference}); err != nil {
		return err
	}
	return safeLedger(ctx, tx.Commit())
}
