package archive

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
)

const testEndpoint = "https://0123456789abcdef0123456789abcdef.r2.cloudflarestorage.com"

func testConfig() Config {
	return Config{Endpoint: testEndpoint, Bucket: "synthetic-private", Prefix: "originals/v1", AccessKeyID: "synthetic-access", SecretAccessKey: "synthetic-secret", RequestTimeout: time.Second}
}

func captured(data []byte) contracts.Source {
	hash := fmt.Sprintf("%x", sha256.Sum256(data))
	path, size := "originals/blobs/"+hash, int64(len(data))
	return contracts.Source{ID: 7, Status: "stored", SHA256: &hash, BlobPath: &path, ByteSize: &size,
		Key: contracts.SourceKey{ChatID: -123, MessageID: 42}, FileID: "private-provenance-must-stay-local"}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// fakeR2 implements the documented atomic create-only PUT contract linked in
// doc.go, rather than an existence check followed by overwrite. Its GET body is
// deliberately independent of ETag and spoofed metadata. Real SDK serialization,
// signing, HTTP status parsing and streamed GET handling run against httptest.
type fakeR2 struct {
	mu                   sync.Mutex
	objects              map[string][]byte
	requests             []string
	putStatus, getStatus int
	putCode, getCode     string
	losePutReply         bool
	interruptGet         bool
	stallGet             bool
	stallGetHeaders      bool
	corruptPut           bool
}

func (f *fakeR2) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func (f *fakeR2) object(key string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]byte(nil), f.objects[key]...)
}

func (f *fakeR2) serve(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	putStatus, getStatus, losePutReply, interruptGet, stallGet := f.putStatus, f.getStatus, f.losePutReply, f.interruptGet, f.stallGet
	putCode, getCode := f.putCode, f.getCode
	stallGetHeaders := f.stallGetHeaders
	f.mu.Unlock()
	if r.Host != strings.TrimPrefix(testEndpoint, "https://") {
		t.Errorf("SDK changed host: %s", r.Host)
	}
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=synthetic-access/") || !strings.Contains(r.Header.Get("Authorization"), "/auto/s3/aws4_request") {
		t.Error("expected SDK SigV4 using explicit credentials and region auto")
	}
	if strings.Contains(r.URL.String(), "private-provenance") || r.Header.Get("X-Amz-Acl") != "" || r.Header.Get("X-Amz-Meta-Sha256") != "" || r.Header.Get("X-Amz-Security-Token") != "" {
		t.Error("unexpected provenance, public ACL, invented checksum metadata or session token")
	}
	writeError := func(status int, code string) {
		if code == "" {
			code = map[int]string{
				301: "PermanentRedirect", 400: "InvalidRequest", 401: "Unauthorized", 403: "AccessDenied",
				404: "NoSuchKey", 408: "RequestTimeout", 409: "ConditionalRequestConflict",
				412: "PreconditionFailed", 429: "TooManyRequests", 500: "InternalError", 503: "ServiceUnavailable",
			}[status]
			if status == 404 && r.Method == http.MethodPut {
				code = "NoSuchBucket"
			}
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>synthetic-secret https://sensitive.invalid/?X-Amz-Signature=synthetic-signature</Message></Error>`, code)
	}
	switch r.Method {
	case http.MethodPut:
		if r.Header.Get("If-None-Match") != "*" {
			t.Error("PUT must be conditional")
		}
		if r.Header.Get("Content-Type") != "application/octet-stream" {
			t.Error("unexpected content type")
		}
		if putStatus != 0 {
			writeError(putStatus, putCode)
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read PUT: %v", err)
			return
		}
		if r.ContentLength != int64(len(data)) {
			t.Error("PUT must carry exact content length")
		}
		digest := md5.Sum(data)
		if r.Header.Get("Content-MD5") != base64.StdEncoding.EncodeToString(digest[:]) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(400)
			fmt.Fprint(w, `<Error><Code>BadDigest</Code><Message>changed synthetic upload</Message></Error>`)
			return
		}
		f.mu.Lock()
		_, exists := f.objects[r.URL.Path]
		if !exists {
			f.objects[r.URL.Path] = append([]byte(nil), data...)
			if f.corruptPut {
				f.objects[r.URL.Path][0] ^= 1
			}
		}
		f.mu.Unlock()
		if exists {
			writeError(http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
		if losePutReply {
			<-r.Context().Done()
			return
		}
		w.Header().Set("ETag", `"not-a-sha256"`)
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		if stallGetHeaders {
			<-r.Context().Done()
			return
		}
		if getStatus != 0 {
			writeError(getStatus, getCode)
			return
		}
		f.mu.Lock()
		data, exists := f.objects[r.URL.Path]
		data = append([]byte(nil), data...)
		f.mu.Unlock()
		if !exists {
			writeError(http.StatusNotFound, "NoSuchKey")
			return
		}
		w.Header().Set("ETag", `"untrusted-etag"`)
		w.Header().Set("X-Amz-Meta-Sha256", strings.TrimPrefix(r.URL.Path[strings.LastIndex(r.URL.Path, "/"):], "/"))
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		w.WriteHeader(http.StatusOK)
		if stallGet {
			w.Write(data[:len(data)/2])
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		if interruptGet {
			w.Write(data[:len(data)/2])
			return // net/http reports unexpected EOF despite plausible metadata.
		}
		w.Write(data)
	default:
		t.Errorf("unexpected operation %s", r.Method)
		w.WriteHeader(405)
	}
}

func testR2(t *testing.T, cfg Config, f *fakeR2) *R2 {
	t.Helper()
	if f.objects == nil {
		f.objects = make(map[string][]byte)
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { f.serve(t, w, r) }))
	t.Cleanup(srv.Close)
	target, _ := url.Parse(srv.URL)
	base := srv.Client().Transport
	return newR2(cfg, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		// Only this private test seam routes the fixed, signed R2 request to TLS
		// httptest; its Host remains the synthetic account. No R2 API is contacted.
		clone := req.Clone(req.Context())
		clone.Host = req.URL.Host
		clone.URL.Scheme, clone.URL.Host = target.Scheme, target.Host
		return base.RoundTrip(clone)
	}))
}

