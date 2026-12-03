package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/korjavin/chekky/internal/archive"
	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/extraction"
	"github.com/korjavin/chekky/internal/extraction/haiku"
	"github.com/korjavin/chekky/internal/notifications"
	"github.com/korjavin/chekky/internal/storage"
	"github.com/korjavin/chekky/internal/telegram"
)

// ExtractionVersion binds the full receipt prompt/schema, original input and
// taxonomy. Changing this pipeline requires a new explicit version.
const ExtractionVersion = "haiku-receipt-v1.original-as-is-v1.categories-v1"

// PDFExtractionVersion changes only document work. Photos retain their released
// version, attempts and output identities.
const PDFExtractionVersion = haiku.PDFReceiptSchemaVersion + "." + extraction.PDFOriginalInputVersion + "." + haiku.TaxonomyVersion

type extractionPolicy struct{ pdf bool }

func policyFor(s contracts.Source) extractionPolicy {
	return extractionPolicy{pdf: s.MIMEType != nil && *s.MIMEType == "application/pdf"}
}
func (p extractionPolicy) version() string {
	if p.pdf {
		return PDFExtractionVersion
	}
	return ExtractionVersion
}
func (p extractionPolicy) input(s contracts.Source, b []byte) (haiku.Input, error) {
	if p.pdf {
		return extraction.OriginalPDFReceiptInput(s, b)
	}
	return extraction.OriginalReceiptInput(s, b)
}

// matches supplements the exact-job attempt binding with the selected source's
// known adapter contract. A photo result on a PDF job is never PDF evidence.
func (p extractionPolicy) matches(s contracts.Source, j storage.Job, result haiku.ReceiptResult) bool {
	v := result.Provenance
	reference, err := extraction.ReferenceDate(s.ReceivedAt)
	if err != nil || s.SHA256 == nil || j.SourceID != s.ID || j.SourceSHA256 != *s.SHA256 || j.Version != p.version() || v.SourceSHA256 != *s.SHA256 || v.ReferenceDate != reference || v.TaxonomyVersion != haiku.TaxonomyVersion {
		return false
	}
	if p.pdf {
		return v.PromptVersion == haiku.PDFReceiptPromptVersion && v.SchemaVersion == haiku.PDFReceiptSchemaVersion && v.PreprocessorVersion == extraction.PDFOriginalInputVersion && v.Document != nil && s.ByteSize != nil && v.Document.SHA256 == *s.SHA256 && v.Document.ByteSize == *s.ByteSize && len(v.Images) == 0 && v.Coverage == (haiku.Coverage{})
	}
	return v.PromptVersion == haiku.ReceiptPromptVersion && v.SchemaVersion == haiku.ReceiptSchemaVersion && v.PreprocessorVersion == extraction.OriginalPreprocessorVersion && v.Document == nil && result.PDFRejection == nil && len(v.Images) == 1 && v.Images[0].SHA256 == *s.SHA256
}

func (p extractionPolicy) eligible(s contracts.Source, j storage.Job) bool {
	return s.Status == "stored" && s.SHA256 != nil && j.SourceID == s.ID && j.SourceSHA256 == *s.SHA256 && j.Version == p.version()
}

func (p extractionPolicy) rejection(result haiku.ReceiptResult) bool {
	return p.pdf && result.Status == "unsupported" && result.Failure != nil && !result.Failure.Retryable && !result.Useful() && result.Headers == (haiku.ReceiptHeaders{}) && len(result.Rows) == 0 && result.PDFRejection != nil && pdfRejection(result.PDFRejection.Reason) != ""
}
func (p extractionPolicy) terminal(result haiku.ReceiptResult) bool {
	if p.pdf && result.Status == "unsupported" {
		return p.rejection(result)
	}
	if p.pdf && (result.Failure != nil || !result.StructuralValid || result.Provenance.Document == nil || !result.Provenance.Document.WholeOriginalIncluded) {
		return false
	}
	return terminal(result)
}

