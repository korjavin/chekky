package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/storage"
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
	// No Telegram/provider implementation or network client is linked by run.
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
	if err := run(ctx, getenv, &out); err != nil || out.Len() == 0 {
		t.Fatalf("valid originals blocked startup: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, *source.BlobPath), bytes.Repeat([]byte("x"), len(input)), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	err = run(ctx, getenv, &out)
	if err == nil || err.Error() != "verify original storage failed; stored acknowledgments blocked" || out.Len() != 0 {
		t.Fatalf("corruption did not block startup with a redacted error: %v", err)
	}
}
