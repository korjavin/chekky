package archive

import (
	"context"
	"crypto/md5" // R2's upload integrity guard, not a security hash or signature.
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/korjavin/chekky/internal/contracts"
)

const MaxOriginalSize int64 = 20_000_000 // Telegram's original download bound.

// Config is supplied in memory. Endpoint must be the account's standard HTTPS
// R2 S3 endpoint (including eu/fedramp/us jurisdictions), without bucket, path,
// query, credentials, or port. Prefix is a static namespace, never receipt PII.
// The caller
// must provision a private bucket and bucket-scoped read/write credentials;
// this adapter neither changes nor certifies bucket access policy.
type Config struct {
	Endpoint, Bucket, Prefix     string
	AccessKeyID, SecretAccessKey string
	RequestTimeout               time.Duration // zero = 30s; maximum = 1 minute
}

func (Config) String() string   { return "archive.Config{redacted}" }
func (Config) GoString() string { return "archive.Config{redacted}" }

type Kind string

const (
	Retryable      Kind = "retryable"      // durable caller may back off and retry
	Canceled       Kind = "canceled"       // retry only under a new live context
	Authentication Kind = "authentication" // park until credentials change
	Configuration  Kind = "configuration"  // park until configuration is repaired
	Conflict       Kind = "conflict"       // remote bytes disagree; never overwrite
	InvalidSource  Kind = "invalid_source" // local capture must be repaired
)

// Error deliberately has no raw SDK/transport error, URL, provider message,
// request ID, or credentials. Only context cancellation/deadline may unwrap.
type Error struct {
	Kind       Kind
	Stage      string
	HTTPStatus int
	contextErr error
}

func (e *Error) Error() string    { return "archive " + e.Stage + ": " + string(e.Kind) }
func (e *Error) Unwrap() error    { return e.contextErr }
func (e *Error) GoString() string { return e.Error() }

type State string
type PutOutcome string

const (
	Unverified   State      = "unverified"
	Verified     State      = "verified"
	NotAttempted PutOutcome = "not_attempted"
	Created      PutOutcome = "created"
	Existing     PutOutcome = "existing"
	Unknown      PutOutcome = "unknown"
)

// Receipt describes this attempt. Only Verified plus a nonzero VerifiedAt means
// a complete GET matched SHA256 and Size. PUT success/ETag/metadata never do.
// SourceID links the caller's immutable provenance; no provenance is sent to R2.
type Receipt struct {
	SourceID   int64
	Key        string
	SHA256     string
	Size       int64
	State      State
	PutOutcome PutOutcome
	VerifiedAt time.Time
}

type R2 struct {
	client  *s3.Client
	bucket  string
	prefix  string
	timeout time.Duration
}

var endpointHost = regexp.MustCompile(`^[a-f0-9]{32}\.(?:(?:eu|fedramp|us)\.)?r2\.cloudflarestorage\.com$`)
var bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)
var prefixName = regexp.MustCompile(`^[a-zA-Z0-9_-]+(/[a-zA-Z0-9_-]+)*$`)

// NewR2 uses the maintained AWS SDK v2 for S3 serialization and SigV4 signing.
// It loads no environment, shared AWS config, credential chain, or proxy. The
// SDK has one attempt per operation; the durable caller owns retry/backoff.
func NewR2(cfg Config) (*R2, error) {
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || u.Scheme != "https" || !endpointHost.MatchString(u.Host) || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery || u.Opaque != "" ||
		!bucketName.MatchString(cfg.Bucket) || len(cfg.Prefix) > 128 || (cfg.Prefix != "" && !prefixName.MatchString(cfg.Prefix)) ||
		cfg.AccessKeyID == "" || cfg.SecretAccessKey == "" || cfg.RequestTimeout < 0 || cfg.RequestTimeout > time.Minute {
		return nil, &Error{Kind: Configuration, Stage: "configure"}
	}
	if cfg.RequestTimeout == 0 {
		cfg.RequestTimeout = 30 * time.Second
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: cfg.RequestTimeout,
		MaxIdleConns:          2, MaxIdleConnsPerHost: 2, MaxConnsPerHost: 2,
		IdleConnTimeout:    30 * time.Second,
		DisableCompression: true,
	}
	return newR2(cfg, transport), nil
}

