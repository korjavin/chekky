package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/korjavin/chekky/internal/contracts"
)

func metadataFixture() contracts.SourceMetadata {
	return contracts.CaptureSourceMetadata(&contracts.UserSnapshot{ID: ptr(int64(9007199254740993)), FirstName: ptr("Synthetic"), LastName: ptr("Original"), Username: ptr("synthetic_original")}, nil,
		&contracts.ForwardOrigin{Type: "hidden_user", Date: ptr(int64(1700000000)), SenderUserName: ptr("Synthetic hidden")})
}

func TestSourceMetadataFailuresRollBackWholeAccept(t *testing.T) {
	for _, table := range []string{"source_metadata", "telegram_inbox", "telegram_cursor"} {
		t.Run(table, func(t *testing.T) {
			ctx := context.Background()
			s := openTest(t, t.TempDir())
			op := "INSERT"
			if table == "telegram_cursor" {
				op = "UPDATE"
			}
			if _, err := s.db.Exec(`CREATE TRIGGER reject_capture BEFORE ` + op + ` ON ` + table + ` BEGIN SELECT RAISE(ABORT, 'injected capture failure'); END`); err != nil {
				t.Fatal(err)
			}
			source, metadata := pendingFixture(1), metadataFixture()
			if err := s.AcceptTelegram(ctx, 0, 102, &source, "supergroup", nil, &metadata); err == nil {
				t.Fatal("injected failure accepted")
			}
			for _, name := range []string{"sources", "source_metadata", "telegram_inbox"} {
				var n int
				if err := s.db.QueryRow(`SELECT count(*) FROM ` + name).Scan(&n); err != nil || n != 0 {
					t.Fatal("partial capture survived", name, err)
				}
			}
			if offset, _ := s.TelegramOffset(ctx); offset != 0 {
				t.Fatal("failed metadata advanced cursor")
			}
			if _, err := s.db.Exec(`DROP TRIGGER reject_capture`); err != nil {
				t.Fatal(err)
			}
			if err := s.AcceptTelegram(ctx, 0, 102, &source, "supergroup", nil, &metadata); err != nil {
				t.Fatal(err)
			}
			stored, _ := s.SourceByKey(ctx, source.Key)
			got, err := s.SourceMetadata(ctx, stored.ID)
			if err != nil || !reflect.DeepEqual(got, metadata) {
				t.Fatal("retry lost metadata", err)
			}
		})
	}
}

func TestSourceMetadataImmutablePendingStoredAndRestart(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	source, metadata := pendingFixture(1), metadataFixture()
	if err := s.AcceptTelegram(ctx, 0, 102, &source, "supergroup", nil, &metadata); err != nil {
		t.Fatal(err)
	}
	pending, _ := s.SourceByKey(ctx, source.Key)
	fingerprint := provenanceHash(pending)
	for pass := 0; pass < 2; pass++ {
		for _, query := range []string{
			`UPDATE source_metadata SET sender_name = 'changed' WHERE source_id = ?`,
			`UPDATE source_metadata SET raw_from = '{}' WHERE source_id = ?`,
			`UPDATE source_metadata SET forward_origin = NULL WHERE source_id = ?`,
			`UPDATE source_metadata SET sender_user_id = NULL, sender_kind = 'unknown' WHERE source_id = ?`,
			`UPDATE source_metadata SET source_id = 999 WHERE source_id = ?`,
			`DELETE FROM source_metadata WHERE source_id = ?`,
			`INSERT OR REPLACE INTO source_metadata(source_id, sender_kind) VALUES(?, 'unknown')`,
		} {
			execReject(t, s, query, pending.ID)
		}
		if pass == 0 {
			b := blobTest(t, dir, s)
			if _, err := b.Capture(ctx, source, bytes.NewReader(syntheticOriginal), checkOriginal()); err != nil {
				t.Fatal(err)
			}
			s.Close()
			s = openTest(t, dir)
			b = blobTest(t, dir, s)
			if _, err := b.Recover(ctx); err != nil {
				t.Fatal(err)
			}
			stored, err := b.VerifiedSource(ctx, source.Key)
			if err != nil || provenanceHash(stored) != fingerprint {
				t.Fatal("metadata altered journal fingerprint", err)
			}
			files, err := filepath.Glob(filepath.Join(dir, "originals/staging", "*", "*", "receipt.json"))
			if err != nil || len(files) != 1 {
				t.Fatal("capture journal missing")
			}
			body, err := os.ReadFile(files[0])
			if err != nil || bytes.Contains(body, []byte("Synthetic")) || bytes.Contains(body, []byte("sender")) {
				t.Fatal("metadata leaked to journal")
			}
		}
		got, err := s.SourceMetadata(ctx, pending.ID)
		if err != nil || !reflect.DeepEqual(got, metadata) {
			t.Fatal("immutable snapshot changed", err)
		}
	}
	// Explicit unknown still has a row; absence is reserved for old sources.
	source = pendingFixture(2)
	if err := s.AcceptTelegram(ctx, 102, 103, &source, "supergroup", nil, nil); err != nil {
		t.Fatal(err)
	}
	unknown, _ := s.SourceByKey(ctx, source.Key)
	got, err := s.SourceMetadata(ctx, unknown.ID)
	if err != nil || !reflect.DeepEqual(got, contracts.SourceMetadata{SenderKind: "unknown"}) {
		t.Fatal("missing sender was not explicit unknown")
	}
}

