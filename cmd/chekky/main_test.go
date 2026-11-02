package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/storage"
	"github.com/korjavin/chekky/internal/telegram"
)

func TestInvalidAllowlistExitsBeforeIO(t *testing.T) {
	for _, groups := range []string{"", "123", "-123,broken"} {
		t.Run(groups, func(t *testing.T) {
			dataDir := filepath.Join(t.TempDir(), "must-not-exist")
			err := run(context.Background(), func(k string) string {
				switch k {
				case "CHEKKY_ALLOWED_GROUP_IDS":
					return groups
				case "CHEKKY_DATA_DIR":
					return dataDir
				case "CHEKKY_PROVIDER":
					return "cloudflare-workers-ai"
				case "CHEKKY_MODEL":
					return "@cf/cloudflare/clairic"
				default:
					return ""
				}
			}, io.Discard)
			if err == nil {
				t.Fatal("invalid allowlist accepted")
			}
			if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
				t.Fatalf("storage touched before validation: %v", err)
			}
		})
	}
}

type startupAPI struct{ cancel context.CancelFunc }

func (a startupAPI) Updates(ctx context.Context, _ int64) ([]telegram.Update, error) {
	a.cancel()
	return nil, ctx.Err()
}
func (a startupAPI) Original(context.Context, string, string, *int64) ([]byte, error) {
	panic("unexpected download")
}

