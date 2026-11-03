package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/archive"
	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/extraction"
	"github.com/korjavin/chekky/internal/extraction/haiku"
	"github.com/korjavin/chekky/internal/notifications"
	"github.com/korjavin/chekky/internal/storage"
	"github.com/korjavin/chekky/internal/telegram"
)

type liveGate struct {
	revoked atomic.Bool
	calls   atomic.Int64
}

func (g *liveGate) Allows(id int64) bool { g.calls.Add(1); return id == -123 && !g.revoked.Load() }

type tripFunc func(*http.Request) (*http.Response, error)

func (f tripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
func response(status int, body []byte) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}
}

type archiveFunc struct {
	keyer *archive.R2
	run   func(context.Context, contracts.Source, io.ReaderAt) (archive.Receipt, error)
}

func (a archiveFunc) Key(s contracts.Source) (string, error) { return a.keyer.Key(s) }
func (a archiveFunc) Archive(ctx context.Context, s contracts.Source, b io.ReaderAt) (archive.Receipt, error) {
	return a.run(ctx, s, b)
}

type senderFunc func(context.Context, notifications.Action, telegram.Gate) telegram.OutputOutcome

func (s senderFunc) Send(ctx context.Context, a notifications.Action, g telegram.Gate) telegram.OutputOutcome {
	return s(ctx, a, g)
}

type harness struct {
	t             *testing.T
	r             *Runtime
	gate          *liveGate
	clock         atomic.Int64
	providerCalls atomic.Int64
	archiveCalls  atomic.Int64
	fixture       []byte
	data          []byte
	provider      func(*http.Request) (*http.Response, error)
}

