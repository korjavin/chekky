package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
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