func TestSourceMetadataIdentityConflictsAndMutableProfiles(t *testing.T) {
	for _, tc := range []struct {
		name     string
		initial  contracts.SourceMetadata
		change   func(*contracts.SourceMetadata)
		conflict bool
	}{
		{"user_profile", metadataFixture(), func(m *contracts.SourceMetadata) {
			m.RawFrom.FirstName = ptr("Renamed")
			m.RawFrom.LastName = nil
			m.RawFrom.Username = nil
		}, false},
		{"user_id", metadataFixture(), func(m *contracts.SourceMetadata) { m.RawFrom.ID = ptr(int64(99)) }, true},
		{"user_disappears", metadataFixture(), func(m *contracts.SourceMetadata) { m.RawFrom = nil }, true},
		{"unknown_to_user", contracts.CaptureSourceMetadata(nil, nil, nil), func(m *contracts.SourceMetadata) { m.RawFrom = &contracts.UserSnapshot{ID: ptr(int64(99))} }, true},
		{"chat_profile_and_fake_from", contracts.CaptureSourceMetadata(&contracts.UserSnapshot{ID: ptr(int64(10))}, &contracts.ChatSnapshot{ID: ptr(int64(-12)), Type: "supergroup", Title: ptr("Before")}, nil), func(m *contracts.SourceMetadata) {
			m.RawFrom.ID = ptr(int64(11))
			m.SenderChat.Title = ptr("After")
			m.SenderChat.Username = ptr("after")
		}, false},
		{"chat_id", contracts.CaptureSourceMetadata(nil, &contracts.ChatSnapshot{ID: ptr(int64(-12)), Type: "supergroup"}, nil), func(m *contracts.SourceMetadata) { m.SenderChat.ID = ptr(int64(-13)) }, true},
		{"forward_user_id", contracts.CaptureSourceMetadata(nil, nil, &contracts.ForwardOrigin{Type: "user", Date: ptr(int64(1)), SenderUser: &contracts.UserSnapshot{ID: ptr(int64(1))}}), func(m *contracts.SourceMetadata) { m.ForwardOrigin.SenderUser.ID = ptr(int64(2)) }, true},
		{"forward_channel_message", contracts.CaptureSourceMetadata(nil, nil, &contracts.ForwardOrigin{Type: "channel", Date: ptr(int64(1)), Chat: &contracts.ChatSnapshot{ID: ptr(int64(-1)), Type: "channel"}, MessageID: ptr(int64(1))}), func(m *contracts.SourceMetadata) { m.ForwardOrigin.MessageID = ptr(int64(2)) }, true},
		{"forward_date", metadataFixture(), func(m *contracts.SourceMetadata) { m.ForwardOrigin.Date = ptr(int64(2)) }, true},
		{"hidden_display_name", metadataFixture(), func(m *contracts.SourceMetadata) { m.ForwardOrigin.SenderUserName = ptr("Renamed hidden") }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s := openTest(t, t.TempDir())
			source := pendingFixture(1)
			if err := s.AcceptTelegram(ctx, 0, 102, &source, "supergroup", nil, &tc.initial); err != nil {
				t.Fatal(err)
			}
			row, _ := s.SourceByKey(ctx, source.Key)
			original, _ := s.SourceMetadata(ctx, row.ID)
			body, _ := json.Marshal(tc.initial)
			var changed contracts.SourceMetadata
			if err := json.Unmarshal(body, &changed); err != nil {
				t.Fatal(err)
			}
			tc.change(&changed)
			changed = contracts.CaptureSourceMetadata(changed.RawFrom, changed.SenderChat, changed.ForwardOrigin)
			err := s.AcceptTelegram(ctx, 102, 103, &source, "supergroup", nil, &changed)
			if tc.conflict && !errors.Is(err, ErrTelegramIntentConflict) || !tc.conflict && err != nil {
				t.Fatal("unexpected identity result", err)
			}
			wantOffset := int64(103)
			if tc.conflict {
				wantOffset = 102
			}
			if offset, _ := s.TelegramOffset(ctx); offset != wantOffset {
				t.Fatal("wrong cursor after duplicate")
			}
			got, _ := s.SourceMetadata(ctx, row.ID)
			if !reflect.DeepEqual(got, original) {
				t.Fatal("duplicate overwrote original profile")
			}
		})
	}
}

