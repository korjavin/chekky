package telegram

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/korjavin/chekky/internal/storage"
)

type API interface {
	Updates(context.Context, int64) ([]Update, error)
	Original(context.Context, string, string, *int64) ([]byte, error)
}

// Poller is run once by the process holding the local data-directory lock.
// It has no outgoing Telegram methods and never invokes a provider.
type Poller struct {
	Ingress  *Ingress
	Blobs    *storage.BlobStore
	API      API
	Operator io.Writer
	wait     func(context.Context, time.Duration) error
	// Operator warnings are once per source per process, including unresolved
	// entries found at restart. This is diagnostic suppression, not retry state.
	reportedExhausted map[int64]bool
}

// Keep ordinary shutdown recognizable even when it interrupts a local storage
// operation. Other local failures use fixed text, never private driver details.
func localError(ctx context.Context, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.New(message)
}

func (p *Poller) pause(ctx context.Context, duration time.Duration) error {
	if p.wait != nil {
		return p.wait(ctx, duration)
	}
	return wait(ctx, duration)
}

func (p *Poller) Run(ctx context.Context) error {
	if err := p.CapturePending(ctx); err != nil {
		return err
	}
	failures := 0
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		offset, err := p.Ingress.Store.TelegramOffset(ctx)
		if err != nil {
			return localError(ctx, "read Telegram cursor failed")
		}
		updates, err := p.API.Updates(ctx, offset)
		if err != nil {
			if fatalAPI(err) || cancelled(ctx, err) {
				return err
			}
			if err := p.pause(ctx, retryDelay(err, failures)); err != nil {
				return err
			}
			failures++
			continue
		}
		failures = 0
		for n, update := range updates {
			if n > 0 && update.UpdateID <= updates[n-1].UpdateID {
				return ErrProtocol
			}
			if err := p.Ingress.Accept(ctx, offset, update); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if errors.Is(err, ErrProtocol) {
					return ErrProtocol
				}
				if errors.Is(err, storage.ErrTelegramIntentConflict) {
					return storage.ErrTelegramIntentConflict
				}
				return localError(ctx, "persist Telegram inbox/cursor failed")
			}
			offset = update.UpdateID + 1
		}
		if err := p.CapturePending(ctx); err != nil {
			return err
		}
	}
}

// CapturePending also runs at startup, so a confirmed update with an interrupted
// download is not lost. Previously authorized entries are re-gated against the
// current allowlist before verification, download, or capture activity.
func (p *Poller) CapturePending(ctx context.Context) error {
	entries, err := p.Ingress.Store.TelegramInbox(ctx)
	if err != nil {
		return localError(ctx, "read Telegram inbox failed")
	}
	for _, entry := range entries {
		if entry.Outcome == "captured" || entry.Outcome == "oversize" {
			continue
		}
		source, err := p.Ingress.Store.Source(ctx, entry.SourceID)
		if err != nil {
			return localError(ctx, "read Telegram source failed")
		}
		if !allowed(p.Ingress.Gate, source.Key.ChatID, entry.ChatType) {
			continue
		}
		if source.Status == "stored" {
			if _, err := p.Blobs.VerifiedSource(ctx, source.Key); err != nil {
				return localError(ctx, "verify captured original failed")
			}
			if err := p.Ingress.Store.FinishTelegramCapture(ctx, source.ID, "captured"); err != nil {
				return localError(ctx, "persist capture outcome failed")
			}
			continue
		}
		if entry.DeclaredSize != nil && *entry.DeclaredSize > MaxFileSize {
			if err := p.finish(ctx, source.ID, "oversize"); err != nil {
				return err
			}
			continue
		}
		if entry.FetchAttempts >= storage.MaxFetchAttempts {
			if err := p.reportExhausted(ctx, source.ID); err != nil {
				return err
			}
			continue
		}
		for attempt := entry.FetchAttempts; attempt < storage.MaxFetchAttempts; attempt++ {
			if err := p.Ingress.Store.BeginTelegramFetch(ctx, source.ID); err != nil {
				return localError(ctx, "persist fetch attempt failed")
			}
			data, err := p.API.Original(ctx, source.FileID, source.FileUniqueID, entry.DeclaredSize)
			if err != nil {
				if errors.Is(err, ErrConflict) || errors.Is(err, ErrAuth) || cancelled(ctx, err) {
					return err
				}
				if errors.Is(err, ErrOversize) {
					if err := p.finish(ctx, source.ID, "oversize"); err != nil {
						return err
					}
					break
				}
				if attempt+1 == storage.MaxFetchAttempts {
					if err := p.finish(ctx, source.ID, "fetch_failed"); err != nil {
						return err
					}
					break
				}
				if err := p.pause(ctx, retryDelay(err, attempt)); err != nil {
					return err
				}
				continue
			}
			if _, err := p.Blobs.Capture(ctx, source, bytes.NewReader(data), storage.BlobCheck{Size: int64(len(data))}); err != nil {
				// Disk/integrity failures are operator errors. Stop; never claim saved.
				return localError(ctx, "capture original failed; not acknowledged as saved")
			}
			if err := p.Ingress.Store.FinishTelegramCapture(ctx, source.ID, "captured"); err != nil {
				return localError(ctx, "persist capture outcome failed")
			}
			break
		}
	}
	return nil
}

func (p *Poller) finish(ctx context.Context, sourceID int64, outcome string) error {
	if err := p.Ingress.Store.FinishTelegramCapture(ctx, sourceID, outcome); err != nil {
		return localError(ctx, "persist capture outcome failed")
	}
	if outcome == "fetch_failed" {
		return p.reportExhausted(ctx, sourceID)
	}
	if p.Operator != nil {
		// Fixed messages only: no source IDs, content, file names, URLs or errors.
		if _, err := fmt.Fprintln(p.Operator, "Telegram capture oversize; original not saved; hosted limit is 20 MB."); err != nil {
			return localError(ctx, "write operator status failed")
		}
	}
	return nil
}

func (p *Poller) reportExhausted(ctx context.Context, sourceID int64) error {
	if p.reportedExhausted[sourceID] || p.Operator == nil {
		return nil
	}
	if _, err := fmt.Fprintln(p.Operator, "Telegram capture attempts exhausted; original not saved; operator recovery required."); err != nil {
		return localError(ctx, "write operator status failed")
	}
	if p.reportedExhausted == nil {
		p.reportedExhausted = make(map[int64]bool)
	}
	p.reportedExhausted[sourceID] = true
	return nil
}
