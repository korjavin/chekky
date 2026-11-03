package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"

	"github.com/korjavin/chekky/internal/contracts"
)

var ErrSourceMetadata = errors.New("invalid source metadata")

// SourceMetadata returns sql.ErrNoRows for historical metadata-free sources.
// That is unknown provenance, never a reason to backfill from a redelivery.
// There is intentionally no public metadata write/enrichment API.
func (s *Store) SourceMetadata(ctx context.Context, sourceID int64) (contracts.SourceMetadata, error) {
	return readSourceMetadata(ctx, s.db, sourceID)
}

func readSourceMetadata(ctx context.Context, db sourceReader, id int64) (contracts.SourceMetadata, error) {
	var m contracts.SourceMetadata
	var from, chat, origin *string
	err := db.QueryRowContext(ctx, `SELECT sender_kind, sender_user_id, sender_name, raw_from, sender_chat, forward_origin FROM source_metadata WHERE source_id = ?`, id).
		Scan(&m.SenderKind, &m.SenderUserID, &m.SenderName, &from, &chat, &origin)
	if err != nil {
		return m, err
	}
	for _, field := range []struct {
		data   *string
		target any
	}{{from, &m.RawFrom}, {chat, &m.SenderChat}, {origin, &m.ForwardOrigin}} {
		if field.data != nil && json.Unmarshal([]byte(*field.data), field.target) != nil {
			return contracts.SourceMetadata{}, ErrSourceMetadata
		}
	}
	return m, nil
}

// Called only for a source inserted by this AcceptTelegram transaction, never
// for an existing source (even one with no metadata or inbox yet).
func insertSourceMetadata(ctx context.Context, tx *sql.Tx, id int64, m contracts.SourceMetadata) error {
	canonical := contracts.CaptureSourceMetadata(m.RawFrom, m.SenderChat, m.ForwardOrigin)
	if !reflect.DeepEqual(m, canonical) {
		return ErrSourceMetadata
	}
	var values [3]any
	for n, snapshot := range []any{m.RawFrom, m.SenderChat, m.ForwardOrigin} {
		body, err := json.Marshal(snapshot)
		if err != nil {
			return ErrSourceMetadata
		}
		if string(body) != "null" {
			values[n] = string(body)
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO source_metadata(source_id, sender_kind, sender_user_id, sender_name, raw_from, sender_chat, forward_origin) VALUES (?, ?, ?, ?, ?, ?, ?)`, id, m.SenderKind, m.SenderUserID, m.SenderName, values[0], values[1], values[2])
	if err != nil {
		return ErrSourceMetadata // never expose snapshot content through SQL errors
	}
	return nil
}

// Mutable names/usernames/signatures are not identity keys. Compare only the
// actual actor and typed original identity/date, preserving the first snapshot.
func sameMetadataIdentity(a, b contracts.SourceMetadata) bool {
	chatIdentity := func(c *contracts.ChatSnapshot) any {
		if c == nil {
			return nil
		}
		return struct {
			ID   *int64
			Type string
		}{c.ID, c.Type}
	}
	userID := func(u *contracts.UserSnapshot) *int64 {
		if u == nil {
			return nil
		}
		return u.ID
	}
	if a.SenderKind != b.SenderKind || !reflect.DeepEqual(a.SenderUserID, b.SenderUserID) || !reflect.DeepEqual(chatIdentity(a.SenderChat), chatIdentity(b.SenderChat)) {
		return false
	}
	x, y := a.ForwardOrigin, b.ForwardOrigin
	if x == nil || y == nil {
		return x == nil && y == nil
	}
	return x.Type == y.Type && reflect.DeepEqual(x.Date, y.Date) &&
		reflect.DeepEqual(userID(x.SenderUser), userID(y.SenderUser)) &&
		reflect.DeepEqual(chatIdentity(x.SenderChat), chatIdentity(y.SenderChat)) &&
		reflect.DeepEqual(chatIdentity(x.Chat), chatIdentity(y.Chat)) && reflect.DeepEqual(x.MessageID, y.MessageID)
}
