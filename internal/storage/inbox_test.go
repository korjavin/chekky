package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

func TestInboxCursorAtomicRestartAndProvenanceConflict(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	source := sourceFixture()
	source.Status, source.SHA256, source.BlobPath, source.ByteSize = "pending", nil, nil, nil
	// Failure at the final cursor write rolls back the source AND inbox.
	if _, err := s.db.Exec(`CREATE TRIGGER reject_cursor BEFORE UPDATE ON telegram_cursor BEGIN SELECT RAISE(ABORT, 'injected cursor failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.AcceptTelegram(ctx, 0, 102, &source, "supergroup", ptr(int64(17)), nil); err == nil {
		t.Fatal("failed transaction accepted")
	}
	sources, err := s.Sources(ctx)
	if err != nil || len(sources) != 0 {
		t.Fatal("source survived cursor rollback")
	}
	inbox, err := s.TelegramInbox(ctx)
	if err != nil || len(inbox) != 0 {
		t.Fatal("inbox survived cursor rollback")
	}
	if _, err := s.db.Exec(`DROP TRIGGER reject_cursor`); err != nil {
		t.Fatal(err)
	}
	if err := s.AcceptTelegram(ctx, 0, 102, &source, "supergroup", ptr(int64(17)), nil); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = openTest(t, dir)
	if offset, err := s.TelegramOffset(ctx); err != nil || offset != 102 {
		t.Fatal("cursor not durable")
	}
	sources, err = s.Sources(ctx)
	if err != nil || len(sources) != 1 || sources[0].Status != "pending" {
		t.Fatal("pending intent missing after restart")
	}
	if err := s.AcceptTelegram(ctx, 102, 102, &source, "supergroup", ptr(int64(17)), nil); err != nil {
		t.Fatal(err)
	}
	inbox, err = s.TelegramInbox(ctx)
	if err != nil || len(inbox) != 1 {
		t.Fatal("redelivery duplicated inbox")
	}
	if err := s.FinishTelegramCapture(ctx, sources[0].ID, "captured"); err == nil {
		t.Fatal("unstored source marked captured")
	}
	source.FileID = "edited-source"
	if err := s.AcceptTelegram(ctx, 102, 103, &source, "supergroup", ptr(int64(17)), nil); err == nil {
		t.Fatal("provenance changed")
	}
	if offset, _ := s.TelegramOffset(ctx); offset != 102 {
		t.Fatal("cursor advanced without source intent")
	}
	if err := s.AcceptTelegram(ctx, 0, 104, nil, "", nil, nil); err == nil {
		t.Fatal("stale poller overwrote cursor")
	}
}

func TestMigration001DatabaseAndCaptureJournalRemainCompatible(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	// Build a released v1 database, then capture using the unchanged .3 format.
	db, err := sql.Open("sqlite", filepath.Join(dir, "chekky.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	v1, err := migrations.ReadFile("migrations/001_foundation.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(v1)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY, sha256 TEXT NOT NULL, applied_at INTEGER NOT NULL) STRICT`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO schema_migrations VALUES(1, ?, 1)`, fmt.Sprintf("%x", sha256.Sum256(v1))); err != nil {
		t.Fatal(err)
	}
	s := &Store{db: db}
	b, err := NewBlobStore(dir, s)
	if err != nil {
		t.Fatal(err)
	}
	source := sourceFixture()
	data := []byte("synthetic v1 original")
	saved, err := b.Capture(ctx, source, bytes.NewReader(data), BlobCheck{Size: int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = openTest(t, dir)
	b, err = NewBlobStore(dir, s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Recover(ctx); err != nil {
		t.Fatal("v1 journal incompatible with migration002", err)
	}
	verified, err := b.VerifiedSource(ctx, saved.Key)
	if err != nil || *verified.SHA256 != *saved.SHA256 {
		t.Fatal("v1 original changed on upgrade")
	}
	if offset, err := s.TelegramOffset(ctx); err != nil || offset != 0 {
		t.Fatal("new cursor missing")
	}
	var count int
	if err := s.db.QueryRow(`SELECT count(*) FROM schema_migrations`).Scan(&count); err != nil || count != 6 {
		t.Fatal("migration006 not applied")
	}
}
