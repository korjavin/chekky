package telegram

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/storage"
)

type Ingress struct {
	Gate  Gate
	Store *storage.Store
}

func allowed(gate Gate, chatID int64, chatType string) bool {
	return gate != nil && chatID < 0 && (chatType == "group" || chatType == "supergroup") && gate.Allows(chatID)
}

// Accept drops unauthorized/unsupported input before any content persistence or
// file access. Only the numeric cursor is persisted for ignored updates.
func (i *Ingress) Accept(ctx context.Context, offset int64, update Update) error {
	if update.UpdateID < 0 || update.UpdateID == math.MaxInt64 {
		return ErrProtocol
	}
	m := update.Message
	var source *contracts.Source
	var metadata *contracts.SourceMetadata
	var size *int64
	var chatType string
	if m != nil && allowed(i.Gate, m.Chat.ID, m.Chat.Type) {
		attachment, kind := selectAttachment(m)
		if attachment != nil {
			if m.MessageID <= 0 || m.Date <= 0 || attachment.FileID == "" || attachment.FileUniqueID == "" || attachment.FileSize != nil && *attachment.FileSize < 0 {
				return ErrProtocol // don't acknowledge a malformed supported submission
			}
			source = &contracts.Source{
				Key:      contracts.SourceKey{ChatID: m.Chat.ID, MessageID: m.MessageID, AttachmentIndex: 0},
				UpdateID: update.UpdateID, MediaGroupID: m.MediaGroupID,
				FileID: attachment.FileID, FileUniqueID: attachment.FileUniqueID,
				Kind: kind, ReceivedAt: time.Unix(m.Date, 0).UTC(),
			}
			if kind == "photo" {
				mime := "image/jpeg"
				source.MIMEType = &mime
			} else if attachment.MIMEType != "" {
				mime := attachment.MIMEType
				source.MIMEType = &mime
			}
			size, chatType = attachment.FileSize, m.Chat.Type
			snapshot := contracts.CaptureSourceMetadata(m.From, m.SenderChat, m.ForwardOrigin)
			metadata = &snapshot
		}
	}
	return i.Store.AcceptTelegram(ctx, offset, update.UpdateID+1, source, chatType, size, metadata)
}

func selectAttachment(m *Message) (*Attachment, string) {
	if len(m.Photo) > 0 {
		// PhotoSize variants are alternate resolutions of ONE attachment. Rank by
		// pixel area, using byte size only to break ties; don't trust array order.
		best := &m.Photo[0]
		for n := 1; n < len(m.Photo); n++ {
			candidate := &m.Photo[n]
			area, bestArea := float64(candidate.Width)*float64(candidate.Height), float64(best.Width)*float64(best.Height)
			if area > bestArea || area == bestArea && candidate.FileSize != nil && (best.FileSize == nil || *candidate.FileSize > *best.FileSize) {
				best = candidate
			}
		}
		return best, "photo"
	}
	if m.Document != nil && supportedDocument(m.Document) {
		return m.Document, "document"
	}
	return nil, ""
}

func supportedDocument(document *Attachment) bool {
	if strings.HasPrefix(document.MIMEType, "image/") || document.MIMEType == "application/pdf" {
		return true
	}
	// Document.mime_type is optional in the Bot API. An absent/generic MIME can
	// use the sender filename only as a format hint, never as a path or URL.
	// Preprocessing later validates content; originals are retained regardless.
	if document.MIMEType == "" || document.MIMEType == "application/octet-stream" {
		switch strings.ToLower(filepath.Ext(document.FileName)) {
		case ".pdf", ".jpg", ".jpeg", ".png", ".webp", ".gif", ".bmp", ".tif", ".tiff", ".heic", ".heif", ".avif":
			return true
		}
	}
	return false
}

func wait(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func cancelled(ctx context.Context, err error) bool {
	return ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
}