func assertKind(t *testing.T, err error, kind Kind) *Error {
	t.Helper()
	var failure *Error
	if !errors.As(err, &failure) || failure.Kind != kind {
		t.Fatalf("want %s, got %v", kind, err)
	}
	for _, rendered := range []string{fmt.Sprint(err), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err)} {
		for _, secret := range []string{"synthetic-secret", "synthetic-access", "X-Amz", "sensitive.invalid", "synthetic-signature"} {
			if strings.Contains(rendered, secret) {
				t.Fatalf("error exposed %s", secret)
			}
		}
	}
	return failure
}

func assertUnverified(t *testing.T, receipt Receipt) {
	t.Helper()
	if receipt.State != Unverified || !receipt.VerifiedAt.IsZero() {
		t.Fatalf("invented verified state: %+v", receipt)
	}
}

func TestPutVerifyAndDuplicate(t *testing.T) {
	data := []byte("synthetic immutable receipt bytes\x00\xff")
	source := captured(data)
	fake := &fakeR2{}
	r := testR2(t, testConfig(), fake)
	for i, outcome := range []PutOutcome{Created, Existing} {
		receipt, err := r.Archive(context.Background(), source, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		wantKey := "originals/v1/sha256/" + (*source.SHA256)[:2] + "/" + *source.SHA256
		if receipt.State != Verified || receipt.PutOutcome != outcome || receipt.VerifiedAt.IsZero() || receipt.Key != wantKey || receipt.Size != int64(len(data)) || receipt.SHA256 != *source.SHA256 || receipt.SourceID != source.ID {
			t.Fatalf("attempt %d: bad receipt %+v", i, receipt)
		}
		if !bytes.Equal(fake.object("/synthetic-private/"+wantKey), data) {
			t.Fatal("original bytes changed")
		}
	}
	calls := fake.calls()
	if len(calls) != 4 || !strings.HasPrefix(calls[0], "PUT ") || !strings.HasPrefix(calls[1], "GET ") || !strings.HasPrefix(calls[2], "PUT ") || !strings.HasPrefix(calls[3], "GET ") {
		t.Fatalf("unexpected requests %v", calls)
	}
}

func TestConcurrentDuplicateIsCreateOnly(t *testing.T) {
	data := []byte("same synthetic original")
	r := testR2(t, testConfig(), &fakeR2{})
	var wg sync.WaitGroup
	outcomes := make(chan PutOutcome, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			receipt, err := r.Archive(context.Background(), captured(data), bytes.NewReader(data))
			if err != nil {
				t.Error(err)
				return
			}
			outcomes <- receipt.PutOutcome
		}()
	}
	wg.Wait()
	close(outcomes)
	seen := map[PutOutcome]int{}
	for outcome := range outcomes {
		seen[outcome]++
	}
	if seen[Created] != 1 || seen[Existing] != 1 {
		t.Fatalf("non-atomic create: %v", seen)
	}
}

