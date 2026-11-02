package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/korjavin/chekky/internal/contracts"
)

// RecoveryReport counts retained artifacts; it contains no paths or content.
type RecoveryReport struct {
	Recovered  int
	Orphans    int
	Incomplete int
}

// Recover verifies every stored source and content-addressed original, then
// finishes complete capture journals. Any mismatch fails closed: callers must
// not acknowledge stored sources or start workers after an error. Incomplete
// stages and unreferenced originals are preserved, never silently adopted by
// matching bytes to a different source occurrence.
func (b *BlobStore) Recover(ctx context.Context) (RecoveryReport, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.recover(ctx)
}

func (b *BlobStore) recover(ctx context.Context) (RecoveryReport, error) {
	var report RecoveryReport
	sources, err := b.db.Sources(ctx)
	if err != nil {
		return report, err
	}
	for _, source := range sources {
		if source.Status == "stored" {
			if err := b.verifySource(source); err != nil {
				return report, err
			}
		}
	}
	sourceDirs, err := os.ReadDir(filepath.Join(b.dir, "originals/staging"))
	if err != nil {
		return report, err
	}
	for _, entry := range sourceDirs {
		if !entry.IsDir() {
			return report, fmt.Errorf("unexpected source staging entry")
		}
		sourceDir := filepath.Join(b.dir, "originals/staging", entry.Name())
		recovered, err := b.recoverStages(ctx, sourceDir)
		if err != nil {
			return report, err
		}
		report.Recovered += recovered.Recovered
		report.Incomplete += recovered.Incomplete
	}
	// Scan even unreferenced originals. They are retained and checked rather
	// than removed or inferred to belong to a pending occurrence by hash alone.
	sources, err = b.db.Sources(ctx)
	if err != nil {
		return report, err
	}
	referenced := make(map[string]bool)
	for _, source := range sources {
		if source.Status == "stored" {
			referenced[*source.SHA256] = true
		}
	}
	blobs, err := os.ReadDir(filepath.Join(b.dir, "originals/blobs"))
	if err != nil {
		return report, err
	}
	for _, entry := range blobs {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		info, err := entry.Info()
		if err != nil {
			return report, err
		}
		if !validHash(entry.Name()) || info.Size() <= 0 {
			return report, fmt.Errorf("invalid original entry")
		}
		if err := verifyBlob(filepath.Join(b.dir, "originals/blobs", entry.Name()), entry.Name(), info.Size()); err != nil {
			return report, err
		}
		if !referenced[entry.Name()] {
			report.Orphans++
		}
	}
	return report, nil
}

// Retry recovery touches only this occurrence's directory, so each new capture
// does not re-hash/fsync the whole archive. Recover owns the full startup scan.
func (b *BlobStore) recoverSource(ctx context.Context, source contracts.Source) (RecoveryReport, error) {
	dir := b.sourceStageDir(source)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return RecoveryReport{}, nil
	} else if err != nil {
		return RecoveryReport{}, err
	}
	return b.recoverStages(ctx, dir)
}

func (b *BlobStore) recoverStages(ctx context.Context, sourceDir string) (RecoveryReport, error) {
	var report RecoveryReport
	if err := privateDir(sourceDir); err != nil {
		return report, err
	}
	stages, err := os.ReadDir(sourceDir)
	if err != nil {
		return report, err
	}
	for _, entry := range stages {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if !entry.IsDir() {
			return report, fmt.Errorf("unexpected capture staging entry")
		}
		stage := filepath.Join(sourceDir, entry.Name())
		if err := privateDir(stage); err != nil {
			return report, err
		}
		journal := filepath.Join(stage, "receipt.json")
		info, err := os.Lstat(journal)
		if errors.Is(err, os.ErrNotExist) {
			report.Incomplete++
			continue
		}
		if err != nil {
			return report, err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 1024 {
			return report, fmt.Errorf("invalid capture journal")
		}
		body, err := os.ReadFile(journal)
		if err != nil {
			return report, err
		}
		var receipt blobReceipt
		if err := json.Unmarshal(body, &receipt); err != nil || receipt.SourceID <= 0 || receipt.Size <= 0 || !validHash(receipt.SHA256) || !validHash(receipt.Provenance) {
			return report, fmt.Errorf("invalid capture journal")
		}
		if filepath.Base(sourceDir) != fmt.Sprintf("source-%d-%s", receipt.SourceID, receipt.Provenance) {
			return report, fmt.Errorf("capture journal is outside its source directory")
		}
		if err := b.publish(stage, receipt); err != nil {
			return report, err
		}
		source, err := b.db.Source(ctx, receipt.SourceID)
		if errors.Is(err, sql.ErrNoRows) {
			// The bytes survive independently of SQLite (e.g. an older DB restore).
			continue
		}
		if err != nil {
			return report, err
		}
		if provenanceHash(source) != receipt.Provenance {
			// A restored database can reuse a row ID. Never attach those bytes
			// to a different occurrence, even if the integer ID happens to match.
			continue
		}
		if source.Status == "stored" {
			if *source.SHA256 != receipt.SHA256 || *source.ByteSize != receipt.Size {
				return report, fmt.Errorf("capture journal conflicts with immutable source")
			}
			continue
		}
		if err := b.db.storeSourceBlob(ctx, source.ID, receipt); err != nil {
			return report, err
		}
		report.Recovered++
	}
	return report, nil
}

// VerifiedSource is the acknowledgment boundary for later ingestion: DB status
// alone is insufficient. Recheck bytes when a stored acknowledgment is needed.
func (b *BlobStore) VerifiedSource(ctx context.Context, key contracts.SourceKey) (contracts.Source, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	source, err := b.db.SourceByKey(ctx, key)
	if err != nil {
		return contracts.Source{}, err
	}
	if source.Status != "stored" {
		return contracts.Source{}, fmt.Errorf("source is not stored")
	}
	if err := b.verifySource(source); err != nil {
		return contracts.Source{}, err
	}
	return source, nil
}