// newR2's transport seam is private: tests exercise real SDK HTTP messages
// without allowing production callers to inject proxies or redirect policies.
func newR2(cfg Config, transport http.RoundTripper) *R2 {
	creds := aws.Credentials{AccessKeyID: cfg.AccessKeyID, SecretAccessKey: cfg.SecretAccessKey, Source: "in-memory"}
	client := &http.Client{
		Transport: fixedEndpoint{cfg.Endpoint, transport}, Timeout: cfg.RequestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &R2{
		bucket: cfg.Bucket, prefix: cfg.Prefix, timeout: cfg.RequestTimeout,
		client: s3.New(s3.Options{
			Region: "auto", BaseEndpoint: aws.String(cfg.Endpoint), UsePathStyle: true,
			Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) { return creds, nil }),
			HTTPClient:  client, Retryer: aws.NopRetryer{},
			RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
			ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		}),
	}
}

type fixedEndpoint struct {
	endpoint string
	base     http.RoundTripper
}

func (t fixedEndpoint) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme+"://"+req.URL.Host != t.endpoint || req.URL.User != nil || (req.Host != "" && req.Host != req.URL.Host) {
		return nil, &Error{Kind: Configuration, Stage: "endpoint"}
	}
	resp, err := t.base.RoundTrip(req)
	if resp != nil && resp.Body != nil && resp.StatusCode >= 300 {
		// Bound untrusted SDK XML/error deserialization, retaining body ownership.
		resp.Body = &limitedBody{Reader: io.LimitReader(resp.Body, 64*1024), Closer: resp.Body}
	}
	return resp, err
}

type limitedBody struct {
	io.Reader
	io.Closer
}

// Key returns the deterministic private key before upload so a durable caller
// can bind its intent. It validates the same stored-source metadata as Archive;
// it does not verify bytes or assert that remote content exists.
func (r *R2) Key(source contracts.Source) (string, error) {
	if source.ID <= 0 || source.Status != "stored" || source.SHA256 == nil || !validHash(*source.SHA256) || source.ByteSize == nil || *source.ByteSize <= 0 || *source.ByteSize > MaxOriginalSize ||
		source.BlobPath == nil || *source.BlobPath != "originals/blobs/"+*source.SHA256 {
		return "", &Error{Kind: InvalidSource, Stage: "source"}
	}
	key := "sha256/" + (*source.SHA256)[:2] + "/" + *source.SHA256
	if r.prefix != "" {
		key = r.prefix + "/" + key
	}
	return key, nil
}

// Archive requires source metadata returned by BlobStore.VerifiedSource (or
// Capture's verified durable result), including its immutable provenance. The
// ReaderAt must refer to that exact, immutable original: a local regular file
// or in-memory bytes, with nonblocking reads. Never pass derivatives, arbitrary
// URLs, or metadata inferred from an unverified database status. The adapter
// rehashes the bounded local bytes before any network request, but cannot prove
// provenance or make a mutable ReaderAt immutable. The caller retains ownership
// of the reader and the original. At most one PUT and one GET occur per call.
func (r *R2) Archive(ctx context.Context, source contracts.Source, original io.ReaderAt) (Receipt, error) {
	receipt := Receipt{State: Unverified, PutOutcome: NotAttempted}
	key, err := r.Key(source)
	if err != nil || original == nil {
		return receipt, &Error{Kind: InvalidSource, Stage: "source"}
	}
	receipt.SourceID, receipt.SHA256, receipt.Size = source.ID, *source.SHA256, *source.ByteSize
	receipt.Key = key
	parent := ctx
	ctx, cancel := context.WithTimeout(parent, 2*r.timeout)
	defer cancel()
	input := contextReaderAt{ctx, original}
	h := sha256.New()
	md5Hash := md5.New()
	n, err := io.Copy(io.MultiWriter(h, md5Hash), io.NewSectionReader(input, 0, receipt.Size+1))
	if err != nil {
		return receipt, localError(parent, ctx, "source")
	}
	if err := ctx.Err(); err != nil {
		return receipt, localError(parent, ctx, "source")
	}
	if n != receipt.Size || hex.EncodeToString(h.Sum(nil)) != receipt.SHA256 {
		return receipt, &Error{Kind: InvalidSource, Stage: "source"}
	}
	putCtx, putCancel := context.WithTimeout(ctx, r.timeout)
	_, putErr := r.client.PutObject(putCtx, &s3.PutObjectInput{
		Bucket: aws.String(r.bucket), Key: aws.String(receipt.Key),
		Body:          io.NewSectionReader(contextReaderAt{putCtx, original}, 0, receipt.Size),
		ContentLength: aws.Int64(receipt.Size), ContentType: aws.String("application/octet-stream"),
		IfNoneMatch: aws.String("*"),
		// R2 rejects a changed body before committing it under this hash key.
		// This guard never replaces the complete GET+SHA256 certification.
		ContentMD5: aws.String(base64.StdEncoding.EncodeToString(md5Hash.Sum(nil))),
	})
	putCancel()
	receipt.PutOutcome = Created
	if putErr != nil {
		receipt.PutOutcome = Unknown
		failure := remoteError(parent, putErr, "put")
		if failure.HTTPStatus == http.StatusPreconditionFailed {
			receipt.PutOutcome = Existing
		}
		if failure.Kind != Retryable && failure.HTTPStatus != http.StatusPreconditionFailed && failure.HTTPStatus != http.StatusConflict {
			return receipt, failure
		}
		// Even a transport error/timeout/5xx may follow a committed PUT. A GET
		// can reconcile it, but absence is never permission for a blind overwrite.
	}
	getCtx, getCancel := context.WithTimeout(ctx, r.timeout)
	defer getCancel()
	result, err := r.client.GetObject(getCtx, &s3.GetObjectInput{Bucket: aws.String(r.bucket), Key: aws.String(receipt.Key)})
	if err != nil {
		return receipt, remoteError(parent, err, "verify")
	}
	// Stream all bytes (up to the declared source bound + 1) irrespective of
	// ETag, Content-Length, or metadata. Never certify a partial/interrupted GET.
	h.Reset()
	n, err = io.Copy(h, io.LimitReader(result.Body, receipt.Size+1))
	closeErr := result.Body.Close()
	if getCtx.Err() != nil {
		return receipt, localError(parent, getCtx, "verify")
	}
	// Client.Timeout has its own timer of the same length; under load it can
	// cut the read before getCtx expires. That is still the internal deadline.
	if isTimeout(err) || isTimeout(closeErr) {
		return receipt, &Error{Kind: Retryable, Stage: "verify", contextErr: context.DeadlineExceeded}
	}
	if err != nil || closeErr != nil {
		return receipt, &Error{Kind: Retryable, Stage: "verify"}
	}
	if n != receipt.Size || hex.EncodeToString(h.Sum(nil)) != receipt.SHA256 {
		return receipt, &Error{Kind: Conflict, Stage: "verify"}
	}
	receipt.State, receipt.VerifiedAt = Verified, time.Now().UTC()
	return receipt, nil
}

