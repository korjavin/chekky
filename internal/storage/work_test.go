package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
)

var workNow = time.Date(2026, 11, 3, 2, 0, 0, 0, time.UTC)

func workClaim(t *testing.T, s *Store, k JobKind, now time.Time) Claim {
	t.Helper()
	c, e := s.ClaimDue(context.Background(), now, now.Add(time.Minute), []JobKind{k})
	if e != nil || c == nil {
		t.Fatalf("claim %s: %v %v", k, c, e)
	}
	return *c
}
func TestWorkUpgrade004ReconcileGapAndPreserveEvidence(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	db, e := sql.Open("sqlite", filepath.Join(dir, "chekky.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	db.SetMaxOpenConns(1)
	if _, e = db.Exec(`CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY,sha256 TEXT NOT NULL,applied_at INTEGER NOT NULL) STRICT`); e != nil {
		t.Fatal(e)
	}
	for v, name := range []string{"001_foundation.sql", "002_telegram_inbox.sql", "003_receipt_results.sql", "004_source_metadata.sql"} {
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
	b := blobTest(t, dir, old)
	historical := pendingFixture(1)
	stored, e := b.Capture(ctx, historical, bytes.NewReader(syntheticOriginal), checkOriginal())
	if e != nil {
		t.Fatal(e)
	}
	modern, metadata := pendingFixture(2), metadataFixture()
	if e = old.AcceptTelegram(ctx, 0, 103, &modern, "supergroup", nil, &metadata); e != nil {
		t.Fatal(e)
	}
	storedModern, e := b.Capture(ctx, modern, bytes.NewReader(syntheticOriginal), checkOriginal())
	if e != nil {
		t.Fatal(e)
	}
	pending := pendingFixture(3)
	pid := recordSource(t, old, pending)
	journalPaths, e := filepath.Glob(filepath.Join(dir, "originals/staging", "*", "*", "receipt.json"))
	if e != nil || len(journalPaths) != 2 {
		t.Fatal(journalPaths, e)
	}
	journals := map[string][]byte{}
	for _, p := range journalPaths {
		body, e := os.ReadFile(p)
		if e != nil {
			t.Fatal(e)
		}
		journals[p] = body
	}
	old.Close() // Source committed without enqueue, including a historical source.
	s := openTest(t, dir)
	var versions string
	if e = s.db.QueryRow(`SELECT group_concat(version,',') FROM (SELECT version FROM schema_migrations ORDER BY version)`).Scan(&versions); e != nil || versions != "1,2,3,4,5,6,7" {
		t.Fatal(versions, e)
	}
	for i := 0; i < 2; i++ {
		if e = s.ReconcileSavedSources(ctx, "receipt-v2"); e != nil {
			t.Fatal(e)
		}
		if e = s.EnsureSourceWork(ctx, stored.ID, "receipt-v2"); e != nil {
			t.Fatal(e)
		}
	}
	if e = s.EnsureSourceWork(ctx, pid, "receipt-v2"); e != ErrWorkInvalid {
		t.Fatal("pending source enqueued", e)
	}
	if e = s.EnsureSourceWork(ctx, stored.ID, "receipt-v3"); e != nil {
		t.Fatal(e)
	}
	snap, e := s.SourceWork(ctx, stored.ID)
	if e != nil || len(snap.Jobs) != 3 || !reflect.DeepEqual(snap.Source, stored) {
		t.Fatal("source/version jobs", snap, e)
	}
	var archives int
	for _, j := range snap.Jobs {
		if j.Kind == ArchiveJob {
			archives++
		}
	}
	if archives != 1 {
		t.Fatal("archive duplicated by extraction version")
	}
	if _, e = s.SourceMetadata(ctx, stored.ID); e != sql.ErrNoRows {
		t.Fatal("historical metadata fabricated", e)
	}
	got, e := s.SourceMetadata(ctx, storedModern.ID)
	if e != nil || !reflect.DeepEqual(got, metadata) {
		t.Fatal("sender changed", e)
	}
	for p, want := range journals {
		got, e := os.ReadFile(p)
		if e != nil || !bytes.Equal(got, want) {
			t.Fatal("journal changed", e)
		}
	}
	original, e := os.ReadFile(filepath.Join(dir, *stored.BlobPath))
	if e != nil || !bytes.Equal(original, syntheticOriginal) {
		t.Fatal("original changed", e)
	}
	// New stored source after startup is the same recoverable enqueue gap.
	another := sourceFixture()
	another.Key.MessageID = 4
	id := recordSource(t, s, another)
	s.Close()
	s = openTest(t, dir)
	if e = s.ReconcileSavedSources(ctx, "receipt-v2"); e != nil {
		t.Fatal(e)
	}
	snap, e = s.SourceWork(ctx, id)
	if e != nil || len(snap.Jobs) != 2 {
		t.Fatal("gap lost", e)
	}
	album, e := s.KnownAlbum(ctx, stored.Key.ChatID, *stored.MediaGroupID)
	if e != nil || len(album.Members) < 2 {
		t.Fatal("album snapshot", album, e)
	}
}
func TestWorkConcurrentClaimsExpiryAndStaleMutations(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	first, second := openTest(t, dir), openTest(t, dir)
	id := recordSource(t, first, sourceFixture())
	if e := first.EnsureSourceWork(ctx, id, "v1"); e != nil {
		t.Fatal(e)
	}
	var wg sync.WaitGroup
	claims := make(chan *Claim, 2)
	errs := make(chan error, 2)
	for _, s := range []*Store{first, second} {
		wg.Add(1)
		go func(s *Store) {
			defer wg.Done()
			c, e := s.ClaimDue(ctx, workNow, workNow.Add(time.Minute), []JobKind{ArchiveJob})
			claims <- c
			errs <- e
		}(s)
	}
	wg.Wait()
	close(claims)
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	var old Claim
	count := 0
	for c := range claims {
		if c != nil {
			old = *c
			count++
		}
	}
	if count != 1 {
		t.Fatal("double claim", count)
	}
	// Independent extraction remains claimable while archive is running.
	extraction := workClaim(t, first, ExtractionJob, workNow)
	if e := first.ParkJob(ctx, extraction, ReasonAuth, workNow); e != nil {
		t.Fatal(e)
	}
	if n, e := second.ReclaimExpired(ctx, workNow.Add(time.Minute)); e != nil || n != 1 {
		t.Fatal(n, e)
	}
	next := workClaim(t, second, ArchiveJob, workNow.Add(time.Minute))
	if old.Token == next.Token || next.Job.Attempts != 2 {
		t.Fatal("token reused")
	}
	now := workNow.Add(time.Minute)
	for _, e := range []error{
		first.RetryJob(ctx, old, Retry{ReasonTimeout, now.Add(time.Hour)}, now),
		first.ParkJob(ctx, old, ReasonAuth, now),
		first.PrepareArchive(ctx, old, "originals/old", now),
		first.CompleteArchive(ctx, old, VerifiedArchive{}, now),
		first.CompleteExtraction(ctx, old, 1, now),
	} {
		if e != ErrStaleClaim {
			t.Fatal("stale mutation accepted", e)
		}
	}
	if e := second.RetryJob(ctx, next, Retry{ReasonTimeout, now.Add(time.Hour)}, now); e != nil {
		t.Fatal(e)
	}
	if c, e := first.ClaimDue(ctx, now, now.Add(time.Minute), []JobKind{ArchiveJob}); e != nil || c != nil {
		t.Fatal("early retry", c, e)
	}
	if e := first.RecoverJob(ctx, extraction.Job.ID, now); e != nil {
		t.Fatal(e)
	}
	recovered := workClaim(t, first, ExtractionJob, now)
	if recovered.Job.Reason != ReasonOperatorRecovery {
		t.Fatal("recovery reason lost")
	}
	if e := first.RetryJob(ctx, recovered, Retry{ReasonAuth, now.Add(time.Hour)}, now); e != ErrWorkInvalid {
		t.Fatal("auth retry allowed", e)
	}
	if e := first.ParkJob(ctx, recovered, Reason("private provider error"), now); e != ErrWorkInvalid {
		t.Fatal("private reason allowed", e)
	}
	// Even before reclaim, expired workers cannot mutate.
	if e := first.ParkJob(ctx, recovered, ReasonAuth, now.Add(time.Minute)); e != ErrStaleClaim {
		t.Fatal("expired token allowed", e)
	}
}
func TestWorkArchiveVerifiedReceiptAndRecovery(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	source := sourceFixture()
	id := recordSource(t, s, source)
	if e := s.EnsureSourceWork(ctx, id, "v1"); e != nil {
		t.Fatal(e)
	}
	c := workClaim(t, s, ArchiveJob, workNow)
	key := "originals/" + *source.SHA256
	if e := s.PrepareArchive(ctx, c, key, workNow); e != nil {
		t.Fatal(e)
	}
	if e := s.PrepareArchive(ctx, c, key, workNow); e != nil {
		t.Fatal("same key", e)
	}
	if e := s.PrepareArchive(ctx, c, "other", workNow); e != ErrWorkEvidence {
		t.Fatal("key replaced", e)
	}
	good := VerifiedArchive{Verified: true, SourceID: id, SHA256: *source.SHA256, Size: *source.ByteSize, Key: key, VerifiedAt: workNow}
	for _, change := range []func(*VerifiedArchive){
		func(v *VerifiedArchive) { v.Verified = false }, func(v *VerifiedArchive) { v.SourceID++ }, func(v *VerifiedArchive) { v.SHA256 = strings.Repeat("b", 64) },
		func(v *VerifiedArchive) { v.Size++ }, func(v *VerifiedArchive) { v.Key = "wrong" }, func(v *VerifiedArchive) { v.VerifiedAt = time.Time{} },
		func(v *VerifiedArchive) { v.VerifiedAt = workNow.Add(-time.Second) }, func(v *VerifiedArchive) { v.VerifiedAt = workNow.Add(time.Second) },
	} {
		v := good
		change(&v)
		if e := s.CompleteArchive(ctx, c, v, workNow); e != ErrWorkEvidence {
			t.Fatal("unverified/mismatched archive accepted", v, e)
		}
	}
	if e := s.RetryJob(ctx, c, Retry{ReasonVerificationFailed, workNow.Add(time.Second)}, workNow); e != nil {
		t.Fatal(e)
	}
	s.Close()
	s = openTest(t, dir)
	c = workClaim(t, s, ArchiveJob, workNow.Add(time.Second))
	if c.Job.ArchiveKey == nil || *c.Job.ArchiveKey != key || c.Job.Reason != ReasonVerificationFailed {
		t.Fatal("pending verification lost")
	}
	good.VerifiedAt = workNow.Add(time.Second)
	if e := s.CompleteArchive(ctx, c, good, good.VerifiedAt); e != nil {
		t.Fatal(e)
	}
	j, e := s.Job(ctx, c.Job.ID)
	if e != nil || j.State != JobDone || j.VerifiedAt == nil || *j.ArchiveSize != *source.ByteSize {
		t.Fatal(j, e)
	}
	if e := s.ParkJob(ctx, c, ReasonAuth, good.VerifiedAt); e != ErrStaleClaim {
		t.Fatal("done mutated", e)
	}
	snap, e := s.SourceWork(ctx, id)
	if e != nil || snap.Jobs[0].State != JobPending {
		t.Fatal("archive changed extraction", snap, e)
	}
}
func TestWorkExtractionUsesExistingBoundResults(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	id, in := storedReceiptFixture(t, s, dir)
	if e := s.EnsureSourceWork(ctx, id, "v1"); e != nil {
		t.Fatal(e)
	}
	now := time.Now().UTC()
	c := workClaim(t, s, ExtractionJob, now)
	key, e := ReceiptAttemptKey(c)
	if e != nil {
		t.Fatal(e)
	}
	a, e := s.BeginReceiptAttempt(ctx, id, key)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.CompleteExtraction(ctx, c, a.ID, now); e != ErrWorkEvidence {
		t.Fatal("unfinished result accepted", e)
	}
	result := receiptResultFixture(t, in, receiptNulls, "", true, 200, "end_turn")
	if _, e = s.FinishReceiptAttempt(ctx, a.ID, result); e != nil {
		t.Fatal(e)
	}
	if e = s.CompleteExtraction(ctx, c, a.ID, now); e != nil {
		t.Fatal(e)
	}
	if _, e = s.ActiveReceiptResult(ctx, id); e != sql.ErrNoRows {
		t.Fatal("empty fabricated useful", e)
	}
	if e = s.EnsureSourceWork(ctx, id, "v2"); e != nil {
		t.Fatal(e)
	}
	v2 := workClaim(t, s, ExtractionJob, now)
	if e = s.CompleteExtraction(ctx, v2, a.ID, now); e != ErrWorkEvidence {
		t.Fatal("old-version result completed new job", e)
	}
	if r, e := s.JobReceiptResult(ctx, v2.Job.ID); e != nil || r != nil {
		t.Fatal("old-version result recovered for new job", e)
	}
	if e = s.ParkJob(ctx, v2, ReasonConfig, now); e != nil {
		t.Fatal(e)
	}
	other := sourceFixture()
	other.Key.MessageID = 2
	otherID := recordSource(t, s, other)
	if e = s.EnsureSourceWork(ctx, otherID, "v1"); e != nil {
		t.Fatal(e)
	}
	foreign := workClaim(t, s, ExtractionJob, now)
	if e = s.CompleteExtraction(ctx, foreign, a.ID, now); e != ErrWorkEvidence {
		t.Fatal("other source result bound", e)
	}
	if e = s.ParkJob(ctx, foreign, ReasonConfig, now); e != nil {
		t.Fatal(e)
	}
	for _, tc := range []struct {
		name        string
		status      int
		complete    bool
		unsupported bool
		want        error
	}{
		{"provider", 401, true, false, ErrWorkNonTerminal}, {"partial", 200, false, false, ErrWorkNonTerminal}, {"unsupported", 200, true, true, nil}, {"useful", 200, true, false, nil},
	} {
		if e = s.EnsureSourceWork(ctx, id, tc.name); e != nil {
			t.Fatal(e)
		}
		claim := workClaim(t, s, ExtractionJob, now)
		key, e = ReceiptAttemptKey(claim)
		if e != nil {
			t.Fatal(e)
		}
		a, e = s.BeginReceiptAttempt(ctx, id, key)
		if e != nil {
			t.Fatal(e)
		}
		input := in
		rows := ""
		if tc.unsupported {
			input.Images = append(input.Images[:0:0], input.Images...)
			input.Images[0].MediaType = "application/pdf"
		}
		if tc.name == "useful" {
			rows = receiptRow
		}
		r := receiptResultFixture(t, input, receiptNulls, rows, tc.complete, tc.status, "end_turn")
		if _, e = s.FinishReceiptAttempt(ctx, a.ID, r); e != nil {
			t.Fatal(e)
		}
		if e = s.CompleteExtraction(ctx, claim, a.ID, now); e != tc.want {
			t.Fatal(tc.name, e)
		}
		if tc.want != nil {
			if e = s.ParkJob(ctx, claim, ReasonProviderFailure, now); e != nil {
				t.Fatal(e)
			}
		}
	}
	active, e := s.ActiveReceiptResult(ctx, id)
	if e != nil || *active.Result.Rows[0].LineTotal != "1.200" {
		t.Fatal("exact money changed", e)
	}
	snap, e := s.SourceWork(ctx, id)
	if e != nil || snap.LatestResultStatus != "useful" || snap.UsefulResultAttemptID == nil || *snap.UsefulResultAttemptID != active.Attempt.ID {
		t.Fatal("snapshot result binding", e)
	}
}

func TestWorkPersistedResultRecoveredForSameJobAfterLeaseCrash(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	s := openTest(t, dir)
	id, in := storedReceiptFixture(t, s, dir)
	if e := s.EnsureSourceWork(ctx, id, "v1"); e != nil {
		t.Fatal(e)
	}
	now := time.Now().UTC()
	old := workClaim(t, s, ExtractionJob, now)
	key, e := ReceiptAttemptKey(old)
	if e != nil {
		t.Fatal(e)
	}
	a, e := s.BeginReceiptAttempt(ctx, id, key)
	if e != nil {
		t.Fatal(e)
	}
	r := receiptResultFixture(t, in, receiptNulls, receiptRow, true, 200, "end_turn")
	if _, e = s.FinishReceiptAttempt(ctx, a.ID, r); e != nil {
		t.Fatal(e)
	}
	s.Close()
	s = openTest(t, dir)
	now = now.Add(time.Minute)
	if n, e := s.ReclaimExpired(ctx, now); e != nil || n != 1 {
		t.Fatal(n, e)
	}
	current := workClaim(t, s, ExtractionJob, now)
	nextKey, e := ReceiptAttemptKey(current)
	if e != nil || nextKey == key {
		t.Fatal("provider retry key reused", e)
	}
	saved, e := s.JobReceiptResult(ctx, current.Job.ID)
	if e != nil || saved == nil || saved.Attempt.ID != a.ID {
		t.Fatal("persisted job evidence not recovered", e)
	}
	if e = s.CompleteExtraction(ctx, old, a.ID, now); e != ErrStaleClaim {
		t.Fatal("stale result completion allowed", e)
	}
	if e = s.CompleteExtraction(ctx, current, saved.Attempt.ID, now); e != nil {
		t.Fatal("same-job prior-claim evidence rejected", e)
	}
}

func TestWorkEnsureAtomicRollbackAndConcurrentReconcile(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	first, second := openTest(t, dir), openTest(t, dir)
	id := recordSource(t, first, sourceFixture())
	if _, e := first.db.Exec(`CREATE TRIGGER fail_archive BEFORE INSERT ON work_jobs WHEN NEW.kind='archive' BEGIN SELECT RAISE(ABORT,'synthetic failure'); END`); e != nil {
		t.Fatal(e)
	}
	if e := first.EnsureSourceWork(ctx, id, "v1"); e != ErrLedger {
		t.Fatal(e)
	}
	var count int
	if e := first.db.QueryRow(`SELECT count(*) FROM work_jobs`).Scan(&count); e != nil || count != 0 {
		t.Fatal("partial ensure committed", count, e)
	}
	if _, e := first.db.Exec(`DROP TRIGGER fail_archive`); e != nil {
		t.Fatal(e)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, s := range []*Store{first, second} {
		wg.Add(1)
		go func(s *Store) { defer wg.Done(); errs <- s.ReconcileSavedSources(ctx, "v1") }(s)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	if e := first.db.QueryRow(`SELECT count(*) FROM work_jobs`).Scan(&count); e != nil || count != 2 {
		t.Fatal("concurrent reconciliation duplicated", count, e)
	}
	execReject(t, first, `INSERT OR REPLACE INTO work_jobs(source_id,source_sha256,kind,version) SELECT source_id,source_sha256,kind,version FROM work_jobs LIMIT 1`)
	execReject(t, first, `UPDATE work_jobs SET source_sha256=? WHERE source_id=?`, strings.Repeat("f", 64), id)
	execReject(t, first, `DELETE FROM work_jobs WHERE source_id=?`, id)
}

func TestWorkKnownAlbumExactChatOrderAndPendingMembers(t *testing.T) {
	ctx := context.Background()
	s := openTest(t, t.TempDir())
	makeSource := func(chat, message int64, attachment int, pending bool, album string) int64 {
		source := sourceFixture()
		source.Key.ChatID = chat
		source.Key.MessageID = message
		source.Key.AttachmentIndex = attachment
		source.MediaGroupID = &album
		if pending {
			source.Status = "pending"
			source.SHA256 = nil
			source.BlobPath = nil
			source.ByteSize = nil
		}
		return recordSource(t, s, source)
	}
	// Insert backwards by message AND attachment, sharing album ID across chats.
	last := makeSource(-100123, 30, 0, false, "same-album")
	foreign := makeSource(-999, 1, 0, false, "same-album")
	second := makeSource(-100123, 10, 1, true, "same-album")
	first := makeSource(-100123, 10, 0, false, "same-album")
	makeSource(-100123, 5, 0, false, "different-album")
	album, e := s.KnownAlbum(ctx, -100123, "same-album")
	if e != nil {
		t.Fatal(e)
	}
	if album.ChatID != -100123 || album.MediaGroupID != "same-album" || len(album.Members) != 3 {
		t.Fatal("album scope", album)
	}
	var ids []int64
	var keys []contracts.SourceKey
	for _, member := range album.Members {
		ids = append(ids, member.Source.ID)
		keys = append(keys, member.Source.Key)
	}
	if !reflect.DeepEqual(ids, []int64{first, second, last}) {
		t.Fatal("exact member IDs/order", ids)
	}
	if !reflect.DeepEqual(keys, []contracts.SourceKey{{ChatID: -100123, MessageID: 10, AttachmentIndex: 0}, {ChatID: -100123, MessageID: 10, AttachmentIndex: 1}, {ChatID: -100123, MessageID: 30, AttachmentIndex: 0}}) {
		t.Fatal("attachment identity/order", keys)
	}
	if album.Members[1].Source.Status != "pending" || album.Members[1].Source.SHA256 != nil {
		t.Fatal("pending member lost/fabricated")
	}
	other, e := s.KnownAlbum(ctx, -999, "same-album")
	if e != nil || len(other.Members) != 1 || other.Members[0].Source.ID != foreign {
		t.Fatal("other chat scope", other, e)
	}
}