func setup(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	db, err := storage.Open(context.Background(), dir)
	must(t, err)
	blobs, err := storage.NewBlobStore(dir, db)
	must(t, err)
	h := &harness{t: t, gate: &liveGate{}}
	h.clock.Store(time.Now().UTC().UnixNano())
	h.fixture, err = os.ReadFile("../extraction/haiku/testdata/receipt-synthetic.json")
	must(t, err)
	var b bytes.Buffer
	must(t, jpeg.Encode(&b, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil))
	h.data = b.Bytes()
	h.r = &Runtime{Store: db, Blobs: blobs, DataDir: dir, Gate: h.gate, Now: func() time.Time { return time.Unix(0, h.clock.Load()).UTC() }}
	h.r.Extractor, err = haiku.New(haiku.Options{APIKey: "synthetic-key", Transport: tripFunc(func(req *http.Request) (*http.Response, error) {
		call := h.providerCalls.Add(1)
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		if bytes.Contains(body, []byte("Private Sender")) || bytes.Contains(body, []byte("sender_user_id")) || bytes.Contains(body, []byte("forward_origin")) {
			t.Error("sender leaked to provider")
		}
		if !bytes.Contains(body, []byte(base64.StdEncoding.EncodeToString(h.data))) {
			t.Error("provider did not receive original bytes")
		}
		if h.provider != nil {
			return h.provider(req)
		}
		// Distinct executions must have distinct provider message evidence.
		body = bytes.Replace(h.fixture, []byte("msg_synthetic_receipt"), []byte(fmt.Sprintf("msg_synthetic_receipt_%d", call)), 1)
		return response(200, body), nil
	})})
	must(t, err)
	keyer, err := archive.NewR2(archive.Config{Endpoint: "https://0123456789abcdef0123456789abcdef.r2.cloudflarestorage.com", Bucket: "synthetic-private", Prefix: "originals/v1", AccessKeyID: "synthetic", SecretAccessKey: "synthetic"})
	must(t, err)
	h.r.Archiver = archiveFunc{keyer: keyer, run: func(ctx context.Context, s contracts.Source, b io.ReaderAt) (archive.Receipt, error) {
		h.archiveCalls.Add(1)
		w, err := h.r.Store.SourceWork(ctx, s.ID)
		if err != nil {
			return archive.Receipt{}, err
		}
		key, _ := keyer.Key(s)
		prepared := false
		for _, j := range w.Jobs {
			if j.Kind == storage.ArchiveJob && j.State == storage.JobRunning && j.ArchiveKey != nil && *j.ArchiveKey == key {
				prepared = true
			}
		}
		if !prepared {
			t.Error("upload called before PrepareArchive")
		}
		body, err := io.ReadAll(io.NewSectionReader(b, 0, *s.ByteSize+1))
		if err != nil {
			return archive.Receipt{}, err
		}
		if fmt.Sprintf("%x", sha256.Sum256(body)) != *s.SHA256 || int64(len(body)) != *s.ByteSize {
			t.Error("archive original changed")
		}
		if strings.Contains(key, "Private") {
			t.Error("provenance leaked to key")
		}
		return archive.Receipt{SourceID: s.ID, Key: key, SHA256: *s.SHA256, Size: *s.ByteSize, State: archive.Verified, VerifiedAt: h.r.now()}, nil
	}}
	h.r.Sender = senderFunc(func(context.Context, notifications.Action, telegram.Gate) telegram.OutputOutcome {
		return telegram.OutputOutcome{Status: telegram.OutputSent}
	})
	t.Cleanup(func() { h.r.Store.Close() })
	return h
}
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func (h *harness) advance(d time.Duration) { h.clock.Add(int64(d)) }
func (h *harness) accept(message int64, album string, data []byte, mime string) contracts.Source {
	return h.acceptChat(-123, message, album, data, mime)
}
func (h *harness) acceptChat(chat, message int64, album string, data []byte, mime string) contracts.Source {
	h.t.Helper()
	ctx := context.Background()
	offset, err := h.r.Store.TelegramOffset(ctx)
	must(h.t, err)
	size := int64(len(data))
	uid, name := int64(987), "Private Sender"
	m := &telegram.Message{MessageID: message, Date: 1793650000, Chat: telegram.Chat{ID: chat, Type: "group"}, From: &contracts.UserSnapshot{ID: &uid, FirstName: &name}}
	if album != "" {
		m.MediaGroupID = &album
	}
	attachment := telegram.Attachment{FileID: fmt.Sprintf("file-%d", message), FileUniqueID: fmt.Sprintf("unique-%d", message), FileSize: &size}
	if mime == "" {
		m.Photo = []telegram.Attachment{attachment}
	} else {
		attachment.MIMEType = mime
		m.Document = &attachment
	}
	must(h.t, (&telegram.Ingress{Gate: h.r.Gate, Store: h.r.Store}).Accept(ctx, offset, telegram.Update{UpdateID: offset, Message: m}))
	source, err := h.r.Store.SourceByKey(ctx, contracts.SourceKey{ChatID: chat, MessageID: message})
	must(h.t, err)
	return source
}
func (h *harness) capture(s contracts.Source, data []byte) contracts.Source {
	h.t.Helper()
	s, err := h.r.Blobs.Capture(context.Background(), s, bytes.NewReader(data), storage.BlobCheck{Size: int64(len(data))})
	must(h.t, err)
	must(h.t, h.r.Store.FinishTelegramCapture(context.Background(), s.ID, "captured"))
	return s
}
func (h *harness) saved(message int64, album string) contracts.Source {
	return h.capture(h.accept(message, album, h.data, ""), h.data)
}
func (h *harness) job(s contracts.Source, k storage.JobKind) storage.Job {
	h.t.Helper()
	w, err := h.r.Store.SourceWork(context.Background(), s.ID)
	must(h.t, err)
	for _, j := range w.Jobs {
		if j.Kind == k {
			return j
		}
	}
	h.t.Fatal("missing job")
	return storage.Job{}
}
func (h *harness) restart() {
	h.t.Helper()
	must(h.t, h.r.Store.Close())
	db, err := storage.Open(context.Background(), h.r.DataDir)
	must(h.t, err)
	h.r.Store = db
	h.r.Blobs, err = storage.NewBlobStore(h.r.DataDir, db)
	must(h.t, err)
	_, err = h.r.Blobs.Recover(context.Background())
	must(h.t, err)
	h.r.albums = nil
}
func (h *harness) texts() []storage.Notification {
	h.t.Helper()
	due, err := h.r.Store.DueNotifications(context.Background(), h.r.now(), 1000)
	must(h.t, err)
	var texts []storage.Notification
	for _, n := range due {
		if n.Intent.Kind == storage.TextNotification {
			texts = append(texts, n)
		}
	}
	return texts
}

