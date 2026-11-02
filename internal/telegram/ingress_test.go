package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/korjavin/chekky/internal/config"
	"github.com/korjavin/chekky/internal/storage"
)

func testPoller(t *testing.T, dir string) (*Poller, *storage.Store) {
	t.Helper()
	db, err := storage.Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	blobs, err := storage.NewBlobStore(dir, db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := blobs.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	return &Poller{
		Ingress: &Ingress{Gate: config.Config{AllowedGroups: map[int64]struct{}{-100123: {}}}, Store: db},
		Blobs:   blobs, Operator: io.Discard,
		wait: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
	}, db
}

func fixtureUpdate(t *testing.T, updateID, messageID int64, extra string) Update {
	t.Helper()
	// Synthetic fixtures follow official Update/Message/PhotoSize/Document JSON:
	// https://core.telegram.org/bots/api#update and #message.
	var update Update
	data := fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"date":1793650000,"chat":{"id":-100123,"type":"supergroup"},%s}}`, updateID, messageID, extra)
	if err := json.Unmarshal([]byte(data), &update); err != nil {
		t.Fatal(err)
	}
	return update
}

const photoFixture = `"photo":[{"file_id":"same-file","file_unique_id":"same-unique","width":1000,"height":1200,"file_size":18}]`

func TestHTTPAllowlistAlbumsAndIndependentCapture(t *testing.T) {
	ctx := context.Background()
	p, db := testPoller(t, t.TempDir())
	updates := []Update{
		fixtureUpdate(t, 100, 10, `"photo":[{"file_id":"small-variant","file_unique_id":"small","width":100,"height":120,"file_size":3},{"file_id":"same-file","file_unique_id":"same-unique","width":1000,"height":1200,"file_size":18}]`),
	}
	// Three receipts in one album and two photos of a partial receipt are five
	// independent documents, even with identical file IDs and identical bytes.
	for n := int64(0); n < 5; n++ {
		album := "three-receipts"
		if n >= 3 {
			album = "partial-receipt"
		}
		updates = append(updates, fixtureUpdate(t, 101+n, 11+n, `"media_group_id":"`+album+`",`+photoFixture))
	}
	updates = append(updates,
		fixtureUpdate(t, 106, 16, `"document":{"file_id":"same-file","file_unique_id":"same-unique","mime_type":"image/png","file_size":18}`),
		fixtureUpdate(t, 107, 17, `"document":{"file_id":"same-file","file_unique_id":"same-unique","mime_type":"application/pdf","file_size":18}`),
		fixtureUpdate(t, 108, 18, `"text":"https://never-fetch.invalid/invoice.pdf"`),
		fixtureUpdate(t, 109, 19, `"document":{"file_id":"unsupported","file_unique_id":"unsupported","mime_type":"text/plain"}`),
	)
	// The allowlisted numeric ID is insufficient when chat type is private.
	private := fixtureUpdate(t, 110, 20, photoFixture)
	private.Message.Chat.Type = "private"
	outside := fixtureUpdate(t, 111, 21, photoFixture)
	outside.Message.Chat.ID = -999
	channel := fixtureUpdate(t, 112, 22, photoFixture)
	channel.Message.Chat.Type = "channel"
	var edited Update
	if err := json.Unmarshal([]byte(`{"update_id":113,"edited_message":{"message_id":10,"date":1793650000,"chat":{"id":-100123,"type":"supergroup"},"photo":[{"file_id":"edited","file_unique_id":"edited","width":1,"height":1}]}}`), &edited); err != nil {
		t.Fatal(err)
	}
	migrated := fixtureUpdate(t, 114, 23, `"migrate_to_chat_id":-100999`)
	newGroup := fixtureUpdate(t, 115, 24, photoFixture)
	newGroup.Message.Chat.ID = -100999
	updates = append(updates, private, outside, channel, edited, migrated, newGroup)
	getUpdates, getFile, downloads := 0, 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bot123:synthetic/getUpdates":
			getUpdates++
			var request struct {
				Offset  int64    `json:"offset"`
				Timeout int      `json:"timeout"`
				Allowed []string `json:"allowed_updates"`
			}
			if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&request) != nil || request.Timeout != 30 || len(request.Allowed) != 1 || request.Allowed[0] != "message" {
				t.Error("invalid getUpdates request")
			}
			if getUpdates == 1 {
				if request.Offset != 0 {
					t.Error("wrong initial offset")
				}
				json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": updates})
			} else {
				if request.Offset != 116 {
					t.Error("wrong committed offset")
				}
				w.WriteHeader(http.StatusConflict)
				io.WriteString(w, `{"ok":false,"error_code":409,"description":"synthetic conflict"}`)
			}
		case "/bot123:synthetic/getFile":
			getFile++
			var request struct {
				FileID string `json:"file_id"`
			}
			if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&request) != nil || request.FileID != "same-file" {
				t.Error("wrong file selected or outside-group download")
			}
			entries, err := db.TelegramInbox(ctx)
			if err != nil || len(entries) != 8 {
				t.Error("intent not durable before download")
			}
			if offset, err := db.TelegramOffset(ctx); err != nil || offset != 116 {
				t.Error("cursor/inbox not committed together")
			}
			io.WriteString(w, `{"ok":true,"result":{"file_id":"same-file","file_unique_id":"same-unique","file_size":18,"file_path":"photos/file_1.jpg"}}`)
		case "/file/bot123:synthetic/photos/file_1.jpg":
			downloads++
			io.WriteString(w, "synthetic-original")
		default:
			t.Errorf("unexpected HTTP activity: %s", r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer server.Close()
	client := NewClient("123:synthetic")
	client.baseURL = server.URL
	p.API = client
	if err := p.Run(ctx); !errors.Is(err, ErrConflict) {
		t.Fatalf("409 did not stop: %v", err)
	}
	if getUpdates != 2 || getFile != 8 || downloads != 8 {
		t.Fatalf("unexpected calls: poll=%d file=%d download=%d", getUpdates, getFile, downloads)
	}
	sources, err := db.Sources(ctx)
	if err != nil || len(sources) != 8 {
		t.Fatal("wrong source count")
	}
	for n, source := range sources {
		if source.Status != "stored" || source.Key.MessageID != int64(10+n) || source.Key.AttachmentIndex != 0 || source.FileID != "same-file" {
			t.Fatal("source identity or capture lost")
		}
		if n >= 1 && n <= 5 && (source.MediaGroupID == nil || *source.MediaGroupID != *updates[n].Message.MediaGroupID) {
			t.Fatal("album metadata lost")
		}
		if _, err := p.Blobs.VerifiedSource(ctx, source.Key); err != nil {
			t.Fatal(err)
		}
	}
	// Repeated delivery cannot replace provenance or download a second original.
	if err := p.Ingress.Accept(ctx, 116, updates[0]); err != nil {
		t.Fatal(err)
	}
	if err := p.CapturePending(ctx); err != nil {
		t.Fatal(err)
	}
	if getFile != 8 || downloads != 8 {
		t.Fatal("redelivery caused duplicate capture")
	}
	entries, err := db.TelegramInbox(ctx)
	if err != nil || len(entries) != 8 {
		t.Fatal("wrong inbox count")
	}
	for _, entry := range entries {
		if entry.Outcome != "captured" {
			t.Fatal("durable capture not handed off")
		}
	}
}

type stubAPI struct {
	updates  func(context.Context, int64) ([]Update, error)
	original func(context.Context, string, string, *int64) ([]byte, error)
}

func (a stubAPI) Updates(ctx context.Context, offset int64) ([]Update, error) {
	return a.updates(ctx, offset)
}
func (a stubAPI) Original(ctx context.Context, file, unique string, size *int64) ([]byte, error) {
	return a.original(ctx, file, unique, size)
}

func TestPendingDownloadRestartAndRepeatedUpdate(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	p, db := testPoller(t, dir)
	u := fixtureUpdate(t, 100, 10, photoFixture)
	if err := p.Ingress.Accept(ctx, 0, u); err != nil {
		t.Fatal(err)
	}
	downloadCtx, cancel := context.WithCancel(ctx)
	p.API = stubAPI{original: func(context.Context, string, string, *int64) ([]byte, error) { cancel(); return nil, downloadCtx.Err() }}
	if err := p.CapturePending(downloadCtx); !errors.Is(err, context.Canceled) {
		t.Fatal("interrupted download not cancelled")
	}
	db.Close()
	p, db = testPoller(t, dir)
	calls := 0
	p.API = stubAPI{
		original: func(context.Context, string, string, *int64) ([]byte, error) {
			calls++
			return []byte("synthetic-original"), nil
		},
		updates: func(_ context.Context, offset int64) ([]Update, error) {
			if offset != 101 {
				t.Fatal("restart cursor skipped or reset")
			}
			return nil, ErrConflict
		},
	}
	if err := p.Run(ctx); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("pending download not recovered")
	}
	if err := p.Ingress.Accept(ctx, 101, u); err != nil {
		t.Fatal(err)
	}
	if err := p.CapturePending(ctx); err != nil {
		t.Fatal(err)
	}
	entries, err := db.TelegramInbox(ctx)
	if err != nil || len(entries) != 1 || entries[0].Outcome != "captured" || entries[0].FetchAttempts != 2 || calls != 1 {
		t.Fatal("restart/redelivery lost idempotence or retry history")
	}
}

func TestFetchRetryBudgetSurvivesRestartAndDoesNotClaimSaved(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	p, db := testPoller(t, dir)
	if err := p.Ingress.Accept(ctx, 0, fixtureUpdate(t, 100, 10, photoFixture)); err != nil {
		t.Fatal(err)
	}
	calls := 0
	api := stubAPI{original: func(context.Context, string, string, *int64) ([]byte, error) { calls++; return nil, ErrFetch }}
	p.API = api
	if err := p.CapturePending(ctx); err != nil {
		t.Fatal(err)
	}
	db.Close()
	p, db = testPoller(t, dir)
	p.API = api
	if err := p.CapturePending(ctx); err != nil {
		t.Fatal(err)
	}
	entries, err := db.TelegramInbox(ctx)
	if err != nil || len(entries) != 1 || entries[0].Outcome != "fetch_failed" || entries[0].FetchAttempts != 3 || calls != 3 {
		t.Fatal("fetch budget reset on restart")
	}
	source, err := db.Source(ctx, entries[0].SourceID)
	if err != nil || source.Status == "stored" || source.SHA256 != nil {
		t.Fatal("false saved source")
	}
}

func TestDeclaredOversizeDoesNotDownloadAndIsDistinctFromFetchFailure(t *testing.T) {
	ctx := context.Background()
	p, db := testPoller(t, t.TempDir())
	u := fixtureUpdate(t, 100, 10, `"document":{"file_id":"big","file_unique_id":"big","mime_type":"application/pdf","file_size":20000001}`)
	if err := p.Ingress.Accept(ctx, 0, u); err != nil {
		t.Fatal(err)
	}
	p.API = stubAPI{original: func(context.Context, string, string, *int64) ([]byte, error) {
		t.Fatal("oversize download started")
		return nil, nil
	}}
	if err := p.CapturePending(ctx); err != nil {
		t.Fatal(err)
	}
	entries, _ := db.TelegramInbox(ctx)
	if len(entries) != 1 || entries[0].Outcome != "oversize" || entries[0].FetchAttempts != 0 {
		t.Fatal("oversize not distinguished")
	}
	source, _ := db.Source(ctx, entries[0].SourceID)
	if source.Status == "stored" || source.ByteSize != nil {
		t.Fatal("oversize falsely saved")
	}
}

func TestAllowlistChangeBlocksPendingDownload(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	p, db := testPoller(t, dir)
	if err := p.Ingress.Accept(ctx, 0, fixtureUpdate(t, 100, 10, photoFixture)); err != nil {
		t.Fatal(err)
	}
	db.Close()
	p, _ = testPoller(t, dir)
	p.Ingress.Gate = config.Config{AllowedGroups: map[int64]struct{}{-999: {}}}
	p.API = stubAPI{original: func(context.Context, string, string, *int64) ([]byte, error) {
		t.Fatal("removed group downloaded")
		return nil, nil
	}}
	if err := p.CapturePending(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestMalformedSubmissionDoesNotAdvanceCursor(t *testing.T) {
	p, db := testPoller(t, t.TempDir())
	u := fixtureUpdate(t, 100, 10, photoFixture)
	u.Message.Photo[0].FileID = ""
	if err := p.Ingress.Accept(context.Background(), 0, u); !errors.Is(err, ErrProtocol) {
		t.Fatal("malformed input acknowledged")
	}
	if offset, _ := db.TelegramOffset(context.Background()); offset != 0 {
		t.Fatal("malformed input skipped")
	}
}

func TestDocumentsWithOptionalMIMEAndFileSize(t *testing.T) {
	p, db := testPoller(t, t.TempDir())
	ctx := context.Background()
	for n, extra := range []string{
		`"document":{"file_id":"pdf","file_unique_id":"pdf","file_name":"Synthetic.PDF"}`,
		`"document":{"file_id":"image","file_unique_id":"image","mime_type":"application/octet-stream","file_name":"Synthetic.jpeg"}`,
		`"document":{"file_id":"unsupported","file_unique_id":"unsupported","file_name":"Synthetic.txt"}`,
	} {
		offset := int64(0)
		if n > 0 {
			offset = int64(100 + n)
		}
		if err := p.Ingress.Accept(ctx, offset, fixtureUpdate(t, int64(100+n), int64(10+n), extra)); err != nil {
			t.Fatal(err)
		}
	}
	sources, err := db.Sources(ctx)
	if err != nil || len(sources) != 2 || sources[0].MIMEType != nil {
		t.Fatal("optional MIME lost or unsupported file persisted")
	}
	entries, err := db.TelegramInbox(ctx)
	if err != nil || len(entries) != 2 || entries[0].DeclaredSize != nil {
		t.Fatal("optional size not preserved")
	}
}

func TestTelegram409DuringCaptureStopsImmediately(t *testing.T) {
	p, db := testPoller(t, t.TempDir())
	ctx := context.Background()
	if err := p.Ingress.Accept(ctx, 0, fixtureUpdate(t, 100, 10, photoFixture)); err != nil {
		t.Fatal(err)
	}
	calls := 0
	p.API = stubAPI{original: func(context.Context, string, string, *int64) ([]byte, error) { calls++; return nil, ErrConflict }}
	if err := p.Run(ctx); !errors.Is(err, ErrConflict) || calls != 1 {
		t.Fatal("409 created competing retry loop")
	}
	entries, _ := db.TelegramInbox(ctx)
	if entries[0].Outcome == "captured" {
		t.Fatal("409 acknowledged as saved")
	}
}

func TestPollCancellationInterruptsBackoff(t *testing.T) {
	p, _ := testPoller(t, t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	returnedRetry := make(chan struct{})
	done := make(chan error, 1)
	p.wait = nil
	p.API = stubAPI{updates: func(context.Context, int64) ([]Update, error) {
		close(returnedRetry)
		return nil, &apiError{code: 429, retryAfter: 300 * time.Second}
	}}
	go func() { done <- p.Run(ctx) }()
	select {
	case <-returnedRetry:
	case <-time.After(2 * time.Second):
		t.Fatal("poller did not reach rate-limit backoff")
	}
	// Cancel from outside Run, with a five-minute retry pending. An
	// uninterruptible sleep must fail the short shutdown deadline below.
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal("shutdown did not preserve cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("shutdown did not promptly interrupt backoff")
	}
}

func TestRefreshedGetFileIDPreservesSourceProvenance(t *testing.T) {
	// Synthetic PhotoSize -> getFile -> File exchange. The primary contract
	// permits multiple valid file_ids per file, while file_unique_id is stable:
	// https://core.telegram.org/bots/api#sending-files and #file. getFile returns
	// a File without promising to echo its input: #getfile.
	const submittedID = "AgACAgIAAxkBAAIBsyntheticSubmitted"
	const refreshedID = "AgACAgIAAxkBAAIBsyntheticRefreshed"
	const uniqueID = "AQADsyntheticStable"
	ctx := context.Background()
	p, db := testPoller(t, t.TempDir())
	u := fixtureUpdate(t, 100, 10, fmt.Sprintf(`"photo":[{"file_id":%q,"file_unique_id":%q,"width":1000,"height":1200,"file_size":18}]`, submittedID, uniqueID))
	if err := p.Ingress.Accept(ctx, 0, u); err != nil {
		t.Fatal(err)
	}
	downloads := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bot123:synthetic/getFile":
			var request struct {
				FileID string `json:"file_id"`
			}
			if json.NewDecoder(r.Body).Decode(&request) != nil || request.FileID != submittedID {
				t.Error("request replaced immutable source file ID")
			}
			fmt.Fprintf(w, `{"ok":true,"result":{"file_id":%q,"file_unique_id":%q,"file_size":18,"file_path":"photos/file_42.jpg"}}`, refreshedID, uniqueID)
		case "/file/bot123:synthetic/photos/file_42.jpg":
			downloads++
			io.WriteString(w, "synthetic-original")
		default:
			t.Error("unexpected request")
			w.WriteHeader(500)
		}
	}))
	defer server.Close()
	client := NewClient("123:synthetic")
	client.baseURL = server.URL
	p.API = client
	if err := p.CapturePending(ctx); err != nil {
		t.Fatal(err)
	}
	entries, err := db.TelegramInbox(ctx)
	if err != nil || len(entries) != 1 || entries[0].Outcome != "captured" || entries[0].FetchAttempts != 1 || downloads != 1 {
		t.Fatal("refreshed ID was not captured in one attempt")
	}
	source, err := db.Source(ctx, entries[0].SourceID)
	if err != nil || source.FileID != submittedID || source.FileUniqueID != uniqueID || source.Key.MessageID != 10 || source.UpdateID != 100 {
		t.Fatal("getFile refresh rewrote provenance")
	}
	if _, err := p.Blobs.Recover(ctx); err != nil {
		t.Fatal("capture journal no longer matches source provenance", err)
	}
}

func TestPhotoSelectionUsesAreaBeforeSizeAndSizeForTies(t *testing.T) {
	for _, tc := range []struct{ name, photos, wantID, wantUniqueID string }{
		{"small_first", `[{"file_id":"small","file_unique_id":"small-unique","width":100,"height":120,"file_size":25},{"file_id":"large","file_unique_id":"large-unique","width":1000,"height":1200,"file_size":18}]`, "large", "large-unique"},
		{"large_first_small_last", `[{"file_id":"large","file_unique_id":"large-unique","width":1000,"height":1200,"file_size":18},{"file_id":"small","file_unique_id":"small-unique","width":100,"height":120,"file_size":25}]`, "large", "large-unique"},
		{"largest_in_middle", `[{"file_id":"small","file_unique_id":"small-unique","width":100,"height":120,"file_size":25},{"file_id":"large","file_unique_id":"large-unique","width":1000,"height":1200,"file_size":18},{"file_id":"medium","file_unique_id":"medium-unique","width":500,"height":600,"file_size":30}]`, "large", "large-unique"},
		{"equal_area_larger_size_second", `[{"file_id":"smaller-bytes","file_unique_id":"smaller-unique","width":1000,"height":1200,"file_size":12},{"file_id":"larger-bytes","file_unique_id":"larger-unique","width":1200,"height":1000,"file_size":18}]`, "larger-bytes", "larger-unique"},
		{"equal_area_larger_size_first", `[{"file_id":"larger-bytes","file_unique_id":"larger-unique","width":1200,"height":1000,"file_size":18},{"file_id":"smaller-bytes","file_unique_id":"smaller-unique","width":1000,"height":1200,"file_size":12}]`, "larger-bytes", "larger-unique"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, db := testPoller(t, t.TempDir())
			if err := p.Ingress.Accept(context.Background(), 0, fixtureUpdate(t, 100, 10, `"photo":`+tc.photos)); err != nil {
				t.Fatal(err)
			}
			sources, err := db.Sources(context.Background())
			if err != nil || len(sources) != 1 || sources[0].FileID != tc.wantID || sources[0].FileUniqueID != tc.wantUniqueID {
				t.Fatal("wrong variant persisted as immutable source")
			}
			entries, err := db.TelegramInbox(context.Background())
			if err != nil || len(entries) != 1 || entries[0].DeclaredSize == nil || *entries[0].DeclaredSize != 18 {
				t.Fatal("inbox did not retain selected variant size")
			}
		})
	}
}

func TestCaptureWriteFailureStopsWithoutAcknowledgment(t *testing.T) {
	p, db := testPoller(t, t.TempDir())
	u := fixtureUpdate(t, 100, 10, photoFixture)
	if err := p.Ingress.Accept(context.Background(), 0, u); err != nil {
		t.Fatal(err)
	}
	p.API = stubAPI{original: func(context.Context, string, string, *int64) ([]byte, error) { return nil, nil }}
	err := p.CapturePending(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not acknowledged as saved") {
		t.Fatal("capture failure not surfaced")
	}
	entries, _ := db.TelegramInbox(context.Background())
	if entries[0].Outcome == "captured" {
		t.Fatal("capture failure acknowledged")
	}
}
