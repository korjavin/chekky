package telegram

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/korjavin/chekky/internal/storage"
)

func TestFinalAttemptFailureIsReportedAfterRestartWithoutRetryOrPollSpam(t *testing.T) {
	for _, failure := range []string{"cancellation", "auth", "409", "local_capture", "ordinary_fetch"} {
		t.Run(failure, func(t *testing.T) {
			ctx, dir := context.Background(), t.TempDir()
			p, db := testPoller(t, dir)
			if err := p.Ingress.Accept(ctx, 0, fixtureUpdate(t, 100, 10, photoFixture)); err != nil {
				t.Fatal(err)
			}
			entries, err := db.TelegramInbox(ctx)
			if err != nil || len(entries) != 1 {
				t.Fatal("missing intent")
			}
			id := entries[0].SourceID
			for attempt := 0; attempt < storage.MaxFetchAttempts-1; attempt++ {
				if err := db.BeginTelegramFetch(ctx, id); err != nil {
					t.Fatal(err)
				}
			}
			attemptCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			var beforeRestart bytes.Buffer
			p.Operator = &beforeRestart
			var restoreStaging func()
			calls := 0
			p.API = stubAPI{original: func(context.Context, string, string, *int64) ([]byte, error) {
				calls++
				switch failure {
				case "cancellation":
					cancel()
					return nil, attemptCtx.Err()
				case "auth":
					return nil, ErrAuth
				case "409":
					return nil, ErrConflict
				case "ordinary_fetch":
					return nil, ErrFetch
				case "local_capture":
					// A real filesystem obstruction after download, before staging.
					// Preserve the original staging tree and restore it for restart.
					stage := filepath.Join(dir, "originals/staging")
					preserved := stage + "-preserved"
					if err := os.Rename(stage, preserved); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(stage, []byte("synthetic obstruction"), 0600); err != nil {
						t.Fatal(err)
					}
					restoreStaging = func() {
						if err := os.Remove(stage); err != nil {
							t.Fatal(err)
						}
						if err := os.Rename(preserved, stage); err != nil {
							t.Fatal(err)
						}
					}
					return []byte("synthetic-original"), nil
				default:
					t.Fatal("unknown test failure")
					return nil, nil
				}
			}}
			err = p.CapturePending(attemptCtx)
			switch failure {
			case "cancellation":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("lost cancellation: %v", err)
				}
			case "auth":
				if !errors.Is(err, ErrAuth) {
					t.Fatalf("lost auth stop: %v", err)
				}
			case "409":
				if !errors.Is(err, ErrConflict) {
					t.Fatalf("lost 409 stop: %v", err)
				}
			case "local_capture":
				if err == nil || !strings.Contains(err.Error(), "capture original failed") {
					t.Fatalf("local capture failure hidden: %v", err)
				}
			case "ordinary_fetch":
				if err != nil || strings.Count(beforeRestart.String(), "operator recovery required") != 1 {
					t.Fatal("ordinary exhaustion warning missing")
				}
			}
			if restoreStaging != nil {
				restoreStaging()
			}
			if calls != 1 {
				t.Fatal("final attempt retried")
			}
			entries, err = db.TelegramInbox(ctx)
			if err != nil || len(entries) != 1 || entries[0].Outcome != "fetch_failed" || entries[0].FetchAttempts != storage.MaxFetchAttempts {
				t.Fatal("exhausted intent/budget not retained")
			}
			source, err := db.Source(ctx, id)
			if err != nil || source.Status == "stored" || source.SHA256 != nil {
				t.Fatal("failed capture claims saved")
			}
			db.Close()
			// Each process surfaces an unresolved capture once, including when the
			// last attempt exited before finish. Further polls emit no duplicates.
			for restart := 0; restart < 2; restart++ {
				p, db = testPoller(t, dir)
				var operator bytes.Buffer
				p.Operator = &operator
				p.API = stubAPI{original: func(context.Context, string, string, *int64) ([]byte, error) {
					t.Fatal("exhausted download refetched")
					return nil, nil
				}}
				for poll := 0; poll < 2; poll++ {
					if err := p.CapturePending(ctx); err != nil {
						t.Fatal(err)
					}
				}
				if strings.Count(operator.String(), "operator recovery required") != 1 || !strings.Contains(operator.String(), "original not saved") {
					t.Fatal("exhaustion silently skipped or warning repeated during polling")
				}
				entries, err = db.TelegramInbox(ctx)
				if err != nil || len(entries) != 1 || entries[0].FetchAttempts != storage.MaxFetchAttempts || entries[0].Outcome != "fetch_failed" {
					t.Fatal("restart changed exhausted intent")
				}
				if offset, err := db.TelegramOffset(ctx); err != nil || offset != 101 {
					t.Fatal("restart changed committed cursor")
				}
				db.Close()
			}
		})
	}
}