func TestIngressToIndependentJobsAndRealSender(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	s := h.saved(10, "")
	metadata, err := h.r.Store.SourceMetadata(ctx, s.ID)
	must(t, err)
	if s.ReceivedAt.Unix() != 1793650000 || metadata.SenderUserID == nil || *metadata.SenderUserID != 987 {
		t.Fatal("receive date/sender not durable")
	}
	w, err := h.r.Store.SourceWork(ctx, s.ID)
	must(t, err)
	if len(w.Jobs) != 0 {
		t.Fatal("capture implicitly enqueued")
	}
	h.restart() // source committed before enqueue
	must(t, h.r.CaptureSettled(ctx))
	must(t, h.r.PlanOutput(ctx))
	var actions []notifications.Action
	h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
		actions = append(actions, a)
		return telegram.OutputOutcome{Status: telegram.OutputSent}
	})
	must(t, h.r.Deliver(ctx))
	if len(actions) != 1 || actions[0].Emoji != notifications.StoredEmoji {
		t.Fatal("missing independent stored acknowledgement")
	}
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	must(t, h.r.WorkOne(ctx, storage.ArchiveJob))
	if h.job(s, storage.ExtractionJob).State != storage.JobDone || h.job(s, storage.ArchiveJob).VerifiedAt == nil {
		t.Fatal("jobs not independently completed")
	}
	record, err := h.r.Store.JobReceiptResult(ctx, h.job(s, storage.ExtractionJob).ID)
	must(t, err)
	if !record.Result.Useful() || record.Result.ReportedComplete || record.Result.Headers.Currency != nil || len(record.Result.RawResponse) == 0 {
		t.Fatal("partial evidence changed")
	}
	if record.Attempt.ReferenceDate != "2026-11-02" {
		t.Fatal("wrong reference date")
	}
	must(t, h.r.PlanOutput(ctx))
	texts := h.texts()
	if len(texts) != 1 {
		t.Fatal("expected one summary")
	}
	var payload intentPayload
	must(t, json.Unmarshal(texts[0].Intent.Payload, &payload))
	if !strings.Contains(payload.Action.Text, "сумма 1,200 EUR (по умолчанию)") || strings.Contains(payload.Action.Text, "Private") || !strings.Contains(payload.Action.Text, "позиций: 1") {
		t.Fatal("dishonest summary")
	}
	// Exercise the actual Sender/getChat preflight and real ledger gate. Only
	// the transport is synthetic; both calls must see committed attempted state.
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	textCalls, reactions := 0, 0
	http.DefaultTransport = tripFunc(func(req *http.Request) (*http.Response, error) {
		n, err := h.r.Store.Notification(req.Context(), texts[0].ID)
		if err != nil {
			return nil, err
		}
		if n.State != storage.DeliveryAttempted && n.State != storage.DeliverySent {
			t.Error("network before mark-attempted")
		}
		switch {
		case strings.HasSuffix(req.URL.Path, "getChat"):
			return response(200, []byte(`{"ok":true,"result":{"id":-123,"type":"group"}}`)), nil
		case strings.HasSuffix(req.URL.Path, "sendMessage"):
			textCalls++
			body, _ := io.ReadAll(req.Body)
			if !bytes.Contains(body, []byte(`"message_id":10`)) || bytes.Contains(body, []byte("Private Sender")) {
				t.Error("wrong reply target/privacy")
			}
			return response(200, []byte(`{"ok":true,"result":{"message_id":100,"chat":{"id":-123,"type":"group"}}}`)), nil
		case strings.HasSuffix(req.URL.Path, "setMessageReaction"):
			reactions++
			return response(200, []byte(`{"ok":true,"result":true}`)), nil
		default:
			t.Error("unexpected network")
			return nil, errors.New("unexpected network")
		}
	})
	h.r.Sender = telegram.NewSender(telegram.NewClient("123:synthetic"))
	must(t, h.r.Deliver(ctx))
	h.restart()
	must(t, h.r.PlanOutput(ctx))
	must(t, h.r.Deliver(ctx))
	if textCalls != 1 || reactions != 1 || h.providerCalls.Load() != 1 || h.archiveCalls.Load() != 1 {
		t.Fatal("duplicate inference/output or missing reaction")
	}
	verified, err := h.r.Blobs.VerifiedSource(ctx, s.Key)
	must(t, err)
	if *verified.SHA256 != *s.SHA256 {
		t.Fatal("original changed")
	}
}

