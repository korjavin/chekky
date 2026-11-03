package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/korjavin/chekky/internal/contracts"
)

// Hosted Bot API contract: https://core.telegram.org/bots/api#getfile.
// Use a conservative decimal 20 MB ceiling for transport and in-memory reads.
const MaxFileSize int64 = 20_000_000

var (
	ErrConflict  = errors.New("Telegram 409: stop polling; check for another poller or webhook")
	ErrOversize  = errors.New("Telegram original exceeds hosted download limit; not saved")
	ErrFetch     = errors.New("Telegram original fetch failed; not saved")
	ErrProtocol  = errors.New("Telegram returned an invalid response")
	ErrTransport = errors.New("Telegram transport failed")
	ErrAuth      = errors.New("Telegram authorization failed")
)

type Chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

type Attachment struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id"`
	FileSize     *int64 `json:"file_size"`
	Width        int64  `json:"width"`
	Height       int64  `json:"height"`
	MIMEType     string `json:"mime_type"`
	FileName     string `json:"file_name"`
}

type Message struct {
	From           *contracts.UserSnapshot  `json:"from"`
	SenderChat     *contracts.ChatSnapshot  `json:"sender_chat"`
	ForwardOrigin  *contracts.ForwardOrigin `json:"forward_origin"`
	MessageID      int64                    `json:"message_id"`
	Date           int64                    `json:"date"`
	Chat           Chat                     `json:"chat"`
	MediaGroupID   *string                  `json:"media_group_id"`
	Photo          []Attachment             `json:"photo"`
	Document       *Attachment              `json:"document"`
	Text           string                   `json:"text"`
	ReplyToMessage *ReplyMessage            `json:"reply_to_message"`
	// Service messages are distinct from authored non-text messages.
	Service bool `json:"-"`
}

// Telegram explicitly omits recursively nested reply_to_message. Decode only
// the immediate quoted message; never infer a receipt from a reply chain.
type ReplyMessage struct {
	MessageID  int64                   `json:"message_id"`
	Date       int64                   `json:"date"`
	Chat       Chat                    `json:"chat"`
	From       *contracts.UserSnapshot `json:"from"`
	SenderChat *contracts.ChatSnapshot `json:"sender_chat"`
	Text       string                  `json:"text"`
}

func (m *Message) UnmarshalJSON(data []byte) error {
	type plainMessage Message
	var decoded plainMessage
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*m = Message(decoded)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	// Official Message service fields, https://core.telegram.org/bots/api#message.
	for _, name := range strings.Fields(`new_chat_members left_chat_member new_chat_title new_chat_photo delete_chat_photo group_chat_created supergroup_chat_created channel_chat_created message_auto_delete_timer_changed migrate_to_chat_id migrate_from_chat_id pinned_message invoice successful_payment refunded_payment users_shared chat_shared connected_website write_access_allowed passport_data proximity_alert_triggered boost_added chat_background_set checklist_tasks_done checklist_tasks_added direct_message_price_changed forum_topic_created forum_topic_edited forum_topic_closed forum_topic_reopened general_forum_topic_hidden general_forum_topic_unhidden giveaway_created giveaway giveaway_winners giveaway_completed video_chat_scheduled video_chat_started video_chat_ended video_chat_participants_invited web_app_data paid_message_price_changed suggested_post_approved suggested_post_approval_failed suggested_post_declined suggested_post_paid suggested_post_refunded`) {
		if _, ok := fields[name]; ok {
			m.Service = true
			break
		}
	}
	return nil
}

type Update struct {
	UpdateID int64    `json:"update_id"`
	Message  *Message `json:"message"`
}

type File struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id"`
	FileSize     *int64 `json:"file_size"`
	FilePath     string `json:"file_path"`
}

type apiError struct {
	code       int
	retryAfter time.Duration
}

func (e *apiError) Error() string { return "Telegram API request failed" }

type Client struct {
	token   string
	baseURL string
	http    *http.Client
}

