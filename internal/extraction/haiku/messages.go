package haiku

import (
	"bytes"
	"context"
	"io"
	"net/http"
)

type messagesResponse struct {
	raw       []byte
	status    int
	requestID string
	clipped   bool
	failure   *Failure
}

// Shared private HTTP mechanics only. Operation-specific input, envelope and
// result validation remain separate; historical extraction evidence is unchanged.
func (c *Client) sendMessages(ctx context.Context, body []byte, limit int64) (out messagesResponse) {
	fail := func(code string, retry bool) messagesResponse {
		out.failure = &Failure{Code: code, Retryable: retry}
		return out
	}
	if len(body) > maxRequestBytes {
		return fail("input_request_size", false)
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fail("request", false)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", APIVersion)
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.http.Do(req)
	if err != nil {
		return fail("transport", true)
	}
	defer resp.Body.Close()
	out.status, out.requestID = resp.StatusCode, c.redact(resp.Header.Get("request-id"))
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if int64(len(raw)) > limit {
		out.clipped = true
		raw = raw[:limit]
	}
	out.raw = []byte(c.redact(string(raw)))
	if err != nil {
		return fail("response_read", true)
	}
	if out.clipped {
		return fail("response_limit", false)
	}
	if resp.StatusCode != http.StatusOK {
		return fail(httpCode(resp.StatusCode), resp.StatusCode == 429 || resp.StatusCode == 408 || resp.StatusCode == 409 || resp.StatusCode >= 500)
	}
	return out
}