const (
	claimLease       = 3 * time.Minute
	operationTimeout = 100 * time.Second // includes the entire R2 PUT + GET
	cleanupTimeout   = 5 * time.Second
	outputTimeout    = 40 * time.Second
	outputWindow     = time.Minute
	maxAttempts      = 5
	albumQuiet       = 2 * time.Second
)

var ErrRuntime = errors.New("launch runtime local operation failed; operator inspection required")

type Extractor interface {
	ExtractReceipt(context.Context, haiku.Input) (haiku.ReceiptResult, error)
}
type Archiver interface {
	Key(contracts.Source) (string, error)
	Archive(context.Context, contracts.Source, io.ReaderAt) (archive.Receipt, error)
}
type Sender interface {
	Send(context.Context, notifications.Action, telegram.Gate) telegram.OutputOutcome
}

type CorrectionInterpreter interface {
	InterpretCorrection(context.Context, haiku.CorrectionInput) (haiku.CorrectionResult, error)
}

// Runtime composes the public child APIs. Gate must be safe for concurrent
// current authorization checks. One worker per kind isolates network latency.
// All private source/result/payload data stays out of diagnostics.
type Runtime struct {
	Store       *storage.Store
	Blobs       *storage.BlobStore
	DataDir     string
	Gate        telegram.Gate
	Extractor   Extractor
	Interpreter CorrectionInterpreter
	Archiver    Archiver
	Sender      Sender
	Operator    io.Writer
	Now         func() time.Time
	// Output planning/delivery is serialized; capture settlement only ensures
	// failure intents and does not touch this debounce state.
	albums     map[string]albumObservation
	operatorMu sync.Mutex
}

func (r *Runtime) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}
func (r *Runtime) authorized(s contracts.Source) bool {
	return r.Gate != nil && s.Key.ChatID < 0 && r.Gate.Allows(s.Key.ChatID)
}

// Reconcile repairs the source-commit-before-enqueue gap and upgrades saved PDFs
// through normal version-keyed enqueue. Archive identity is independent.
func (r *Runtime) Reconcile(ctx context.Context) error {
	sources, err := r.Store.Sources(ctx)
	if err != nil {
		return err
	}
	for _, s := range sources {
		if s.Status == "stored" && r.authorized(s) {
			if err := r.Store.EnsureSourceWork(ctx, s.ID, policyFor(s).version()); err != nil {
				return err
			}
		}
	}
	return nil
}