func TestRestartAttemptEvidenceAndStaleClaim(t *testing.T) {
	for _, finished := range []bool{false, true} {
		t.Run(fmt.Sprint(finished), func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			s := h.saved(1, "")
			must(t, h.r.Reconcile(ctx))
			now := h.r.now()
			c, err := h.r.Store.ClaimDue(ctx, now, now.Add(claimLease), []storage.JobKind{storage.ExtractionJob})
			must(t, err)
			key, err := storage.ReceiptAttemptKey(*c)
			must(t, err)
			a, err := h.r.Store.BeginReceiptAttempt(ctx, s.ID, key)
			must(t, err)
			if finished {
				in, err := extraction.OriginalReceiptInput(s, h.data)
				must(t, err)
				result, err := h.r.Extractor.ExtractReceipt(ctx, in)
				must(t, err)
				_, err = h.r.Store.FinishReceiptAttempt(ctx, a.ID, result)
				must(t, err)
			}
			h.restart()
			h.advance(claimLease + time.Second)
			_, err = h.r.Store.ReclaimExpired(ctx, h.r.now())
			must(t, err)
			must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
			if h.providerCalls.Load() != 1 || h.job(s, storage.ExtractionJob).State != storage.JobDone {
				t.Fatal("orphan/recovered evidence caused duplicate inference")
			}
			record, err := h.r.Store.JobReceiptResult(ctx, c.Job.ID)
			must(t, err)
			if !finished && record.Attempt.AttemptKey == key {
				t.Fatal("new execution reused orphan claim key")
			}
			if finished && record.Attempt.ID != a.ID {
				t.Fatal("persisted evidence not reused")
			}
			if err := h.r.Store.CompleteExtraction(ctx, *c, record.Attempt.ID, h.r.now()); !errors.Is(err, storage.ErrStaleClaim) {
				t.Fatal("stale completion accepted")
			}
		})
	}
}

func TestUnknownUploadMustVerifyAgainAndDoesNotBlockExtraction(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	s := h.saved(1, "")
	must(t, h.r.Reconcile(ctx))
	original := h.r.Archiver.(archiveFunc)
	h.r.Archiver = archiveFunc{keyer: original.keyer, run: func(context.Context, contracts.Source, io.ReaderAt) (archive.Receipt, error) {
		return archive.Receipt{State: archive.Unverified, PutOutcome: archive.Unknown}, &archive.Error{Kind: archive.Retryable}
	}}
	must(t, h.r.WorkOne(ctx, storage.ArchiveJob))
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	must(t, h.r.PlanOutput(ctx))
	if h.job(s, storage.ArchiveJob).State != storage.JobRetry || len(h.texts()) != 1 {
		t.Fatal("R2 outage blocked extraction/summary")
	}
	h.restart()
	h.advance(time.Minute)
	h.r.Archiver = original
	must(t, h.r.WorkOne(ctx, storage.ArchiveJob))
	if h.archiveCalls.Load() != 1 || h.job(s, storage.ArchiveJob).State != storage.JobDone {
		t.Fatal("upload was not freshly verified")
	}
	// Verification from the previous claim cannot complete a reclaimed upload.
	s2 := h.saved(2, "")
	must(t, h.r.Reconcile(ctx))
	now := h.r.now()
	c, err := h.r.Store.ClaimDue(ctx, now, now.Add(claimLease), []storage.JobKind{storage.ArchiveJob})
	must(t, err)
	key, err := original.Key(s2)
	must(t, err)
	must(t, h.r.Store.PrepareArchive(ctx, *c, key, now))
	v := storage.VerifiedArchive{Verified: true, SourceID: s2.ID, SHA256: *s2.SHA256, Size: *s2.ByteSize, Key: key, VerifiedAt: now}
	h.advance(claimLease + time.Second)
	_, err = h.r.Store.ReclaimExpired(ctx, h.r.now())
	must(t, err)
	next, err := h.r.Store.ClaimDue(ctx, h.r.now(), h.r.now().Add(claimLease), []storage.JobKind{storage.ArchiveJob})
	must(t, err)
	if err := h.r.Store.CompleteArchive(ctx, *next, v, h.r.now()); !errors.Is(err, storage.ErrWorkEvidence) {
		t.Fatal("old verification reused")
	}
}