func TestRemoteConflictNeverOverwrites(t *testing.T) {
	data := []byte("expected synthetic bytes")
	source := captured(data)
	key := "/synthetic-private/originals/v1/sha256/" + (*source.SHA256)[:2] + "/" + *source.SHA256
	for _, corrupt := range [][]byte{bytes.Repeat([]byte("x"), len(data)), []byte("short"), append(append([]byte{}, data...), 'x')} {
		t.Run(fmt.Sprint(len(corrupt)), func(t *testing.T) {
			fake := &fakeR2{objects: map[string][]byte{key: corrupt}}
			r := testR2(t, testConfig(), fake)
			receipt, err := r.Archive(context.Background(), source, bytes.NewReader(data))
			assertKind(t, err, Conflict)
			assertUnverified(t, receipt)
			if receipt.PutOutcome != Existing || !bytes.Equal(fake.object(key), corrupt) {
				t.Fatal("replaced conflicting object")
			}
		})
	}
}

func TestUnknownPutOutcomeReconciles(t *testing.T) {
	cfg := testConfig()
	cfg.RequestTimeout = 500 * time.Millisecond
	data := []byte("synthetic committed before timeout")
	fake := &fakeR2{losePutReply: true}
	r := testR2(t, cfg, fake)
	receipt, err := r.Archive(context.Background(), captured(data), bytes.NewReader(data))
	if err != nil || receipt.State != Verified || receipt.PutOutcome != Unknown || receipt.VerifiedAt.IsZero() {
		t.Fatalf("failed reconciliation: %+v %v", receipt, err)
	}
	if len(fake.calls()) != 2 {
		t.Fatal("unexpected automatic retry")
	}
}

func TestUnknownPutAndAbsentObjectRemainsPending(t *testing.T) {
	fake := &fakeR2{putStatus: 503}
	r := testR2(t, testConfig(), fake)
	data := []byte("synthetic unavailable write")
	receipt, err := r.Archive(context.Background(), captured(data), bytes.NewReader(data))
	assertKind(t, err, Retryable)
	assertUnverified(t, receipt)
	if receipt.PutOutcome != Unknown || len(fake.calls()) != 2 {
		t.Fatal("lost ambiguous attempt state")
	}
}

func TestInterruptedVerificationAndRetry(t *testing.T) {
	data := []byte("synthetic interrupted download")
	fake := &fakeR2{interruptGet: true}
	r := testR2(t, testConfig(), fake)
	receipt, err := r.Archive(context.Background(), captured(data), bytes.NewReader(data))
	assertKind(t, err, Retryable)
	assertUnverified(t, receipt)
	if receipt.PutOutcome != Created {
		t.Fatal("PUT state lost")
	}
	fake.mu.Lock()
	fake.interruptGet = false
	fake.mu.Unlock()
	receipt, err = r.Archive(context.Background(), captured(data), bytes.NewReader(data))
	if err != nil || receipt.State != Verified || receipt.PutOutcome != Existing {
		t.Fatalf("retry failed: %+v %v", receipt, err)
	}
}

func TestHTTPClassificationAndRedaction(t *testing.T) {
	for _, stage := range []string{"put", "verify"} {
		for _, status := range []int{301, 400, 401, 403, 404, 408, 409, 412, 429, 500, 503} {
			t.Run(fmt.Sprintf("%s/%d", stage, status), func(t *testing.T) {
				fake := &fakeR2{}
				if stage == "put" {
					fake.putStatus = status
				} else {
					fake.getStatus = status
				}
				r := testR2(t, testConfig(), fake)
				data := []byte("synthetic status testing")
				receipt, err := r.Archive(context.Background(), captured(data), bytes.NewReader(data))
				kind := Configuration
				if status == 401 || status == 403 {
					kind = Authentication
				}
				if status == 404 || status == 408 || status == 409 || status == 412 || status == 429 || status >= 500 {
					kind = Retryable
				}
				if stage == "put" && status == 404 {
					kind = Configuration
				}
				failure := assertKind(t, err, kind)
				assertUnverified(t, receipt)
				// Retryable/conditional PUT failures attempt reconciliation; the
				// empty fake then reports 404. Other errors retain their status.
				wantStatus := status
				wantCalls := 2
				if stage == "put" {
					if kind == Retryable {
						wantStatus = 404
					} else {
						wantCalls = 1
					}
				}
				if failure.HTTPStatus != wantStatus || len(fake.calls()) != wantCalls {
					t.Fatalf("status/call bound: %+v %v", failure, fake.calls())
				}
			})
		}
	}
}