func isTimeout(err error) bool {
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout()
}

func validHash(hash string) bool {
	d, err := hex.DecodeString(hash)
	return err == nil && len(d) == sha256.Size && hex.EncodeToString(d) == hash
}

type contextReaderAt struct {
	ctx context.Context
	r   io.ReaderAt
}

func (r contextReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.ReadAt(p, off)
}

func localError(parent, operation context.Context, stage string) *Error {
	if parent.Err() != nil {
		return &Error{Kind: Canceled, Stage: stage, contextErr: parent.Err()}
	}
	if operation.Err() != nil {
		return &Error{Kind: Retryable, Stage: stage, contextErr: operation.Err()}
	}
	return &Error{Kind: InvalidSource, Stage: stage}
}

func remoteError(parent context.Context, err error, stage string) *Error {
	failure := &Error{Kind: Retryable, Stage: stage}
	var response *smithyhttp.ResponseError
	if errors.As(err, &response) {
		failure.HTTPStatus = response.HTTPStatusCode()
		switch status := failure.HTTPStatus; {
		case status == 0:
			// The SDK can wrap a transport failure in a ResponseError with
			// no HTTP response. It remains an ambiguous retryable outcome.
		case status == 401 || status == 403:
			failure.Kind = Authentication
		case status == 404 || status == 408 || status == 409 || status == 412 || status == 429 || status >= 500:
			failure.Kind = Retryable
		default:
			failure.Kind = Configuration
		}
	}
	var apiError smithy.APIError
	if errors.As(err, &apiError) {
		// R2's XML code distinguishes upload interruptions from malformed
		// requests, and missing buckets from pending object keys. See doc.go.
		switch code := apiError.ErrorCode(); {
		case failure.HTTPStatus == 404 && code == "NoSuchBucket":
			failure.Kind = Configuration
		case failure.HTTPStatus == 400 && (code == "ClientDisconnect" || code == "IncompleteBody"):
			failure.Kind = Retryable
		case stage == "put" && failure.HTTPStatus == 400 && code == "BadDigest":
			failure.Kind = InvalidSource
		}
	}
	// Internal deadlines always remain retryable, whether headers or body
	// stalled. Only the caller's canceled/deadline context means Canceled.
	if errors.Is(err, context.DeadlineExceeded) {
		failure.contextErr = context.DeadlineExceeded
	}
	if errors.Is(err, context.Canceled) {
		failure.contextErr = context.Canceled
	}
	if parent.Err() != nil {
		failure.Kind, failure.contextErr = Canceled, parent.Err()
	}
	var safe *Error
	if errors.As(err, &safe) {
		return safe
	}
	return failure
}