func TestScopeRevocationDeniesJobsAndOutput(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	s := h.saved(1, "")
	h.gate.revoked.Store(true)
	must(t, h.r.Reconcile(ctx))
	w, err := h.r.Store.SourceWork(ctx, s.ID)
	must(t, err)
	if len(w.Jobs) != 0 {
		t.Fatal("unauthorized source enqueued")
	}
	h.gate.revoked.Store(false)
	must(t, h.r.Reconcile(ctx))
	must(t, h.r.PlanOutput(ctx))
	h.gate.revoked.Store(true)
	h.r.Sender = senderFunc(func(context.Context, notifications.Action, telegram.Gate) telegram.OutputOutcome {
		t.Error("revoked output dispatched")
		return telegram.OutputOutcome{}
	})
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	must(t, h.r.WorkOne(ctx, storage.ArchiveJob))
	must(t, h.r.Deliver(ctx))
	if h.providerCalls.Load() != 0 || h.archiveCalls.Load() != 0 || h.job(s, storage.ExtractionJob).Reason != storage.ReasonScopeRevoked {
		t.Fatal("revoked work escaped")
	}
	h.gate.revoked.Store(false)
	must(t, h.r.Store.RecoverJob(ctx, h.job(s, storage.ExtractionJob).ID, h.r.now()))
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	if h.job(s, storage.ExtractionJob).State != storage.JobDone {
		t.Fatal("explicit recovery failed")
	}
}

func TestSlowArchiveDoesNotBlockExtractionCaptureOrShutdown(t *testing.T) {
	h := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := h.saved(1, "")
	must(t, h.r.Reconcile(ctx))
	started, stopped, summary := make(chan struct{}), make(chan struct{}), make(chan struct{}, 1)
	original := h.r.Archiver.(archiveFunc)
	h.r.Archiver = archiveFunc{keyer: original.keyer, run: func(ctx context.Context, _ contracts.Source, _ io.ReaderAt) (archive.Receipt, error) {
		deadline, ok := ctx.Deadline()
		if !ok || !deadline.Before(time.Now().Add(claimLease)) {
			t.Error("operation not bounded below lease")
		}
		close(started)
		<-ctx.Done()
		close(stopped)
		return archive.Receipt{}, &archive.Error{Kind: archive.Canceled}
	}}
	h.r.Sender = senderFunc(func(_ context.Context, a notifications.Action, _ telegram.Gate) telegram.OutputOutcome {
		if a.Kind == notifications.Reply {
			summary <- struct{}{}
		}
		return telegram.OutputOutcome{Status: telegram.OutputSent}
	})
	result := make(chan error, 1)
	go func() { result <- h.r.Run(ctx, func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("archive did not start")
	}
	select {
	case <-summary:
	case <-time.After(5 * time.Second):
		t.Fatal("slow archive blocked extraction/output")
	}
	second := h.saved(2, "")
	if second.Status != "stored" {
		t.Fatal("slow archive blocked capture")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker leaked after cancellation")
	}
	select {
	case <-stopped:
	default:
		t.Fatal("network not cancelled")
	}
	if h.job(s, storage.ArchiveJob).State != storage.JobRunning {
		t.Fatal("cancellation fabricated done/permanent failure")
	}
}

func TestArchiveTypedFailuresAndVerificationRequirements(t *testing.T) {
	for _, kind := range []archive.Kind{archive.Authentication, archive.Configuration, archive.Conflict, archive.InvalidSource, archive.Retryable} {
		t.Run(string(kind), func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			s := h.saved(1, "")
			must(t, h.r.Reconcile(ctx))
			original := h.r.Archiver.(archiveFunc)
			h.r.Archiver = archiveFunc{keyer: original.keyer, run: func(context.Context, contracts.Source, io.ReaderAt) (archive.Receipt, error) {
				return archive.Receipt{}, &archive.Error{Kind: kind}
			}}
			must(t, h.r.WorkOne(ctx, storage.ArchiveJob))
			j := h.job(s, storage.ArchiveJob)
			want := storage.JobParked
			if kind == archive.Retryable {
				want = storage.JobRetry
			}
			if j.State != want || j.VerifiedAt != nil {
				t.Fatal("typed failure mapping lost")
			}
		})
	}
	for _, mode := range []string{"put_only", "zero_time", "wrong_key", "old_time"} {
		t.Run(mode, func(t *testing.T) {
			h := setup(t)
			ctx := context.Background()
			s := h.saved(1, "")
			must(t, h.r.Reconcile(ctx))
			original := h.r.Archiver.(archiveFunc)
			h.r.Archiver = archiveFunc{keyer: original.keyer, run: func(ctx context.Context, s contracts.Source, b io.ReaderAt) (archive.Receipt, error) {
				v, err := original.Archive(ctx, s, b)
				if err != nil {
					return v, err
				}
				switch mode {
				case "put_only":
					v.State = archive.Unverified
				case "zero_time":
					v.VerifiedAt = time.Time{}
				case "wrong_key":
					v.Key = "wrong"
				case "old_time":
					v.VerifiedAt = h.r.now().Add(-time.Second)
				}
				return v, nil
			}}
			must(t, h.r.WorkOne(ctx, storage.ArchiveJob))
			j := h.job(s, storage.ArchiveJob)
			if j.State == storage.JobDone || j.VerifiedAt != nil {
				t.Fatal("unverified/mismatched receipt completed job")
			}
		})
	}
}

