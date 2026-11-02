// Package telegram defines the future Telegram boundary; no active bot exists.
package telegram

import (
	"context"
	"io"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
)

// Gate applies at ingress before inbox/download/provider work and at egress
// immediately before a reply or reaction. Positive private chat IDs are denied.
type Gate interface{ Allows(chatID int64) bool }

type Update struct {
	ID         int64
	ChatID     int64
	MessageID  int64
	ReceivedAt time.Time
	JSON       []byte // durable inbox only; never log
}

// OriginalSink saves and fsyncs bytes and metadata before returning. No stored
// reaction is permitted before success. Capture owns disk operations, SQLite owns
// metadata; their crash-safe coordination is implemented in the capture child.
type OriginalSink interface {
	SaveOriginal(context.Context, contracts.Source, io.Reader) (int64, error)
}

// Inbox commits accepted updates and the next polling offset in one transaction.
// Only one poller per bot token; never persist the token or credentialed URLs.
type Inbox interface {
	AcceptUpdates(ctx context.Context, updates []Update, nextOffset int64) error
	NextOffset(context.Context) (int64, error)
}