func TestMigration003UpgradeHistoricalRedeliveryAndJournalRecovery(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "chekky.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY, sha256 TEXT NOT NULL, applied_at INTEGER NOT NULL) STRICT`); err != nil {
		t.Fatal(err)
	}
	for version, name := range []string{"001_foundation.sql", "002_telegram_inbox.sql", "003_receipt_results.sql"} {
		body, err := migrations.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(string(body)); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO schema_migrations VALUES(?, ?, 1)`, version+1, fmt.Sprintf("%x", sha256.Sum256(body))); err != nil {
			t.Fatal(err)
		}
	}
	legacy := &Store{db: db}
	b := blobTest(t, dir, legacy)
	source := pendingFixture(1)
	source.ID = recordSource(t, legacy, source)
	// Complete old-format staged journal, process dies before publication/commit.
	_, receipt, err := b.stage(ctx, source, bytes.NewReader(syntheticOriginal), checkOriginal())
	if err != nil {
		t.Fatal(err)
	}
	// Also an old pending row which never had an inbox or a journal.
	oldPending := pendingFixture(2)
	oldPending.ID = recordSource(t, legacy, oldPending)
	if _, err := db.Exec(`INSERT INTO telegram_inbox(source_id, chat_type) VALUES(?, 'supergroup')`, source.ID); err != nil {
		t.Fatal(err)
	}
	legacy.Close()
	s := openTest(t, dir)
	b = blobTest(t, dir, s)
	if report, err := b.Recover(ctx); err != nil || report.Recovered != 1 {
		t.Fatal("old journal not recovered", report, err)
	}
	stored, err := b.VerifiedSource(ctx, source.Key)
	if err != nil || *stored.SHA256 != receipt.SHA256 || provenanceHash(stored) != receipt.Provenance {
		t.Fatal("old source/hash changed", err)
	}
	for _, old := range []contracts.Source{source, oldPending} {
		if _, err := s.SourceMetadata(ctx, old.ID); err != sql.ErrNoRows {
			t.Fatal("historical source backfilled at migration", err)
		}
		metadata := metadataFixture() // today's redelivery cannot identify old actor
		if err := s.AcceptTelegram(ctx, 0, 0, &old, "supergroup", nil, &metadata); err != nil {
			t.Fatal(err)
		}
		metadata.RawFrom.ID, metadata.RawFrom.FirstName = ptr(int64(7)), ptr("Today")
		metadata = contracts.CaptureSourceMetadata(metadata.RawFrom, nil, metadata.ForwardOrigin)
		if err := s.AcceptTelegram(ctx, 0, 0, &old, "supergroup", nil, &metadata); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SourceMetadata(ctx, old.ID); err != sql.ErrNoRows {
			t.Fatal("historical redelivery backfilled actor", err)
		}
	}
	var versions string
	if err := s.db.QueryRow(`SELECT group_concat(version, ',') FROM (SELECT version FROM schema_migrations ORDER BY version)`).Scan(&versions); err != nil || versions != "1,2,3,4,5,6,7" {
		t.Fatal("migration ledger wrong", versions, err)
	}
	// A NEW capture after upgrade must have a row, even without sender fields.
	newSource := pendingFixture(3)
	if err := s.AcceptTelegram(ctx, 0, 104, &newSource, "supergroup", nil, nil); err != nil {
		t.Fatal(err)
	}
	row, _ := s.SourceByKey(ctx, newSource.Key)
	if got, err := s.SourceMetadata(ctx, row.ID); err != nil || got.SenderKind != "unknown" {
		t.Fatal("new capture metadata missing", err)
	}
	var metadataCount int
	if err := s.db.QueryRow(`SELECT count(*) FROM source_metadata`).Scan(&metadataCount); err != nil || metadataCount != 1 {
		t.Fatal("historical metadata fabricated")
	}
}
