// Package contracts owns the shared domain types. Transport/provider packages
// must not invent alternative identities, money representations or job tables.
package contracts

import (
	"errors"
	"regexp"
	"time"
)

// Decimal is a base-10 string, never a float. The zero value is invalid; use a
// nil *Decimal for an unknown amount/quantity. Preserve scale and original currency.
type Decimal string

var decimalPattern = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?$`)

func (d Decimal) Validate() error {
	if !decimalPattern.MatchString(string(d)) {
		return errors.New("invalid exact decimal")
	}
	return nil
}

// CategoryIDs is the fixed taxonomy-v1 vocabulary. Unknown provider categories
// are normalized to other by extraction, never created at runtime.
func CategoryID(raw string) string {
	switch raw {
	case "groceries", "household", "personal_care", "health", "dining", "transport", "car", "housing_utilities", "clothing", "electronics", "subscriptions", "leisure", "travel", "education":
		return raw
	default:
		return "other"
	}
}

// SourceKey identifies an attachment occurrence, not a receipt or a content hash.
// The same bytes/file_unique_id in another message are a distinct source.
type SourceKey struct {
	ChatID          int64
	MessageID       int64
	AttachmentIndex int
}

type Source struct {
	ID           int64
	Key          SourceKey
	UpdateID     int64
	MediaGroupID *string
	FileID       string
	FileUniqueID string
	Kind         string // photo or document
	MIMEType     *string
	SHA256       string // lowercase hex, computed over saved original bytes
	BlobPath     string // relative to data directory; no URLs
	ByteSize     int64
	ReceivedAt   time.Time
}

type AttemptSource struct {
	SourceID     int64
	DerivativeID *int64
	PageStart    int // 1-based inclusive original page range
	PageEnd      int
}

type LineItem struct {
	Name      *string
	Quantity  *Decimal
	UnitPrice *Decimal
	Total     *Decimal
	Category  string
}

// ExtractionAttempt is a completed immutable revision. Commit it, its source
// snapshot and all items atomically; activate only success, preserving prior good
// output on failure. RawResponse is private data stored in SQLite, never logs.
type ExtractionAttempt struct {
	DocumentID        int64
	PreviousAttemptID *int64
	Status            string // success, failed, not_receipt
	Provider          string
	Model             string
	PromptVersion     string
	SchemaVersion     string
	TaxonomyVersion   string
	CreatedAt         time.Time
	RawResponse       []byte
	StructuredJSON    *string
	ErrorCode         *string // bounded safe code, not provider error text/URLs
	Merchant          *string
	DocumentDate      *string // YYYY-MM-DD, independent of received time
	Total             *Decimal
	Currency          *string // original ISO currency; nil means unknown
	Sources           []AttemptSource
	Items             []LineItem
}

type Job struct {
	ID            int64
	Kind          string
	InboxUpdateID *int64
	DocumentID    *int64
	SourceID      *int64
	BatchID       *int64
	Attempts      int
	LeaseOwner    string
	LeaseUntil    time.Time
}

// Notification carries a fixed action kind, never arbitrary message text or a
// credentialed URL. The sender rechecks group access and durable prerequisites.
type Notification struct {
	ID         int64
	Kind       string // stored, extracted, save_failed, recognition_failed
	ChatID     int64
	MessageID  int64
	SourceID   *int64
	DocumentID *int64
	AttemptID  *int64
	LeaseOwner string
	LeaseUntil time.Time
}
