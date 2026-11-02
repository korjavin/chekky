package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Synthetic envelopes follow https://core.telegram.org/bots/api#making-requests
// and #getfile; no live credentials, real receipts, or Telegram polling.
func TestGetFileHostedLimitsAndMalformedResponses(t *testing.T) {
	for _, tc := range []struct {
		name          string
		status        int
		metadata      string
		body          string
		contentLength string
		want          error
		wantDownloads int
	}{
		{"optional_size", 200, `{"ok":true,"result":{"file_id":"f","file_unique_id":"u","file_path":"documents/file.pdf"}}`, "synthetic", "", nil, 1},
		{"getfile_oversize", 200, `{"ok":true,"result":{"file_id":"f","file_unique_id":"u","file_size":20000001,"file_path":"documents/file.pdf"}}`, "", "", ErrOversize, 0},
		{"api_oversize", 400, `{"ok":false,"error_code":400,"description":"Bad Request: file is too big"}`, "", "", ErrOversize, 0},
		{"body_oversize", 200, `{"ok":true,"result":{"file_id":"f","file_unique_id":"u","file_path":"documents/file.pdf"}}`, strings.Repeat("s", int(MaxFileSize+1)), "", ErrOversize, 1},
		{"length_oversize", 200, `{"ok":true,"result":{"file_id":"f","file_unique_id":"u","file_path":"documents/file.pdf"}}`, "s", "20000001", ErrOversize, 1},
		{"truncated_body", 200, `{"ok":true,"result":{"file_id":"f","file_unique_id":"u","file_size":20,"file_path":"documents/file.pdf"}}`, "short", "20", ErrFetch, 1},
		{"size_mismatch", 200, `{"ok":true,"result":{"file_id":"f","file_unique_id":"u","file_size":20,"file_path":"documents/file.pdf"}}`, "short", "", ErrFetch, 1},
		{"empty_body", 200, `{"ok":true,"result":{"file_id":"f","file_unique_id":"u","file_path":"documents/file.pdf"}}`, "", "", ErrFetch, 1},
		{"wrong_unique_identity", 200, `{"ok":true,"result":{"file_id":"refreshed","file_unique_id":"other","file_path":"documents/file.pdf"}}`, "", "", ErrProtocol, 0},
		{"missing_file_id", 200, `{"ok":true,"result":{"file_unique_id":"u","file_path":"documents/file.pdf"}}`, "", "", ErrProtocol, 0},
		{"path_escape", 200, `{"ok":true,"result":{"file_id":"f","file_unique_id":"u","file_path":"../secret"}}`, "", "", ErrProtocol, 0},
		{"external_path", 200, `{"ok":true,"result":{"file_id":"f","file_unique_id":"u","file_path":"https://external.invalid/receipt"}}`, "", "", ErrProtocol, 0},
		{"encoded_path", 200, `{"ok":true,"result":{"file_id":"f","file_unique_id":"u","file_path":"documents/%2e%2e/secret"}}`, "", "", ErrProtocol, 0},
		{"missing_path", 200, `{"ok":true,"result":{"file_id":"f","file_unique_id":"u"}}`, "", "", ErrProtocol, 0},
		{"null_result", 200, `{"ok":true,"result":null}`, "", "", ErrProtocol, 0},
		{"invalid_json", 200, `{"ok":true,"result":`, "", "", ErrProtocol, 0},
		{"conflict", 409, `{"ok":false,"error_code":409,"description":"private-server-data"}`, "", "", ErrConflict, 0},
		{"authorization", 401, `{"ok":false,"error_code":401,"description":"private-server-data"}`, "", "", ErrAuth, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			downloads := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/getFile") {
					w.WriteHeader(tc.status)
					io.WriteString(w, tc.metadata)
				} else {
					downloads++
					if tc.contentLength != "" {
						w.Header().Set("Content-Length", tc.contentLength)
					}
					io.WriteString(w, tc.body)
				}
			}))
			defer server.Close()
			client := NewClient("123:synthetic-secret")
			client.baseURL = server.URL
			data, err := client.Original(context.Background(), "f", "u", nil)
			if !errors.Is(err, tc.want) || downloads != tc.wantDownloads {
				t.Fatalf("got %v downloads=%d; want %v downloads=%d", err, downloads, tc.want, tc.wantDownloads)
			}
			if tc.want == nil && string(data) != tc.body {
				t.Fatal("transport changed original bytes")
			}
			if err != nil && (strings.Contains(err.Error(), "synthetic-secret") || strings.Contains(err.Error(), "private-server-data") || strings.Contains(err.Error(), server.URL)) {
				t.Fatal("error exposed private response or URL")
			}
		})
	}
}

func TestClientRejectsRedirectsAndRedactsTransportErrors(t *testing.T) {
	outsideCalls := 0
	outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { outsideCalls++; io.WriteString(w, "should not reach") }))
	defer outside.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, outside.URL, http.StatusFound) }))
	client := NewClient("123:synthetic-secret")
	client.baseURL = server.URL
	_, err := client.Updates(context.Background(), 0)
	if err == nil || outsideCalls != 0 {
		t.Fatal("redirect destination contacted")
	}
	server.Close()
	_, err = client.Updates(context.Background(), 0)
	if !errors.Is(err, ErrTransport) || strings.Contains(err.Error(), "synthetic-secret") || strings.Contains(err.Error(), server.URL) {
		t.Fatal("transport error not redacted")
	}
}

func TestTelegram429RetryAfterAnd409InEnvelope(t *testing.T) {
	for _, status := range []int{200, 429} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				io.WriteString(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":7},"description":"private"}`)
			}))
			defer server.Close()
			client := NewClient("123:synthetic")
			client.baseURL = server.URL
			_, err := client.Updates(context.Background(), 0)
			if err == nil || retryDelay(err, 0) != 7*time.Second || fatalAPI(err) {
				t.Fatal("429 contract not honored")
			}
		})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"ok":false,"error_code":409,"description":"private"}`)
	}))
	defer server.Close()
	client := NewClient("123:synthetic")
	client.baseURL = server.URL
	if _, err := client.Updates(context.Background(), 0); !errors.Is(err, ErrConflict) {
		t.Fatal("409 envelope not fatal")
	}
}

func TestHTTPContextCancellation(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		close(started)
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
			t.Error("server request was not cancelled")
		}
	}))
	defer server.Close()
	client := NewClient("123:synthetic")
	client.baseURL = server.URL
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := client.Updates(ctx, 0); done <- err }()
	<-started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal("HTTP cancellation not preserved")
		}
	case <-time.After(time.Second):
		t.Fatal("HTTP request did not stop")
	}
}
