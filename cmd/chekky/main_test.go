package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/archive"
	"github.com/korjavin/chekky/internal/config"
	"github.com/korjavin/chekky/internal/contracts"
	"github.com/korjavin/chekky/internal/extraction/haiku"
	"github.com/korjavin/chekky/internal/jobs"
	"github.com/korjavin/chekky/internal/notifications"
	"github.com/korjavin/chekky/internal/storage"
	"github.com/korjavin/chekky/internal/telegram"
)

// All startup seams use synthetic adapters. No test can reach a live service.
type denyTransport struct{}

func (denyTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("synthetic outage")
}

type startupArchive struct{}

func (startupArchive) Key(contracts.Source) (string, error) {
	return "", &archive.Error{Kind: archive.Configuration}
}
func (startupArchive) Archive(context.Context, contracts.Source, io.ReaderAt) (archive.Receipt, error) {
	panic("unexpected archive")
}

type startupSender struct{}

func (startupSender) Send(context.Context, notifications.Action, telegram.Gate) telegram.OutputOutcome {
	return telegram.OutputOutcome{Status: telegram.OutputRejected}
}
func runWithAPI(ctx context.Context, getenv func(string) string, out io.Writer, newAPI func(string) telegram.API) error {
	return runWithServices(ctx, getenv, out, func(getenv func(string) string) (services, error) {
		token, err := config.TelegramToken(getenv)
		if err != nil {
			return services{}, err
		}
		extractor, err := haiku.New(haiku.Options{APIKey: "synthetic", Transport: denyTransport{}})
		return services{api: newAPI(token), extractor: extractor, archiver: startupArchive{}, sender: startupSender{}, botIdentity: func(context.Context) (int64, error) { return 123, nil }}, err
	})
}

func TestInvalidAllowlistExitsBeforeIO(t *testing.T) {
	for _, groups := range []string{"", "123", "-123,broken"} {
		t.Run(groups, func(t *testing.T) {
			dataDir := t.TempDir()
			env := packagingEnv(dataDir)
			env["CHEKKY_ALLOWED_GROUP_IDS"] = groups
			err := run(context.Background(), func(k string) string { return env[k] }, io.Discard)
			if err == nil {
				t.Fatal("invalid allowlist accepted")
			}
			assertNoLocalSideEffects(t, dataDir)
		})
	}
}

type startupAPI struct {
	cancel  context.CancelFunc
	started *bool
}

func (a startupAPI) Updates(ctx context.Context, _ int64) ([]telegram.Update, error) {
	*a.started = true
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
		case "CHEKKY_MODEL":
			return "claude-haiku-5-5"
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
	newAPI := func(string) telegram.API { return startupAPI{cancel, &started} }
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
	dir := t.TempDir()
	env := packagingEnv(dir)
	env["CHEKKY_TELEGRAM_BOT_TOKEN"] = ""
	err := run(context.Background(), func(k string) string { return env[k] }, io.Discard)
	if err == nil {
		t.Fatal("missing token accepted")
	}
	assertNoLocalSideEffects(t, dir)
}