func TestStoredCaptureRecoversInboxWithoutRefetchAndRefusesCorruptBytes(t *testing.T) {
	for _, scenario := range []string{"restart", "corrupt_bytes"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, dir := context.Background(), t.TempDir()
			p, db := testPoller(t, dir)
			if err := p.Ingress.Accept(ctx, 0, fixtureUpdate(t, 100, 10, photoFixture)); err != nil {
				t.Fatal(err)
			}
			entries, err := db.TelegramInbox(ctx)
			if err != nil || len(entries) != 1 {
				t.Fatal("missing pending intent")
			}
			id := entries[0].SourceID
			for attempt := 0; attempt < storage.MaxFetchAttempts; attempt++ {
				if err := db.BeginTelegramFetch(ctx, id); err != nil {
					t.Fatal(err)
				}
			}
			source, err := db.Source(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			data := []byte("synthetic-original")
			saved, err := p.Blobs.Capture(ctx, source, bytes.NewReader(data), storage.BlobCheck{Size: int64(len(data))})
			if err != nil {
				t.Fatal(err)
			}
			// Simulate a stop AFTER durable capture but BEFORE inbox finalization.
			if scenario == "restart" {
				db.Close()
				p, db = testPoller(t, dir)
			} else {
				if err := os.WriteFile(filepath.Join(dir, *saved.BlobPath), bytes.Repeat([]byte("x"), len(data)), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var operator bytes.Buffer
			p.Operator = &operator
			p.API = stubAPI{original: func(context.Context, string, string, *int64) ([]byte, error) {
				t.Fatal("stored source refetched")
				return nil, nil
			}}
			err = p.CapturePending(ctx)
			entries, readErr := db.TelegramInbox(ctx)
			if readErr != nil || len(entries) != 1 || entries[0].FetchAttempts != storage.MaxFetchAttempts {
				t.Fatal("recovery changed retry budget")
			}
			if scenario == "restart" {
				if err != nil || entries[0].Outcome != "captured" {
					t.Fatalf("stored inbox handoff not recovered: %v", err)
				}
			} else {
				if err == nil || err.Error() != "verify captured original failed" || entries[0].Outcome != "fetch_failed" {
					t.Fatal("corrupted original was accepted as captured")
				}
				if _, err := p.Blobs.Recover(ctx); err == nil {
					t.Fatal("corruption did not block startup recovery")
				}
			}
			if operator.Len() != 0 {
				t.Fatal("stored source emitted an unsaved/exhaustion warning")
			}
			persisted, err := db.Source(ctx, id)
			if err != nil || *persisted.SHA256 != *saved.SHA256 || persisted.FileID != source.FileID {
				t.Fatal("recovery rewrote immutable source")
			}
		})
	}
}

func TestRunClassifiesRejectedInputWithoutAdvancingCursor(t *testing.T) {
	for _, rejection := range []string{"malformed", "provenance_conflict", "metadata_conflict"} {
		t.Run(rejection, func(t *testing.T) {
			ctx := context.Background()
			p, db := testPoller(t, t.TempDir())
			update := fixtureUpdate(t, 100, 10, photoFixture)
			var want error = ErrProtocol
			var wantOffset int64
			if rejection != "malformed" {
				if err := p.Ingress.Accept(ctx, 0, update); err != nil {
					t.Fatal(err)
				}
				p.API = stubAPI{original: func(context.Context, string, string, *int64) ([]byte, error) {
					return []byte("synthetic-original"), nil
				}}
				if err := p.CapturePending(ctx); err != nil {
					t.Fatal(err)
				}
				want, wantOffset = storage.ErrTelegramIntentConflict, 101
			}
			switch rejection {
			case "malformed":
				update.Message.Photo[0].FileID = ""
			case "provenance_conflict":
				update.Message.Photo[0].FileID = "private-conflicting-file-id"
			case "metadata_conflict":
				size := int64(19)
				update.Message.Photo[0].FileSize = &size
			}
			p.API = stubAPI{updates: func(context.Context, int64) ([]Update, error) { return []Update{update}, nil }}
			err := p.Run(ctx)
			if !errors.Is(err, want) || err.Error() != want.Error() {
				t.Fatalf("rejected input reported as storage failure or exposed content: %v", err)
			}
			if offset, err := db.TelegramOffset(ctx); err != nil || offset != wantOffset {
				t.Fatal("rejected input advanced cursor")
			}
			sources, err := db.Sources(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if rejection == "malformed" {
				if len(sources) != 0 {
					t.Fatal("malformed intent persisted")
				}
			} else if len(sources) != 1 || sources[0].FileID != "same-file" {
				t.Fatal("conflict replaced source intent")
			}
		})
	}
}
