// Package contracts owns the source/attempt boundary shared by later children.
package contracts

import "time"

// SourceKey identifies an attachment occurrence. Equal bytes or file_unique_id
// in another message remain distinct submissions, including album members.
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
	ReceivedAt   time.Time
	Status       string  // pending, stored, save_failed (capture state only)
	SHA256       *string // lowercase hex of original bytes; nil until stored
	BlobPath     *string // host-relative path; nil until stored, never a URL
	ByteSize     *int64
}

// Attempt records provider execution, NOT header success. Completed requires raw
// output; malformed/transport/auth errors are provider_error, operator-only.
// Later .6 adds separate header_status/item_status and exact result/item fields.
// Only valid date + exact total + supported original currency means header
// success; merchant is optional and partial items never downgrade that outcome.
type Attempt struct {
	ID            int64
	SourceID      int64
	Model         string
	PromptVersion string
	ReferenceDate string // YYYY-MM-DD; original ReceivedAt in Europe/Berlin
	CreatedAt     time.Time
	Status        string // completed or provider_error
	RawResponse   []byte // private SQLite content, never logs; nil when absent
}