func TestOperatorRecoveryCanRetryPreviouslyPermanentProviderFailure(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	s := h.saved(1, "")
	must(t, h.r.Reconcile(ctx))
	h.provider = func(*http.Request) (*http.Response, error) {
		return response(401, []byte(`{"error":{"type":"authentication_error"}}`)), nil
	}
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	j := h.job(s, storage.ExtractionJob)
	if j.State != storage.JobParked || j.Reason != storage.ReasonAuth {
		t.Fatal("auth not parked")
	}
	h.provider = nil
	must(t, h.r.Store.RecoverJob(ctx, j.ID, h.r.now()))
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	if h.providerCalls.Load() != 2 || h.job(s, storage.ExtractionJob).State != storage.JobDone {
		t.Fatal("explicit recovery reused permanent failure instead of retrying")
	}
}

func TestLatestJobFailureDoesNotReannouncePriorUsefulVersion(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	s := h.saved(1, "")
	must(t, h.r.Store.EnsureSourceWork(ctx, s.ID, "historical-pipeline-v1"))
	now := h.r.now()
	c, err := h.r.Store.ClaimDue(ctx, now, now.Add(claimLease), []storage.JobKind{storage.ExtractionJob})
	must(t, err)
	key, err := storage.ReceiptAttemptKey(*c)
	must(t, err)
	a, err := h.r.Store.BeginReceiptAttempt(ctx, s.ID, key)
	must(t, err)
	input, err := extraction.OriginalReceiptInput(s, h.data)
	must(t, err)
	result, err := h.r.Extractor.ExtractReceipt(ctx, input)
	must(t, err)
	_, err = h.r.Store.FinishReceiptAttempt(ctx, a.ID, result)
	must(t, err)
	must(t, h.r.Store.CompleteExtraction(ctx, *c, a.ID, h.r.now()))
	must(t, h.r.Reconcile(ctx))
	h.provider = func(*http.Request) (*http.Response, error) {
		return response(503, []byte(`{"error":{"type":"overloaded_error"}}`)), nil
	}
	must(t, h.r.WorkOne(ctx, storage.ExtractionJob))
	must(t, h.r.PlanOutput(ctx))
	if len(h.texts()) != 0 {
		t.Fatal("old useful result presented as newly extracted")
	}
	active, err := h.r.Store.ActiveReceiptResult(ctx, s.ID)
	must(t, err)
	if active.Attempt.ID != a.ID {
		t.Fatal("provider failure erased prior useful result")
	}
}

func TestDatabaseFailureDoesNotParkAsEvidence(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	s := h.saved(1, "")
	must(t, h.r.Reconcile(ctx))
	must(t, h.r.Store.Close())
	if err := h.r.WorkOne(ctx, storage.ExtractionJob); !errors.Is(err, storage.ErrLedger) {
		t.Fatal("DB failure misclassified")
	}
	h.restart()
	if h.job(s, storage.ExtractionJob).State != storage.JobPending {
		t.Fatal("DB failure fabricated evidence failure")
	}
}
