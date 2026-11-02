// Package jobs defines durable work ownership; workers are implemented later.
package jobs

import (
	"context"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
)

// Queue uses only storage's jobs table. Claim atomically chooses queued work or
// an expired lease. Extend/Complete require matching owner and unexpired lease.
// Retry persists available_at with bounded backoff; no in-memory-only retries.
type Queue interface {
	Claim(ctx context.Context, owner string, now time.Time, lease time.Duration) (*contracts.Job, error)
	Extend(ctx context.Context, id int64, owner string, now, until time.Time) error
	Complete(ctx context.Context, id int64, owner string, now time.Time) error
	Retry(ctx context.Context, id int64, owner string, now, availableAt time.Time, errorCode string) error
}

// Reprocess dates select document/source received time over a half-open interval
// in Europe/Berlin, converted to UTC at each boundary (including DST). Persist
// batches/members before enqueueing; include failed/undated receipts, stay silent.
type Reprocess interface {
	CreateBatch(ctx context.Context, fromUTC, untilUTC time.Time) (int64, error)
}

// Outbox uses notification_outbox. Enqueue happens with the state change it
// announces; a dedupe key prevents duplicate intents. Sending is at-least-once,
// and must reconcile a crash after Telegram accepts but before Sent commits.
// Expired leases recover after restart; permanent allowlist removal suppresses
// delivery. Reprocess batches never enqueue group actions.
type Outbox interface {
	ClaimNotification(ctx context.Context, owner string, now time.Time, lease time.Duration) (*contracts.Notification, error)
	Sent(ctx context.Context, id int64, owner string, now time.Time) error
	RetryNotification(ctx context.Context, id int64, owner string, now, availableAt time.Time) error
}