// RearmParked runs once per process start, before the workers: it re-arms
// auth/config-parked extraction jobs the worker would still run, through the
// same Store.RecoverJob transition as -recover-job. A start is the trigger,
// not evidence that credentials were repaired.
func (r *Runtime) RearmParked(ctx context.Context) (int, error) {
	parked, err := r.Store.CredentialParkedExtractions(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, j := range parked {
		s, err := r.Store.Source(ctx, j.SourceID)
		if err != nil {
			return n, err
		}
		// Same checks as WorkOne: otherwise the job would just park again.
		if !r.authorized(s) || !policyFor(s).eligible(s, j) {
			continue
		}
		if err := r.Store.RecoverJob(ctx, j.ID, r.now()); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// Run owns bounded loops and waits for all cancellation/cleanup before returning.
// Poll is the single existing Poller.Run, with settled capture callbacks wired
// by the entrypoint. No output/provider operation runs on its capture path.
func (r *Runtime) Run(ctx context.Context, poll func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	loops := []func(context.Context) error{
		poll,
		func(ctx context.Context) error {
			return repeat(ctx, func() error {
				if err := r.Reconcile(ctx); err != nil {
					return err
				}
				_, err := r.Store.ReclaimExpired(ctx, r.now())
				return err
			})
		},
		func(ctx context.Context) error {
			return repeat(ctx, func() error { return r.WorkOne(ctx, storage.ExtractionJob) })
		},
		func(ctx context.Context) error {
			return repeat(ctx, func() error { return r.WorkOne(ctx, storage.ArchiveJob) })
		},
		func(ctx context.Context) error {
			return repeat(ctx, func() error { return r.Deliver(ctx) })
		},
		func(ctx context.Context) error {
			return repeat(ctx, func() error {
				// One correction loop sends each outcome before interpreting the
				// next event, retaining deterministic source order on normal runs.
				if err := r.DeliverCorrections(ctx); err != nil {
					return err
				}
				return r.WorkCorrection(ctx)
			})
		},
	}
	type loopResult struct {
		err  error
		name string
	}
	names := []string{"poller", "reconcile", "extraction", "archive", "output", "correction"}
	results := make(chan loopResult, len(loops))
	for i, loop := range loops {
		go func(f func(context.Context) error, name string) { results <- loopResult{f(ctx), name} }(loop, names[i])
	}
	first := <-results
	cancel()
	for range loops[1:] {
		<-results
	}
	if first.err == nil || errors.Is(first.err, context.Canceled) || errors.Is(first.err, context.DeadlineExceeded) {
		return ctx.Err()
	}
	return safeLoopFailure(first.name, first.err)
}

// Preserve only canonical, content-free causes, never the original wrapper:
// even an error wrapping a safe sentinel can contain credentials or receipt data.
func safeLoopFailure(loop string, err error) error {
	for _, safe := range []error{
		telegram.ErrConflict, telegram.ErrAuth, telegram.ErrProtocol,
		storage.ErrTelegramIntentConflict, storage.ErrLedger, storage.ErrWorkInvalid,
		storage.ErrWorkNotFound, storage.ErrWorkEvidence, storage.ErrWorkNonTerminal,
		storage.ErrNotificationConflict,
	} {
		if errors.Is(err, safe) {
			return fmt.Errorf("%w: loop=%s cause=%w", ErrRuntime, loop, safe)
		}
	}
	// Poller's local errors are fixed strings but lack typed sentinels. Copy
	// only an exact member of its safe vocabulary, without retaining its chain.
	for _, message := range []string{
		"read Telegram cursor failed", "persist Telegram inbox/cursor failed",
		"read Telegram inbox failed", "read Telegram source failed",
		"verify captured original failed", "persist capture outcome failed",
		"persist fetch attempt failed", "capture original failed; not acknowledged as saved",
		"write operator status failed",
	} {
		if err.Error() == message {
			return fmt.Errorf("%w: loop=%s cause=%s", ErrRuntime, loop, message)
		}
	}
	return fmt.Errorf("%w: loop=%s cause=unclassified_failure", ErrRuntime, loop)
}
func repeat(ctx context.Context, step func() error) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := step(); err != nil && !errors.Is(err, storage.ErrStaleClaim) && !errors.Is(err, storage.ErrNotificationSuppressed) {
			return err
		}
		t := time.NewTimer(250 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

func (r *Runtime) WorkOne(ctx context.Context, kind storage.JobKind) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	now := r.now()
	c, err := r.Store.ClaimDue(ctx, now, now.Add(claimLease), []storage.JobKind{kind})
	if err != nil || c == nil {
		return err
	}
	s, err := r.Store.Source(ctx, c.Job.SourceID)
	if err != nil {
		return err
	}
	if !r.authorized(s) {
		return r.park(ctx, *c, storage.ReasonScopeRevoked)
	}
	if kind == storage.ExtractionJob && !policyFor(s).eligible(s, c.Job) || kind == storage.ArchiveJob && c.Job.Version != storage.ArchiveVersion {
		return r.park(ctx, *c, storage.ReasonConfig)
	}
	op, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	if kind == storage.ExtractionJob {
		return r.extract(op, ctx, *c, s)
	}
	return r.archive(op, ctx, *c, s)
}

// original reads only the verified, immutable bounded original. It never
// consults sender metadata or manufactures a derivative.
func (r *Runtime) original(ctx context.Context, s contracts.Source) (contracts.Source, []byte, error) {
	s, err := r.Blobs.VerifiedSource(ctx, s.Key)
	if err != nil {
		return s, nil, err
	}
	if s.ByteSize == nil || *s.ByteSize <= 0 || *s.ByteSize > archive.MaxOriginalSize || s.BlobPath == nil {
		return s, nil, ErrRuntime
	}
	f, err := os.Open(filepath.Join(r.DataDir, *s.BlobPath))
	if err != nil {
		return s, nil, ErrRuntime
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, *s.ByteSize+1))
	if err != nil {
		return s, nil, ErrRuntime
	}
	h := sha256.Sum256(b)
	if int64(len(b)) != *s.ByteSize || s.SHA256 == nil || hex.EncodeToString(h[:]) != *s.SHA256 {
		return s, nil, ErrRuntime
	}
	return s, b, ctx.Err()
}
func terminal(result haiku.ReceiptResult) bool {
	return result.Status == "useful" && result.Useful() || result.Status == "empty" || result.Status == "unsupported"
}
func (r *Runtime) extract(op, parent context.Context, c storage.Claim, s contracts.Source) error {
	policy := policyFor(s)
	prior, err := r.Store.JobReceiptResult(op, c.Job.ID)
	if err != nil {
		if errors.Is(err, storage.ErrWorkEvidence) {
			return r.park(parent, c, storage.ReasonVerificationFailed)
		}
		return err
	}
	if prior != nil {
		if !policy.matches(s, c.Job, prior.Result) {
			return r.park(parent, c, storage.ReasonVerificationFailed)
		}
		if policy.terminal(prior.Result) {
			return r.completeExtraction(op, c, prior.Attempt.ID)
		}
		if c.Job.Reason != storage.ReasonOperatorRecovery && prior.Result.Failure != nil && !prior.Result.Failure.Retryable {
			return r.extractionFailure(parent, c, prior.Result)
		}
		if c.Job.Reason != storage.ReasonOperatorRecovery && c.Job.Attempts > maxAttempts {
			return r.park(parent, c, storage.ReasonProviderFailure)
		}
	}
	s, b, err := r.original(op, s)
	if err != nil {
		return err
	}
	input, err := policy.input(s, b)
	if err != nil {
		return ErrRuntime
	}
	key, err := storage.ReceiptAttemptKey(c)
	if err != nil {
		return err
	}
	a, err := r.Store.BeginReceiptAttempt(op, s.ID, key)
	if err != nil {
		return err
	}
	if !r.authorized(s) {
		return r.park(parent, c, storage.ReasonScopeRevoked)
	}
	if err := op.Err(); err != nil {
		return err
	}
	result, _ := r.Extractor.ExtractReceipt(op, input)
	// Preserve a returned adapter result/raw evidence even when shutdown canceled
	// inference. Cleanup is bounded and never starts a fresh network operation.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(parent), cleanupTimeout)
	defer cancel()
	record, err := r.Store.FinishReceiptAttempt(cleanup, a.ID, result)
	if err != nil {
		return ErrRuntime
	}
	if parent.Err() != nil {
		return parent.Err()
	}
	if !policy.matches(s, c.Job, record.Result) {
		return r.park(parent, c, storage.ReasonVerificationFailed)
	}
	if policy.terminal(record.Result) {
		return r.completeExtraction(parent, c, record.Attempt.ID)
	}
	return r.extractionFailure(parent, c, record.Result)
}

func (r *Runtime) completeExtraction(ctx context.Context, c storage.Claim, attemptID int64) error {
	err := r.Store.CompleteExtraction(ctx, c, attemptID, r.now())
	if errors.Is(err, storage.ErrWorkEvidence) {
		return r.park(ctx, c, storage.ReasonVerificationFailed)
	}
	return err
}
func (r *Runtime) extractionFailure(ctx context.Context, c storage.Claim, result haiku.ReceiptResult) error {
	reason, retry := storage.ReasonProviderFailure, true
	if f := result.Failure; f != nil {
		retry = f.Retryable
		switch f.Code {
		case "http_auth", "http_permission", "credential_required":
			reason, retry = storage.ReasonAuth, false
		case "http_billing", "http_invalid_request", "http_not_found", "invalid_options":
			reason, retry = storage.ReasonConfig, false
		case "http_rate_limit":
			reason = storage.ReasonRateLimited
		case "http_unavailable", "transport", "response_read":
			reason = storage.ReasonUnavailable
		}
	}
	return r.fail(ctx, c, reason, retry)
}
func (r *Runtime) archive(op, parent context.Context, c storage.Claim, s contracts.Source) error {
	s, b, err := r.original(op, s)
	if err != nil {
		return err
	}
	key, err := r.Archiver.Key(s)
	if err != nil {
		return r.archiveFailure(parent, c, err)
	}
	if err = r.Store.PrepareArchive(op, c, key, r.now()); err != nil {
		if errors.Is(err, storage.ErrWorkEvidence) || errors.Is(err, storage.ErrWorkInvalid) {
			return r.park(parent, c, storage.ReasonVerificationFailed)
		}
		return err
	}
	if !r.authorized(s) {
		return r.park(parent, c, storage.ReasonScopeRevoked)
	}
	if err := op.Err(); err != nil {
		return err
	}
	v, err := r.Archiver.Archive(op, s, bytes.NewReader(b))
	if parent.Err() != nil {
		return parent.Err()
	}
	if err != nil {
		return r.archiveFailure(parent, c, err)
	}
	if v.State != archive.Verified || v.VerifiedAt.IsZero() {
		return r.fail(parent, c, storage.ReasonVerificationFailed, true)
	}
	err = r.Store.CompleteArchive(parent, c, storage.VerifiedArchive{Verified: true, SourceID: v.SourceID, SHA256: v.SHA256, Size: v.Size, Key: v.Key, VerifiedAt: v.VerifiedAt}, r.now())
	if errors.Is(err, storage.ErrWorkEvidence) {
		return r.park(parent, c, storage.ReasonVerificationFailed)
	}
	return err
}
func (r *Runtime) archiveFailure(ctx context.Context, c storage.Claim, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var e *archive.Error
	if !errors.As(err, &e) {
		return r.fail(ctx, c, storage.ReasonUnavailable, true)
	}
	switch e.Kind {
	case archive.Authentication:
		return r.park(ctx, c, storage.ReasonAuth)
	case archive.Configuration:
		return r.park(ctx, c, storage.ReasonConfig)
	case archive.Conflict, archive.InvalidSource:
		return r.park(ctx, c, storage.ReasonVerificationFailed)
	default:
		if e.HTTPStatus == 429 {
			return r.fail(ctx, c, storage.ReasonRateLimited, true)
		}
		return r.fail(ctx, c, storage.ReasonUnavailable, true)
	}
}
func backoff(n int) time.Duration {
	if n < 1 {
		n = 1
	}
	if n > 7 {
		n = 7
	}
	return time.Second * time.Duration(1<<n)
}
func (r *Runtime) fail(ctx context.Context, c storage.Claim, reason storage.Reason, retry bool) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !retry || c.Job.Attempts >= maxAttempts {
		return r.park(ctx, c, reason)
	}
	now := r.now()
	return r.Store.RetryJob(ctx, c, storage.Retry{Reason: reason, NextAt: now.Add(backoff(c.Job.Attempts))}, now)
}
func (r *Runtime) park(ctx context.Context, c storage.Claim, reason storage.Reason) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := r.Store.ParkJob(ctx, c, reason, r.now()); err != nil {
		return err
	}
	r.operatorMu.Lock()
	defer r.operatorMu.Unlock()
	if r.Operator != nil {
		_, err := fmt.Fprintf(r.Operator, "Work parked: job=%d reason=%s; explicit operator recovery required.\n", c.Job.ID, reason)
		return err
	}
	return nil
}