func TestStartupVerifiesOriginalsBeforeReady(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	getenv := func(k string) string {
		switch k {
		case "CHEKKY_ALLOWED_GROUP_IDS":
			return "-100123"
		case "CHEKKY_DATA_DIR":
			return dir
		case "CHEKKY_PROVIDER":
			return "cloudflare-workers-ai"
		case "CHEKKY_MODEL":
			return "@cf/cloudflare/clairic"
		case "CHEKKY_TELEGRAM_BOT_TOKEN":
			return "123:synthetic-token"
		}
		return ""
	}
	db, err := storage.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	blobs, err := storage.NewBlobStore(dir, db)
	if err != nil {
		t.Fatal(err)
	}
	input := []byte("synthetic private original")
	source, err := blobs.Capture(ctx, contracts.Source{
		Key:    contracts.SourceKey{ChatID: -100123, MessageID: 1},
		FileID: "synthetic", FileUniqueID: "synthetic", Kind: "photo", ReceivedAt: time.Now(),
	}, bytes.NewReader(input), storage.BlobCheck{Size: int64(len(input))})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	started := false
	newAPI := func(string) telegram.API { started = true; return startupAPI{cancel} }
	if err := runWithAPI(runCtx, getenv, &out, newAPI); err != nil || out.Len() == 0 || !started {
		t.Fatalf("valid originals blocked startup: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, *source.BlobPath), bytes.Repeat([]byte("x"), len(input)), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	started = false
	err = runWithAPI(ctx, getenv, &out, newAPI)
	if err == nil || err.Error() != "verify original storage failed; stored acknowledgments blocked" || out.Len() != 0 || started {
		t.Fatalf("corruption did not block startup with a redacted error: %v", err)
	}
}

func TestInvalidTokenBeforeLocalIO(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "untouched")
	err := run(context.Background(), func(k string) string {
		switch k {
		case "CHEKKY_ALLOWED_GROUP_IDS":
			return "-123"
		case "CHEKKY_DATA_DIR":
			return dir
		case "CHEKKY_PROVIDER":
			return "cloudflare-workers-ai"
		case "CHEKKY_MODEL":
			return "@cf/cloudflare/clairic"
		}
		return ""
	}, io.Discard)
	if err == nil {
		t.Fatal("missing token accepted")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("local I/O before token validation")
	}
}

func TestProcessLockExcludesCompetitorAndReleases(t *testing.T) {
	dir := t.TempDir()
	first, err := processLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if second, err := processLock(dir); err == nil {
		second.Close()
		t.Fatal("competing process lock succeeded")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	third, err := processLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer third.Close()
	info, err := os.Stat(filepath.Join(dir, "chekky.lock"))
	if err != nil || info.Mode().Perm()&0077 != 0 {
		t.Fatal("lock file not private")
	}
}

type conflictAPI struct{}

func (conflictAPI) Updates(context.Context, int64) ([]telegram.Update, error) {
	return nil, telegram.ErrConflict
}
func (conflictAPI) Original(context.Context, string, string, *int64) ([]byte, error) {
	panic("unexpected download")
}

func TestTelegramConflictReturnsOperatorErrorAndReleasesLock(t *testing.T) {
	dir := t.TempDir()
	err := runWithAPI(context.Background(), func(k string) string {
		switch k {
		case "CHEKKY_ALLOWED_GROUP_IDS":
			return "-123"
		case "CHEKKY_DATA_DIR":
			return dir
		case "CHEKKY_PROVIDER":
			return "cloudflare-workers-ai"
		case "CHEKKY_MODEL":
			return "@cf/cloudflare/clairic"
		case "CHEKKY_TELEGRAM_BOT_TOKEN":
			return "123:synthetic"
		}
		return ""
	}, io.Discard, func(string) telegram.API { return conflictAPI{} })
	if !errors.Is(err, telegram.ErrConflict) {
		t.Fatalf("409 not surfaced: %v", err)
	}
	lock, err := processLock(dir)
	if err != nil {
		t.Fatal("lock not released on exit")
	}
	lock.Close()
}

type shutdownAPI struct {
	cancel       context.CancelFunc
	beforeCursor bool
}

func (a shutdownAPI) Updates(context.Context, int64) ([]telegram.Update, error) {
	if a.beforeCursor {
		a.cancel()
	}
	size := int64(len("synthetic-original"))
	return []telegram.Update{{UpdateID: 100, Message: &telegram.Message{
		MessageID: 1, Date: 1793650000,
		Chat:  telegram.Chat{ID: -123, Type: "supergroup"},
		Photo: []telegram.Attachment{{FileID: "synthetic", FileUniqueID: "synthetic", FileSize: &size, Width: 100, Height: 200}},
	}}}, nil
}

func (a shutdownAPI) Original(context.Context, string, string, *int64) ([]byte, error) {
	// Cancellation at the transport/capture handoff makes the real BlobStore
	// receive a cancelled context. Its error must survive redaction as shutdown.
	a.cancel()
	return []byte("synthetic-original"), nil
}

func TestShutdownDuringCursorOrCaptureExitsCleanly(t *testing.T) {
	for _, beforeCursor := range []bool{false, true} {
		t.Run(fmt.Sprint(beforeCursor), func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var out bytes.Buffer
			err := runWithAPI(ctx, func(k string) string {
				switch k {
				case "CHEKKY_ALLOWED_GROUP_IDS":
					return "-123"
				case "CHEKKY_DATA_DIR":
					return dir
				case "CHEKKY_PROVIDER":
					return "cloudflare-workers-ai"
				case "CHEKKY_MODEL":
					return "@cf/cloudflare/clairic"
				case "CHEKKY_TELEGRAM_BOT_TOKEN":
					return "123:synthetic"
				}
				return ""
			}, &out, func(string) telegram.API { return shutdownAPI{cancel: cancel, beforeCursor: beforeCursor} })
			if err != nil {
				t.Fatalf("normal shutdown reported as failure: %v", err)
			}
			db, err := storage.Open(context.Background(), dir)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			entries, err := db.TelegramInbox(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if beforeCursor && len(entries) != 0 {
				t.Fatal("cancelled transaction persisted inbox")
			}
			if !beforeCursor && (len(entries) != 1 || entries[0].Outcome == "captured") {
				t.Fatal("cancelled capture lost intent or claimed saved")
			}
		})
	}
}
