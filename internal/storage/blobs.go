package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
)

// BlobStore captures immutable originals on one local Linux filesystem. Use one
// instance per process; callers must run Recover before acknowledging stored
// sources. It never removes files, including failed/incomplete captures.
type BlobStore struct {
	dir string
	db  *Store
	mu  sync.Mutex
}

// BlobCheck requires the transport's byte length and optionally an expected hash.
// Content is streamed, bounded to Size+1 bytes, and checked before publication.
type BlobCheck struct {
	Size   int64
	SHA256 string
}

type blobReceipt struct {
	SourceID   int64  `json:"source_id"`
	Provenance string `json:"provenance"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
}

func blobPath(hash string) string { return "originals/blobs/" + hash }

func validHash(hash string) bool {
	decoded, err := hex.DecodeString(hash)
	return err == nil && len(decoded) == sha256.Size && hex.EncodeToString(decoded) == hash
}

func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// privateDir refuses symlinks and broad permissions on existing owned folders.
func privateDir(path string) error {
	if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("original storage directory is not private")
	}
	return syncDir(filepath.Dir(path))
}

func NewBlobStore(dataDir string, db *Store) (*BlobStore, error) {
	if !filepath.IsAbs(dataDir) || db == nil {
		return nil, fmt.Errorf("blob store requires an absolute directory and database")
	}
	b := &BlobStore{dir: dataDir, db: db}
	for _, name := range []string{"originals", "originals/blobs", "originals/staging"} {
		if err := privateDir(filepath.Join(dataDir, name)); err != nil {
			return nil, err
		}
	}
	return b, nil
}

// sameProvenance ignores capture output but refuses edits of an occurrence. Use
// the persisted receive timestamp precision when comparing repeated delivery.
func sameProvenance(a, b contracts.Source) bool {
	a.ID, b.ID = 0, 0
	a.Status, b.Status = "", ""
	a.SHA256, b.SHA256, a.BlobPath, b.BlobPath, a.ByteSize, b.ByteSize = nil, nil, nil, nil, nil, nil
	a.ReceivedAt, b.ReceivedAt = a.ReceivedAt.UTC().Truncate(time.Microsecond), b.ReceivedAt.UTC().Truncate(time.Microsecond)
	return reflect.DeepEqual(a, b)
}

func provenanceHash(source contracts.Source) string {
	source.ID, source.Status = 0, ""
	source.SHA256, source.BlobPath, source.ByteSize = nil, nil, nil
	source.ReceivedAt = source.ReceivedAt.UTC().Truncate(time.Microsecond)
	body, _ := json.Marshal(source)
	return fmt.Sprintf("%x", sha256.Sum256(body))
}

func matchesCheck(source contracts.Source, check BlobCheck) bool {
	return source.ByteSize != nil && *source.ByteSize == check.Size && (check.SHA256 == "" || source.SHA256 != nil && *source.SHA256 == check.SHA256)
}

func (b *BlobStore) Capture(ctx context.Context, source contracts.Source, input io.Reader, check BlobCheck) (contracts.Source, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if check.Size <= 0 || check.Size == int64(^uint64(0)>>1) || (check.SHA256 != "" && !validHash(check.SHA256)) {
		return contracts.Source{}, fmt.Errorf("invalid original length or hash")
	}
	existing, err := b.db.SourceByKey(ctx, source.Key)
	if errors.Is(err, sql.ErrNoRows) {
		source.Status, source.SHA256, source.BlobPath, source.ByteSize = "pending", nil, nil, nil
		id, recordErr := b.db.RecordSource(ctx, source)
		if recordErr != nil {
			return contracts.Source{}, recordErr
		}
		existing, err = b.db.Source(ctx, id)
	}
	if err != nil {
		return contracts.Source{}, err
	}
	if !sameProvenance(existing, source) {
		return contracts.Source{}, fmt.Errorf("source provenance conflicts with original occurrence")
	}
	if existing.Status == "stored" {
		if !matchesCheck(existing, check) {
			return contracts.Source{}, fmt.Errorf("capture check conflicts with immutable original")
		}
		if err := b.verifySource(existing); err != nil {
			return contracts.Source{}, err
		}
		return existing, nil
	}
	// Finish any earlier complete capture before reading a repeated delivery.
	if _, err := b.recoverSource(ctx, existing); err != nil {
		return contracts.Source{}, err
	}
	existing, err = b.db.Source(ctx, existing.ID)
	if err != nil {
		return existing, err
	}
	if existing.Status == "stored" {
		if !matchesCheck(existing, check) {
			return contracts.Source{}, fmt.Errorf("capture check conflicts with recovered original")
		}
		return existing, nil
	}
	stage, receipt, err := b.stage(ctx, existing, input, check)
	if err == nil {
		err = b.publish(stage, receipt)
	}
	if err == nil {
		err = b.db.storeSourceBlob(ctx, existing.ID, receipt)
	}
	if err != nil {
		// A canceled context/failed DB may leave pending instead. Neither state
		// permits a stored acknowledgment, and the journal survives for recovery.
		_ = b.db.failSourceCapture(ctx, existing.ID)
		return contracts.Source{}, err
	}
	return b.db.Source(ctx, existing.ID)
}

func (b *BlobStore) stage(ctx context.Context, source contracts.Source, input io.Reader, check BlobCheck) (string, blobReceipt, error) {
	if input == nil {
		return "", blobReceipt{}, fmt.Errorf("original reader is required")
	}
	sourceDir := b.sourceStageDir(source)
	if err := privateDir(sourceDir); err != nil {
		return "", blobReceipt{}, err
	}
	dir, err := os.MkdirTemp(sourceDir, "capture-")
	if err != nil {
		return "", blobReceipt{}, err
	}
	if err := syncDir(filepath.Dir(dir)); err != nil {
		return dir, blobReceipt{}, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "payload.part"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return dir, blobReceipt{}, err
	}
	hash := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, hash), io.LimitReader(contextReader{ctx, input}, check.Size+1))
	if copyErr == nil && (n != check.Size || (check.SHA256 != "" && hex.EncodeToString(hash.Sum(nil)) != check.SHA256)) {
		copyErr = fmt.Errorf("original length or hash mismatch")
	}
	if copyErr == nil {
		copyErr = f.Sync()
	}
	closeErr := f.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return dir, blobReceipt{}, err
	}
	receipt := blobReceipt{SourceID: source.ID, Provenance: provenanceHash(source), SHA256: hex.EncodeToString(hash.Sum(nil)), Size: n}
	journal, err := os.OpenFile(filepath.Join(dir, "receipt.part"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return dir, receipt, err
	}
	err = json.NewEncoder(journal).Encode(receipt)
	if err == nil {
		err = journal.Sync()
	}
	err = errors.Join(err, journal.Close())
	if err == nil {
		err = renameExclusive(filepath.Join(dir, "receipt.part"), filepath.Join(dir, "receipt.json"))
	}
	if err == nil {
		err = syncDir(dir)
	}
	return dir, receipt, err
}

func (b *BlobStore) sourceStageDir(source contracts.Source) string {
	return filepath.Join(b.dir, "originals/staging", fmt.Sprintf("source-%d-%s", source.ID, provenanceHash(source)))
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func verifyBlob(path, hash string, size int64) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != size {
		return fmt.Errorf("original file type, permissions or length mismatch")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != hash {
		return fmt.Errorf("original hash mismatch")
	}
	// Also makes an existing deduplicated/orphan file durable before attachment.
	return f.Sync()
}

func (b *BlobStore) verifySource(source contracts.Source) error {
	if source.SHA256 == nil || !validHash(*source.SHA256) || source.BlobPath == nil || *source.BlobPath != blobPath(*source.SHA256) || source.ByteSize == nil || *source.ByteSize <= 0 {
		return fmt.Errorf("stored source has invalid blob metadata")
	}
	return verifyBlob(filepath.Join(b.dir, *source.BlobPath), *source.SHA256, *source.ByteSize)
}

func (b *BlobStore) publish(stage string, receipt blobReceipt) error {
	target := filepath.Join(b.dir, blobPath(receipt.SHA256))
	payload := filepath.Join(stage, "payload.part")
	if err := verifyBlob(payload, receipt.SHA256, receipt.Size); err != nil {
		// Rename may have completed before the process stopped.
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := verifyBlob(target, receipt.SHA256, receipt.Size); err != nil {
			return err
		}
	} else {
		err := renameExclusive(payload, target)
		if errors.Is(err, os.ErrExist) {
			// Never replace even a corrupt collision. Preserve the new payload too.
			err = verifyBlob(target, receipt.SHA256, receipt.Size)
		}
		if err != nil {
			return err
		}
	}
	if err := syncDir(filepath.Dir(target)); err != nil {
		return err
	}
	return syncDir(stage)
}