// These XML codes/statuses follow the R2 S3 error contract, rather than generic
// HTTP-only fakes: https://developers.cloudflare.com/r2/api/error-codes/ . The
// real SDK must deserialize smithy.APIError before the adapter classifies it.
func TestR2TransientUploadErrorCodes(t *testing.T) {
	for _, code := range []string{"ClientDisconnect", "IncompleteBody"} {
		for _, present := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/present=%t", code, present), func(t *testing.T) {
				data := []byte("synthetic uncertain upload XML contract")
				source := captured(data)
				key := "/synthetic-private/originals/v1/sha256/" + (*source.SHA256)[:2] + "/" + *source.SHA256
				fake := &fakeR2{putStatus: 400, putCode: code, objects: map[string][]byte{}}
				if present {
					fake.objects[key] = append([]byte(nil), data...)
				}
				r := testR2(t, testConfig(), fake)
				parent, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				receipt, err := r.Archive(parent, source, bytes.NewReader(data))
				if parent.Err() != nil {
					t.Fatal("test requires a still-live caller context")
				}
				if present {
					if err != nil || receipt.State != Verified || receipt.VerifiedAt.IsZero() {
						t.Fatalf("failed safe reconciliation: %+v %v", receipt, err)
					}
				} else {
					failure := assertKind(t, err, Retryable)
					assertUnverified(t, receipt)
					if failure.Stage != "verify" || failure.HTTPStatus != 404 {
						t.Fatalf("absent key must remain pending: %+v", failure)
					}
				}
				calls := fake.calls()
				if receipt.PutOutcome != Unknown || len(calls) != 2 || !strings.HasPrefix(calls[0], "PUT ") || !strings.HasPrefix(calls[1], "GET ") {
					t.Fatalf("wrong reconciliation bound/state: %+v %v", receipt, calls)
				}
			})
		}
	}
}

func TestR2PermanentUploadErrorCodes(t *testing.T) {
	for _, code := range []string{"InvalidRequest", "InvalidBucketName", "InvalidDigest", "BadDigest", "UnrecognizedRequestError"} {
		t.Run(code, func(t *testing.T) {
			fake := &fakeR2{putStatus: 400, putCode: code}
			r := testR2(t, testConfig(), fake)
			data := []byte("synthetic permanent upload XML contract")
			receipt, err := r.Archive(context.Background(), captured(data), bytes.NewReader(data))
			kind := Configuration
			if code == "BadDigest" {
				kind = InvalidSource
			}
			failure := assertKind(t, err, kind)
			assertUnverified(t, receipt)
			if failure.Stage != "put" || failure.HTTPStatus != 400 || len(fake.calls()) != 1 {
				t.Fatalf("permanent request error reconciled/retried: %+v %v", failure, fake.calls())
			}
		})
	}
}

func TestR2BucketAndKeyAbsenceXML(t *testing.T) {
	for _, tc := range []struct {
		stage, code string
		kind        Kind
		calls       int
	}{
		{"put", "NoSuchBucket", Configuration, 1},
		{"verify", "NoSuchBucket", Configuration, 2},
		{"verify", "NoSuchKey", Retryable, 2},
	} {
		t.Run(tc.stage+"/"+tc.code, func(t *testing.T) {
			fake := &fakeR2{}
			if tc.stage == "put" {
				fake.putStatus, fake.putCode = 404, tc.code
			} else {
				fake.getStatus, fake.getCode = 404, tc.code
			}
			r := testR2(t, testConfig(), fake)
			data := []byte("synthetic missing bucket versus pending object")
			receipt, err := r.Archive(context.Background(), captured(data), bytes.NewReader(data))
			failure := assertKind(t, err, tc.kind)
			assertUnverified(t, receipt)
			if failure.Stage != tc.stage || failure.HTTPStatus != 404 || len(fake.calls()) != tc.calls {
				t.Fatalf("bucket/key classification or call count: %+v %v", failure, fake.calls())
			}
			if tc.stage == "put" && receipt.PutOutcome != Unknown || tc.stage == "verify" && receipt.PutOutcome != Created {
				t.Fatalf("lost PUT outcome: %+v", receipt)
			}
		})
	}
}

