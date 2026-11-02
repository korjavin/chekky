package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/korjavin/chekky/internal/contracts"
)

var syntheticOriginal = []byte("synthetic original\x00\xffreceipt bytes")

func pendingFixture(message int64) contracts.Source {
	s := sourceFixture()
	s.Key.MessageID, s.Status = message, "pending"
	s.SHA256, s.BlobPath, s.ByteSize = nil, nil, nil
	return s
}

func blobTest(t *testing.T, dir string, db *Store) *BlobStore {
	t.Helper()
	b, err := NewBlobStore(dir, db)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func checkOriginal() BlobCheck {
	return BlobCheck{Size: int64(len(syntheticOriginal)), SHA256: fmt.Sprintf("%x", sha256.Sum256(syntheticOriginal))}
}

func assertBytes(t *testing.T, path string, expected []byte) {
	t.Helper()
	actual, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(actual, expected) {
		t.Fatalf("original bytes changed: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm()&0077 != 0 {
		t.Fatal("original permissions are not private")
	}
}

func TestCaptureIdempotenceDistinctOccurrencesAndRestart(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	db := openTest(t, dir)
	b := blobTest(t, dir, db)
	source := pendingFixture(1)
	first, err := b.Capture(ctx, source, bytes.NewReader(syntheticOriginal), checkOriginal())
	if err != nil {
		t.Fatal(err)
	}
	// A redelivery uses the durable bytes, without reading a new stream.
	again, err := b.Capture(ctx, source, nil, checkOriginal())
	if err != nil || again.ID != first.ID || again.Status != "stored" {
		t.Fatalf("redelivery failed: %v", err)
	}
	second, err := b.Capture(ctx, pendingFixture(2), bytes.NewReader(syntheticOriginal), checkOriginal())
	if err != nil || second.ID == first.ID || *second.BlobPath != *first.BlobPath {
		t.Fatalf("distinct occurrence/dedup failed: %v", err)
	}
	source.FileUniqueID = "edited-source"
	if _, err := b.Capture(ctx, source, nil, checkOriginal()); err == nil {
		t.Fatal("source edit accepted")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openTest(t, dir)
	b = blobTest(t, dir, db)
	report, err := b.Recover(ctx)
	if err != nil || report.Recovered != 0 || report.Orphans != 0 {
		t.Fatalf("restart: %+v %v", report, err)
	}
	verified, err := b.VerifiedSource(ctx, first.Key)
	if err != nil || verified.ID != first.ID {
		t.Fatal("stored acknowledgment unavailable after restart")
	}
	assertBytes(t, filepath.Join(dir, *first.BlobPath), syntheticOriginal)
	// Both SQL and typed transition preserve stored metadata.
	if err := db.storeSourceBlob(ctx, first.ID, blobReceipt{SHA256: checkOriginal().SHA256, Size: 1}); err == nil {
		t.Fatal("stored source transition accepted")
	}
}

func TestRecoverCompleteCaptureBeforeAndAfterRename(t *testing.T) {
	for _, renamed := range []bool{false, true} {
		t.Run(fmt.Sprint(renamed), func(t *testing.T) {
			ctx, dir := context.Background(), t.TempDir()
			db := openTest(t, dir)
			b := blobTest(t, dir, db)
			source := pendingFixture(1)
			source.ID = recordSource(t, db, source)
			stage, receipt, err := b.stage(ctx, source, bytes.NewReader(syntheticOriginal), checkOriginal())
			if err != nil {
				t.Fatal(err)
			}
			if renamed {
				// Abrupt stop after rename, before directory sync/SQLite commit.
				if err := renameExclusive(filepath.Join(stage, "payload.part"), filepath.Join(dir, blobPath(receipt.SHA256))); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db = openTest(t, dir)
			b = blobTest(t, dir, db)
			report, err := b.Recover(ctx)
			if err != nil || report.Recovered != 1 {
				t.Fatalf("did not recover: %+v %v", report, err)
			}
			stored, err := b.Capture(ctx, source, nil, checkOriginal())
			if err != nil || stored.ID != source.ID || stored.Status != "stored" {
				t.Fatalf("recovered redelivery: %v", err)
			}
			assertBytes(t, filepath.Join(dir, *stored.BlobPath), syntheticOriginal)
			if report, err := b.Recover(ctx); err != nil || report.Recovered != 0 {
				t.Fatalf("second recovery not idempotent: %+v %v", report, err)
			}
		})
	}
}

type interruptedReader struct{ done bool }

func (r *interruptedReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, errors.New("synthetic interrupted download")
	}
	r.done = true
	return copy(p, syntheticOriginal[:7]), nil
}

func TestIncompleteAndInvalidStreamsNeverStoredAndBytesRetained(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reader io.Reader
		check  BlobCheck
	}{
		{"interrupted", &interruptedReader{}, checkOriginal()},
		{"short", bytes.NewReader(syntheticOriginal[:7]), checkOriginal()},
		{"long", bytes.NewReader(append(append([]byte{}, syntheticOriginal...), 0)), checkOriginal()},
		{"hash", bytes.NewReader(syntheticOriginal), BlobCheck{Size: int64(len(syntheticOriginal)), SHA256: fmt.Sprintf("%064x", 1)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, dir := context.Background(), t.TempDir()
			db := openTest(t, dir)
			b := blobTest(t, dir, db)
			source := pendingFixture(1)
			if _, err := b.Capture(ctx, source, tc.reader, tc.check); err == nil {
				t.Fatal("invalid stream stored")
			}
			actual, err := db.SourceByKey(ctx, source.Key)
			if err != nil || actual.Status != "save_failed" || actual.SHA256 != nil {
				t.Fatalf("false stored metadata: %+v %v", actual, err)
			}
			stages, err := os.ReadDir(b.sourceStageDir(actual))
			if err != nil || len(stages) != 1 {
				t.Fatal("incomplete bytes lost")
			}
			partial := filepath.Join(b.sourceStageDir(actual), stages[0].Name(), "payload.part")
			before, err := os.ReadFile(partial)
			if err != nil || len(before) == 0 {
				t.Fatal("partial missing")
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db = openTest(t, dir)
			b = blobTest(t, dir, db)
			report, err := b.Recover(ctx)
			if err != nil || report.Incomplete != 1 || report.Recovered != 0 {
				t.Fatalf("partial treated as original: %+v %v", report, err)
			}
			assertBytes(t, partial, before)
			if _, err := b.VerifiedSource(ctx, source.Key); err == nil {
				t.Fatal("partial acknowledged")
			}
			if _, err := b.Capture(ctx, source, bytes.NewReader(syntheticOriginal), checkOriginal()); err != nil {
				t.Fatalf("retry failed: %v", err)
			}
			assertBytes(t, partial, before)
		})
	}
}

func TestFilesystemFailureAndCollisionDoNotOverwrite(t *testing.T) {
	for _, collision := range []bool{false, true} {
		t.Run(fmt.Sprint(collision), func(t *testing.T) {
			ctx, dir := context.Background(), t.TempDir()
			db := openTest(t, dir)
			b := blobTest(t, dir, db)
			var blocked string
			if collision {
				blocked = filepath.Join(dir, blobPath(checkOriginal().SHA256))
			} else {
				// Deterministic filesystem write failure without relying on user
				// privileges or a syscall fault-injection framework.
				blocked = filepath.Join(dir, "originals/staging")
				if err := os.Remove(blocked); err != nil {
					t.Fatal(err)
				}
			}
			old := []byte("preserve synthetic unrelated bytes")
			if err := os.WriteFile(blocked, old, 0600); err != nil {
				t.Fatal(err)
			}
			source := pendingFixture(1)
			if _, err := b.Capture(ctx, source, bytes.NewReader(syntheticOriginal), checkOriginal()); err == nil {
				t.Fatal("filesystem failure accepted")
			}
			actual, err := db.SourceByKey(ctx, source.Key)
			if err != nil || actual.Status == "stored" || actual.BlobPath != nil {
				t.Fatal("failure recorded stored")
			}
			assertBytes(t, blocked, old)
		})
	}
}

func TestOrphanPreservationAndRowIDReuse(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	db := openTest(t, dir)
	b := blobTest(t, dir, db)
	// A journal with no corresponding source, as after restoring an older DB.
	original := pendingFixture(100)
	original.ID = 1
	stage, receipt, err := b.stage(ctx, original, bytes.NewReader(syntheticOriginal), checkOriginal())
	if err != nil {
		t.Fatal(err)
	}
	if err := b.publish(stage, receipt); err != nil {
		t.Fatal(err)
	}
	report, err := b.Recover(ctx)
	if err != nil || report.Orphans != 1 {
		t.Fatalf("orphan not retained: %+v %v", report, err)
	}
	other := pendingFixture(200)
	other.ID = recordSource(t, db, other)
	if other.ID != original.ID {
		t.Fatal("test did not reuse row ID")
	}
	report, err = b.Recover(ctx)
	if err != nil || report.Orphans != 1 || report.Recovered != 0 {
		t.Fatalf("orphan associated to reused row: %+v %v", report, err)
	}
	actual, err := db.Source(ctx, other.ID)
	if err != nil || actual.Status != "pending" {
		t.Fatal("unrelated source adopted orphan")
	}
	assertBytes(t, filepath.Join(dir, blobPath(receipt.SHA256)), syntheticOriginal)
}

func TestCorruptionBlocksStoredAcknowledgmentAndRecovery(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	db := openTest(t, dir)
	b := blobTest(t, dir, db)
	source := pendingFixture(1)
	stored, err := b.Capture(ctx, source, bytes.NewReader(syntheticOriginal), checkOriginal())
	if err != nil {
		t.Fatal(err)
	}
	corrupt := bytes.Repeat([]byte("x"), len(syntheticOriginal)) // same length, different hash
	if err := os.WriteFile(filepath.Join(dir, *stored.BlobPath), corrupt, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.VerifiedSource(ctx, source.Key); err == nil {
		t.Fatal("corrupt stored original acknowledged")
	}
	if _, err := b.Capture(ctx, source, nil, checkOriginal()); err == nil {
		t.Fatal("corrupt redelivery acknowledged")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	b = blobTest(t, dir, openTest(t, dir))
	if _, err := b.Recover(ctx); err == nil {
		t.Fatal("corrupt original passed startup")
	}
	assertBytes(t, filepath.Join(dir, *stored.BlobPath), corrupt)
}

func TestSourceCommitFailureLeavesRecoverableOriginal(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	db := openTest(t, dir)
	b := blobTest(t, dir, db)
	if _, err := db.db.Exec(`CREATE TRIGGER synthetic_db_failure BEFORE UPDATE ON sources WHEN NEW.status = 'stored' BEGIN SELECT RAISE(ABORT, 'synthetic disk commit failure'); END`); err != nil {
		t.Fatal(err)
	}
	source := pendingFixture(1)
	if _, err := b.Capture(ctx, source, bytes.NewReader(syntheticOriginal), checkOriginal()); err == nil {
		t.Fatal("failed source commit reported success")
	}
	actual, err := db.SourceByKey(ctx, source.Key)
	if err != nil || actual.Status == "stored" {
		t.Fatal("failed commit exposed stored state")
	}
	assertBytes(t, filepath.Join(dir, blobPath(checkOriginal().SHA256)), syntheticOriginal)
	if _, err := db.db.Exec(`DROP TRIGGER synthetic_db_failure`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	b = blobTest(t, dir, openTest(t, dir))
	report, err := b.Recover(ctx)
	if err != nil || report.Recovered != 1 {
		t.Fatalf("failed DB commit was not recoverable: %+v %v", report, err)
	}
	if _, err := b.VerifiedSource(ctx, source.Key); err != nil {
		t.Fatal(err)
	}
}

func TestCaptureDoesNotRescanUnrelatedOriginals(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	db := openTest(t, dir)
	b := blobTest(t, dir, db)
	stored, err := b.Capture(ctx, pendingFixture(1), bytes.NewReader(syntheticOriginal), checkOriginal())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	corrupt := bytes.Repeat([]byte("x"), len(syntheticOriginal))
	if err := os.WriteFile(filepath.Join(dir, *stored.BlobPath), corrupt, 0600); err != nil {
		t.Fatal(err)
	}
	other := []byte("independent synthetic original")
	if _, err := b.Capture(ctx, pendingFixture(2), bytes.NewReader(other), BlobCheck{Size: int64(len(other))}); err != nil {
		t.Fatalf("new capture rescanned unrelated corruption: %v", err)
	}
	// A retry also recovers only its own complete journal, without a global
	// startup scan. Leave this occurrence interrupted after publication.
	retry := pendingFixture(3)
	retry.ID = recordSource(t, db, retry)
	stage, receipt, err := b.stage(ctx, retry, bytes.NewReader(other), BlobCheck{Size: int64(len(other))})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.publish(stage, receipt); err != nil {
		t.Fatal(err)
	}
	if recovered, err := b.Capture(ctx, retry, nil, BlobCheck{Size: int64(len(other))}); err != nil || recovered.Status != "stored" {
		t.Fatalf("source retry rescanned unrelated corruption or failed recovery: %v", err)
	}
	if _, err := b.VerifiedSource(ctx, stored.Key); err == nil {
		t.Fatal("corrupt original acknowledged")
	}
	if _, err := b.Recover(ctx); err == nil {
		t.Fatal("startup scan failed to detect corruption")
	}
	assertBytes(t, filepath.Join(dir, *stored.BlobPath), corrupt)
}