func assertNoLocalSideEffects(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatal("local side effects occurred before validation")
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
		case "CHEKKY_MODEL":
			return "claude-haiku-5-5"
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
				case "CHEKKY_MODEL":
					return "claude-haiku-5-5"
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

func packagingEnv(dir string) map[string]string {
	return map[string]string{
		"CHEKKY_ALLOWED_GROUP_IDS": "-123", "CHEKKY_DATA_DIR": dir,
		"CHEKKY_TELEGRAM_BOT_TOKEN": "123:synthetic", "CHEKKY_MODEL": "claude-haiku-5-5",
		"CHEKKY_TIMEZONE": "Europe/Berlin", "CHEKKY_ANTHROPIC_API_KEY": "synthetic-anthropic",
		"CHEKKY_R2_ENDPOINT": "https://0123456789abcdef0123456789abcdef.r2.cloudflarestorage.com",
		"CHEKKY_R2_BUCKET":   "synthetic-private", "CHEKKY_R2_ACCESS_KEY_ID": "synthetic-access", "CHEKKY_R2_SECRET_ACCESS_KEY": "synthetic-secret",
	}
}

func TestPackagingInterfaceAndCredentialsValidateBeforeIO(t *testing.T) {
	for _, key := range []string{"CHEKKY_TELEGRAM_BOT_TOKEN", "CHEKKY_ANTHROPIC_API_KEY", "CHEKKY_R2_ENDPOINT", "CHEKKY_R2_BUCKET", "CHEKKY_R2_ACCESS_KEY_ID", "CHEKKY_R2_SECRET_ACCESS_KEY"} {
		t.Run(key, func(t *testing.T) {
			dir := t.TempDir()
			env := packagingEnv(dir)
			env[key] = ""
			err := run(context.Background(), func(k string) string { return env[k] }, io.Discard)
			if err == nil || strings.Contains(err.Error(), "synthetic-secret") || strings.Contains(err.Error(), "synthetic-anthropic") {
				t.Fatal("invalid secret configuration accepted/exposed")
			}
			assertNoLocalSideEffects(t, dir)
		})
	}
	env := packagingEnv(t.TempDir())
	if _, err := productionServices(func(k string) string { return env[k] }); err != nil {
		t.Fatal("packaging interface requires obsolete CF-AI/provider config")
	}
}

func TestMissingOrInaccessibleDataDirectoryFailsClosed(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{filepath.Join(root, "missing"), file, filepath.Join(file, "nested")} {
		env := packagingEnv(dir)
		err := runWithAPI(context.Background(), func(k string) string { return env[k] }, io.Discard, func(string) telegram.API { return conflictAPI{} })
		if err == nil {
			t.Fatal("unusable data path accepted")
		}
	}
	if _, err := os.Stat(filepath.Join(root, "missing")); !os.IsNotExist(err) {
		t.Fatal("missing volume directory auto-created")
	}
}

func TestExplicitRecoveryUsesLedgerAndExitsBeforePolling(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := storage.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	blobs, err := storage.NewBlobStore(dir, db)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("synthetic")
	s, err := blobs.Capture(ctx, contracts.Source{Key: contracts.SourceKey{ChatID: -123, MessageID: 1}, FileID: "synthetic", FileUniqueID: "synthetic", Kind: "photo", ReceivedAt: time.Now()}, bytes.NewReader(data), storage.BlobCheck{Size: int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureSourceWork(ctx, s.ID, jobs.ExtractionVersion); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	c, err := db.ClaimDue(ctx, now, now.Add(time.Minute), []storage.JobKind{storage.ArchiveJob})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ParkJob(ctx, *c, storage.ReasonAuth, now); err != nil {
		t.Fatal(err)
	}
	extraction, err := db.ClaimDue(ctx, now, now.Add(time.Minute), []storage.JobKind{storage.ExtractionJob})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.ParkJob(ctx, *extraction, storage.ReasonAuth, now); err != nil {
		t.Fatal(err)
	}
	db.Close()
	env := packagingEnv(dir)
	var out bytes.Buffer
	if err := runMode(ctx, func(k string) string { return env[k] }, &out, func(func(string) string) (services, error) { return services{api: capturePanicAPI{}}, nil }, c.Job.ID); err != nil {
		t.Fatal(err)
	}
	db, err = storage.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	j, err := db.Job(ctx, c.Job.ID)
	if err != nil || j.State != storage.JobRetry || j.Reason != storage.ReasonOperatorRecovery {
		t.Fatal("recovery did not use durable job API")
	}
	j, err = db.Job(ctx, extraction.Job.ID)
	if err != nil || j.State != storage.JobParked || strings.Contains(out.String(), "re-arm") {
		t.Fatal("explicit recovery ran the startup re-arm pass")
	}
	db.Close()

	// A normal start re-arms the auth-parked extraction job once.
	out.Reset()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	started := false
	if err := runWithAPI(runCtx, func(k string) string { return env[k] }, &out, func(string) telegram.API { return startupAPI{cancel, &started} }); err != nil || !started {
		t.Fatalf("normal start failed: %v", err)
	}
	if !strings.Contains(out.String(), "Startup re-arm: 1 parked extraction job(s) scheduled.") {
		t.Fatalf("startup re-arm missing: %q", out.String())
	}
}

type capturePanicAPI struct{}

func (capturePanicAPI) Updates(context.Context, int64) ([]telegram.Update, error) {
	panic("recovery polled")
}
func (capturePanicAPI) Original(context.Context, string, string, *int64) ([]byte, error) {
	panic("recovery fetched")
}