func TestSourceValidationAndPreflightHash(t *testing.T) {
	data := []byte("synthetic original")
	good := captured(data)
	for _, mutate := range []func(*contracts.Source){
		func(s *contracts.Source) { s.ID = 0 }, func(s *contracts.Source) { s.Status = "pending" },
		func(s *contracts.Source) { s.SHA256 = nil }, func(s *contracts.Source) { v := strings.ToUpper(*s.SHA256); s.SHA256 = &v },
		func(s *contracts.Source) { s.ByteSize = nil }, func(s *contracts.Source) { v := MaxOriginalSize + 1; s.ByteSize = &v },
		func(s *contracts.Source) { s.BlobPath = nil }, func(s *contracts.Source) { v := "derivative"; s.BlobPath = &v },
	} {
		s := good
		mutate(&s)
		r := testR2(t, testConfig(), &fakeR2{})
		receipt, err := r.Archive(context.Background(), s, bytes.NewReader(data))
		assertKind(t, err, InvalidSource)
		assertUnverified(t, receipt)
	}
	for _, input := range []io.ReaderAt{nil, bytes.NewReader([]byte("wrong")), bytes.NewReader(append(data, 'x')), bytes.NewReader(bytes.Repeat([]byte("x"), len(data)))} {
		fake := &fakeR2{}
		r := testR2(t, testConfig(), fake)
		receipt, err := r.Archive(context.Background(), good, input)
		assertKind(t, err, InvalidSource)
		assertUnverified(t, receipt)
		if len(fake.calls()) != 0 {
			t.Fatal("uploaded unverified local input")
		}
	}
}

func TestContextCanceledBeforeWork(t *testing.T) {
	fake := &fakeR2{}
	r := testR2(t, testConfig(), fake)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	data := []byte("synthetic canceled input")
	receipt, err := r.Archive(ctx, captured(data), bytes.NewReader(data))
	assertKind(t, err, Canceled)
	assertUnverified(t, receipt)
	if !errors.Is(err, context.Canceled) || len(fake.calls()) != 0 {
		t.Fatal("cancellation ignored")
	}
}

func TestVerificationDeadlineBoundsBodyRead(t *testing.T) {
	for _, headers := range []bool{false, true} {
		t.Run(fmt.Sprint(headers), func(t *testing.T) {
			cfg := testConfig()
			cfg.RequestTimeout = 200 * time.Millisecond
			fake := &fakeR2{stallGet: !headers, stallGetHeaders: headers}
			r := testR2(t, cfg, fake)
			data := []byte("synthetic stalled verification")
			start := time.Now()
			receipt, err := r.Archive(context.Background(), captured(data), bytes.NewReader(data))
			assertKind(t, err, Retryable)
			assertUnverified(t, receipt)
			if !errors.Is(err, context.DeadlineExceeded) || receipt.PutOutcome != Created || time.Since(start) > 2*time.Second || len(fake.calls()) != 2 {
				t.Fatalf("verification deadline lost: %+v %v", receipt, err)
			}
		})
	}
}

// clientTimeoutError mirrors net/http's unexported error for Client.Timeout
// firing while a body is read: the client's own timer, not the request context.
type clientTimeoutError struct{}

func (clientTimeoutError) Error() string     { return "synthetic-secret body read timeout" }
func (clientTimeoutError) Timeout() bool     { return true }
func (clientTimeoutError) Temporary() bool   { return true }
func (clientTimeoutError) Is(err error) bool { return err == context.DeadlineExceeded }

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

// Deterministic form of the scheduler race: the client timer wins, so the body
// read fails with a timeout while every context is still live.
func TestVerificationBodyTimeoutKeepsDeadline(t *testing.T) {
	for name, readErr := range map[string]error{"client_timeout": clientTimeoutError{}, "os_deadline": os.ErrDeadlineExceeded} {
		t.Run(name, func(t *testing.T) {
			data := []byte("synthetic body timed out by the client timer")
			r := newR2(testConfig(), roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == "PUT" {
					return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
				}
				body := io.MultiReader(bytes.NewReader(data[:len(data)/2]), failingReader{readErr})
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(body), ContentLength: int64(len(data))}, nil
			}))
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			receipt, err := r.Archive(parent, captured(data), bytes.NewReader(data))
			if parent.Err() != nil {
				t.Fatal("test requires a still-live caller context")
			}
			failure := assertKind(t, err, Retryable)
			assertUnverified(t, receipt)
			if !errors.Is(err, context.DeadlineExceeded) || failure.Stage != "verify" || receipt.PutOutcome != Created {
				t.Fatalf("verification deadline lost: %+v %v", receipt, err)
			}
		})
	}
}