func NewClient(token string) *Client {
	return &Client{token: token, baseURL: "https://api.telegram.org", http: &http.Client{
		Timeout: 60 * time.Second,
		// Never forward a credential-bearing path to a redirect destination.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func responseError(status int) error {
	switch status {
	case 409:
		return ErrConflict
	case 401, 403:
		return ErrAuth
	default:
		return &apiError{code: status}
	}
}

func (c *Client) call(ctx context.Context, method string, request, result any) error {
	body, err := json.Marshal(request)
	if err != nil {
		return ErrProtocol
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/bot"+c.token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return ErrTransport
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrTransport // url.Error may contain the token: never wrap it.
	}
	defer resp.Body.Close()
	if resp.StatusCode == 409 || resp.StatusCode == 401 || resp.StatusCode == 403 {
		return responseError(resp.StatusCode)
	}
	var envelope struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8_000_001))
	if err != nil || len(data) > 8_000_000 || json.Unmarshal(data, &envelope) != nil {
		if resp.StatusCode != http.StatusOK {
			return responseError(resp.StatusCode)
		}
		return ErrProtocol
	}
	if !envelope.OK {
		if method == "getFile" && envelope.ErrorCode == 400 && envelope.Description == "Bad Request: file is too big" {
			return ErrOversize
		}
		err := responseError(envelope.ErrorCode)
		if api, ok := err.(*apiError); ok && envelope.Parameters.RetryAfter > 0 {
			api.retryAfter = time.Duration(min(envelope.Parameters.RetryAfter, 300)) * time.Second
		}
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return responseError(resp.StatusCode)
	}
	if len(envelope.Result) == 0 || bytes.Equal(envelope.Result, []byte("null")) || json.Unmarshal(envelope.Result, result) != nil {
		return ErrProtocol
	}
	return nil
}

func (c *Client) Updates(ctx context.Context, offset int64) ([]Update, error) {
	var updates []Update
	err := c.call(ctx, "getUpdates", struct {
		Offset         int64    `json:"offset"`
		Limit          int      `json:"limit"`
		Timeout        int      `json:"timeout"`
		AllowedUpdates []string `json:"allowed_updates"`
	}{offset, 100, 30, []string{"message"}}, &updates)
	return updates, err
}

// BotUserID obtains identity from the authenticated runtime, never a username.
func (c *Client) BotUserID(ctx context.Context) (int64, error) {
	var me contracts.UserSnapshot
	if err := c.call(ctx, "getMe", struct{}{}, &me); err != nil {
		return 0, err
	}
	if me.ID == nil || *me.ID <= 0 || !me.IsBot {
		return 0, ErrProtocol
	}
	return *me.ID, nil
}

func (c *Client) Original(ctx context.Context, fileID, uniqueID string, declaredSize *int64) ([]byte, error) {
	if declaredSize != nil && *declaredSize > MaxFileSize {
		return nil, ErrOversize
	}
	var file File
	err := c.call(ctx, "getFile", struct {
		FileID string `json:"file_id"`
	}{fileID}, &file)
	if err != nil {
		return nil, err
	}
	if file.FileSize != nil && *file.FileSize > MaxFileSize {
		return nil, ErrOversize
	}
	// A file can have several valid file_ids, even for the same bot. getFile
	// returns a File, not a promised echo of the requested ID; file_unique_id
	// supplies stable identity. Keep the original source's file_id immutable.
	// https://core.telegram.org/bots/api#sending-files and #file.
	if file.FileID == "" || file.FileUniqueID != uniqueID || !validFilePath(file.FilePath) || (file.FileSize != nil && *file.FileSize <= 0) {
		return nil, ErrProtocol
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/file/bot"+c.token+"/"+file.FilePath, nil)
	if err != nil {
		return nil, ErrTransport
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrTransport
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, responseError(resp.StatusCode)
	}
	if resp.ContentLength > MaxFileSize {
		return nil, ErrOversize
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxFileSize+1))
	if int64(len(data)) > MaxFileSize {
		return nil, ErrOversize
	}
	if err != nil || len(data) == 0 {
		return nil, ErrFetch
	}
	for _, size := range []*int64{declaredSize, file.FileSize} {
		if size != nil && *size != int64(len(data)) {
			return nil, ErrFetch
		}
	}
	return data, nil
}

func validFilePath(path string) bool {
	if path == "" || strings.HasPrefix(path, "/") {
		return false
	}
	parsed, err := url.Parse(path)
	if err != nil || parsed.IsAbs() || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
		for _, ch := range part {
			if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '_' || ch == '-' || ch == '.') {
				return false
			}
		}
	}
	return true
}

func fatalAPI(err error) bool {
	if errors.Is(err, ErrConflict) || errors.Is(err, ErrAuth) {
		return true
	}
	var api *apiError
	return errors.As(err, &api) && api.code >= 400 && api.code < 500 && api.code != 429
}

func retryDelay(err error, attempt int) time.Duration {
	var api *apiError
	if errors.As(err, &api) && api.retryAfter > 0 {
		return api.retryAfter
	}
	return time.Second * time.Duration(1<<min(attempt, 5))
}