type changingReaderAt struct {
	good, bad []byte
	reads     int
}

func (r *changingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	r.reads++
	if r.reads == 1 {
		return bytes.NewReader(r.good).ReadAt(p, off)
	}
	return bytes.NewReader(r.bad).ReadAt(p, off)
}

func TestChangedUploadBytesAreRejectedBeforeCommit(t *testing.T) {
	data := []byte("synthetic immutable capture")
	fake := &fakeR2{}
	r := testR2(t, testConfig(), fake)
	source := captured(data)
	reader := &changingReaderAt{good: data, bad: bytes.Repeat([]byte("x"), len(data))}
	receipt, err := r.Archive(context.Background(), source, reader)
	failure := assertKind(t, err, InvalidSource)
	assertUnverified(t, receipt)
	if failure.HTTPStatus != 400 || len(fake.calls()) != 1 || len(fake.object("/synthetic-private/"+receipt.Key)) != 0 {
		t.Fatal("changed bytes poisoned immutable remote key")
	}
	receipt, err = r.Archive(context.Background(), source, bytes.NewReader(data))
	if err != nil || receipt.State != Verified || receipt.PutOutcome != Created {
		t.Fatalf("original could not recover after rejected upload: %+v %v", receipt, err)
	}
}

func TestLocalHashDeadlineIsRetryable(t *testing.T) {
	cfg := testConfig()
	cfg.RequestTimeout = time.Millisecond
	fake := &fakeR2{}
	r := testR2(t, cfg, fake)
	data := []byte("synthetic delayed disk read")
	receipt, err := r.Archive(context.Background(), captured(data), delayedReaderAt{bytes.NewReader(data)})
	assertKind(t, err, Retryable)
	assertUnverified(t, receipt)
	if !errors.Is(err, context.DeadlineExceeded) || len(fake.calls()) != 0 {
		t.Fatal("local deadline did not stop before upload")
	}
}

type delayedReaderAt struct{ io.ReaderAt }

func (r delayedReaderAt) ReadAt(p []byte, off int64) (int, error) {
	time.Sleep(10 * time.Millisecond)
	return r.ReaderAt.ReadAt(p, off)
}

func TestCallerDeadlinePreservesUnknownPut(t *testing.T) {
	fake := &fakeR2{losePutReply: true}
	r := testR2(t, testConfig(), fake)
	data := []byte("synthetic caller deadline")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	receipt, err := r.Archive(ctx, captured(data), bytes.NewReader(data))
	assertKind(t, err, Canceled)
	assertUnverified(t, receipt)
	if !errors.Is(err, context.DeadlineExceeded) || receipt.PutOutcome != Unknown {
		t.Fatalf("deadline/ambiguous state lost: %+v %v", receipt, err)
	}
	if len(fake.calls()) != 1 {
		t.Fatal("issued request after caller deadline")
	}
}

func TestCorruptObjectAfterSuccessfulPutIsUnverified(t *testing.T) {
	fake := &fakeR2{corruptPut: true}
	r := testR2(t, testConfig(), fake)
	data := []byte("synthetic corrupt remote storage")
	receipt, err := r.Archive(context.Background(), captured(data), bytes.NewReader(data))
	assertKind(t, err, Conflict)
	assertUnverified(t, receipt)
	if receipt.PutOutcome != Created {
		t.Fatal("successful PUT outcome lost")
	}
}

type countingBody struct {
	reader  io.Reader
	read    int
	closed  bool
	onClose func() error
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	b.read += n
	return n, err
}
func (b *countingBody) Close() error {
	b.closed = true
	if b.onClose != nil {
		return b.onClose()
	}
	return nil
}

func TestVerificationStreamsBoundedBytesAndCloses(t *testing.T) {
	data := []byte("synthetic body bound")
	body := &countingBody{reader: io.LimitReader(zeroReader{}, 1<<30)}
	putBody := &countingBody{reader: strings.NewReader("")}
	calls := 0
	r := newR2(testConfig(), roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method == "PUT" {
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: putBody}, nil
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: body, ContentLength: -1}, nil
	}))
	receipt, err := r.Archive(context.Background(), captured(data), bytes.NewReader(data))
	assertKind(t, err, Conflict)
	assertUnverified(t, receipt)
	if body.read != len(data)+1 || !body.closed || !putBody.closed || calls != 2 {
		t.Fatalf("unbounded/unclosed GET: %+v", body)
	}
}

func TestNoVerificationOnCloseFailureOrCancellation(t *testing.T) {
	for _, cancelOnClose := range []bool{false, true} {
		t.Run(fmt.Sprint(cancelOnClose), func(t *testing.T) {
			data := []byte("synthetic full body followed by close failure")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			body := &countingBody{reader: bytes.NewReader(data), onClose: func() error {
				if cancelOnClose {
					cancel()
					return nil
				}
				return errors.New("synthetic-secret https://sensitive.invalid/?X-Amz-Signature=synthetic-signature")
			}}
			r := newR2(testConfig(), roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == "PUT" {
					return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: body, ContentLength: int64(len(data))}, nil
			}))
			receipt, err := r.Archive(ctx, captured(data), bytes.NewReader(data))
			kind := Retryable
			if cancelOnClose {
				kind = Canceled
			}
			assertKind(t, err, kind)
			assertUnverified(t, receipt)
			if !body.closed {
				t.Fatal("body not closed")
			}
		})
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestSDKErrorBodyIsBoundedAndClosed(t *testing.T) {
	body := &countingBody{reader: io.LimitReader(zeroReader{}, 1<<30)}
	r := newR2(testConfig(), roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 403, Header: http.Header{}, Body: body}, nil
	}))
	data := []byte("synthetic oversized error")
	receipt, err := r.Archive(context.Background(), captured(data), bytes.NewReader(data))
	assertKind(t, err, Authentication)
	assertUnverified(t, receipt)
	if body.read > 64*1024 || !body.closed {
		t.Fatalf("unbounded/unclosed error: %+v", body)
	}
}

func TestRawTransportErrorsAreDiscarded(t *testing.T) {
	r := newR2(testConfig(), roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("synthetic-secret synthetic-access https://sensitive.invalid/?X-Amz-Signature=synthetic-signature")
	}))
	data := []byte("synthetic transport error")
	receipt, err := r.Archive(context.Background(), captured(data), bytes.NewReader(data))
	assertKind(t, err, Retryable)
	assertUnverified(t, receipt)
	if errors.Unwrap(err) != nil {
		t.Fatal("raw transport error exposed by unwrap")
	}
}

func TestConfigValidationAndRedaction(t *testing.T) {
	for _, jurisdiction := range []string{"eu", "fedramp", "us"} {
		cfg := testConfig()
		cfg.Endpoint = strings.Replace(testEndpoint, ".r2.", "."+jurisdiction+".r2.", 1)
		r, err := NewR2(cfg)
		if err != nil || *r.client.Options().BaseEndpoint != cfg.Endpoint {
			t.Fatalf("documented jurisdiction rejected: %s", jurisdiction)
		}
	}
	for _, endpoint := range []string{"http://" + strings.TrimPrefix(testEndpoint, "https://"), testEndpoint + "/", testEndpoint + "?X-Amz-Signature=synthetic-secret", testEndpoint + "#fragment", testEndpoint + ":443", "https://synthetic-access:synthetic-secret@" + strings.TrimPrefix(testEndpoint, "https://"), "https://evil.invalid", "https://0123456789abcdef0123456789abcdef.r2.cloudflarestorage.com.evil.invalid"} {
		cfg := testConfig()
		cfg.Endpoint = endpoint
		_, err := NewR2(cfg)
		assertKind(t, err, Configuration)
	}
	for _, mutate := range []func(*Config){func(c *Config) { c.Bucket = "../evil" }, func(c *Config) { c.Prefix = "../evil" }, func(c *Config) { c.Prefix = "a//b" }, func(c *Config) { c.Prefix = strings.Repeat("a", 129) }, func(c *Config) { c.AccessKeyID = "" }, func(c *Config) { c.SecretAccessKey = "" }, func(c *Config) { c.RequestTimeout = -1 }, func(c *Config) { c.RequestTimeout = time.Minute + 1 }} {
		cfg := testConfig()
		mutate(&cfg)
		_, err := NewR2(cfg)
		assertKind(t, err, Configuration)
	}
	for _, rendered := range []string{fmt.Sprint(testConfig()), fmt.Sprintf("%+v", testConfig()), fmt.Sprintf("%#v", testConfig())} {
		if strings.Contains(rendered, "synthetic-") || strings.Contains(rendered, "https://") {
			t.Fatal("config formatting leaked supplied values")
		}
	}
}

func TestProductionTransportIgnoresEnvironmentAndRefusesRedirects(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://sensitive.invalid:8080")
	t.Setenv("AWS_ENDPOINT_URL_S3", "https://sensitive.invalid")
	t.Setenv("AWS_ACCESS_KEY_ID", "environment-access")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "environment-secret")
	cfg := testConfig()
	cfg.RequestTimeout = 0
	r, err := NewR2(cfg)
	if err != nil {
		t.Fatal(err)
	}
	options := r.client.Options()
	client := options.HTTPClient.(*http.Client)
	fixed := client.Transport.(fixedEndpoint)
	transport := fixed.base.(*http.Transport)
	if transport.Proxy != nil || transport.TLSClientConfig.InsecureSkipVerify || options.Retryer.MaxAttempts() != 1 || *options.BaseEndpoint != testEndpoint || !options.UsePathStyle || client.Timeout != 30*time.Second {
		t.Fatal("unsafe production transport defaults")
	}
	credentials, err := options.Credentials.Retrieve(context.Background())
	if err != nil || credentials.AccessKeyID != cfg.AccessKeyID || credentials.SecretAccessKey != cfg.SecretAccessKey {
		t.Fatal("credentials discovered outside supplied memory")
	}
	var leaked atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked.Add(1) }))
	defer target.Close()
	r = newR2(testConfig(), roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 307, Header: http.Header{"Location": []string{target.URL + "/?X-Amz-Signature=synthetic-secret"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
	}))
	data := []byte("synthetic redirect")
	receipt, err := r.Archive(context.Background(), captured(data), bytes.NewReader(data))
	assertKind(t, err, Configuration)
	assertUnverified(t, receipt)
	if leaked.Load() != 0 {
		t.Fatal("signed request followed a redirect")
	}
}

func TestFinalEndpointGuard(t *testing.T) {
	var called bool
	guard := fixedEndpoint{testEndpoint, roundTripFunc(func(*http.Request) (*http.Response, error) { called = true; return nil, nil })}
	for _, endpoint := range []string{"http://" + strings.TrimPrefix(testEndpoint, "https://"), "https://evil.invalid"} {
		req, _ := http.NewRequest("PUT", endpoint, nil)
		_, err := guard.RoundTrip(req)
		assertKind(t, err, Configuration)
	}
	req, _ := http.NewRequest("PUT", testEndpoint, nil)
	req.Host = "evil.invalid"
	_, err := guard.RoundTrip(req)
	assertKind(t, err, Configuration)
	if called {
		t.Fatal("request escaped fixed endpoint")
	}
}

func TestArchiveDoesNotChangeSourceProvenance(t *testing.T) {
	data := []byte("synthetic untouched provenance")
	newSource := func() contracts.Source {
		source := captured(data)
		group, mime := "synthetic-album", "image/jpeg"
		source.MediaGroupID, source.MIMEType = &group, &mime
		return source
	}
	source := newSource()
	before := newSource() // Independent allocations for every pointed-to value.
	r := testR2(t, testConfig(), &fakeR2{})
	_, err := r.Archive(context.Background(), source, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, source) {
		t.Fatal("rewrote immutable capture provenance")
	}
	// Demonstrate that this snapshot/comparison detects mutations through every
	// pointer, the only caller-visible mutations possible from a by-value Source.
	for name, mutate := range map[string]func(*contracts.Source){
		"sha256":    func(s *contracts.Source) { *s.SHA256 = "mutated" },
		"blob_path": func(s *contracts.Source) { *s.BlobPath = "mutated" },
		"size":      func(s *contracts.Source) { *s.ByteSize++ },
		"album":     func(s *contracts.Source) { *s.MediaGroupID = "mutated" },
		"mime":      func(s *contracts.Source) { *s.MIMEType = "mutated" },
	} {
		t.Run("detects_pointer_mutation/"+name, func(t *testing.T) {
			mutated, expected := newSource(), newSource()
			mutate(&mutated)
			if reflect.DeepEqual(expected, mutated) {
				t.Fatal("provenance snapshot failed to detect pointer mutation")
			}
		})
	}
}
