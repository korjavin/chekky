package haiku

import (
	"encoding/json"
)

// Synthetic fixtures follow the current Messages and structured-output docs:
// https://platform.claude.com/docs/en/api/http/messages/create
// https://platform.claude.com/docs/en/build-with-claude/structured-outputs
// Unlike historical extraction's extensible envelope, this new operation fails
// closed on unknown keys, including metadata additions, for operator recovery.
func correctionResponseText(raw []byte) (string, *Failure) {
	fail := func(code string, retry bool) (string, *Failure) { return "", &Failure{Code: code, Retryable: retry} }
	m, err := exactObject(raw, []string{"id", "type", "role", "model", "stop_reason", "content", "usage"}, "stop_details", "stop_sequence", "container", "diagnostics")
	if err != nil {
		return fail("response_json", false)
	}
	for k, want := range map[string]string{"type": "message", "role": "assistant"} {
		if got, e := jsonString(m[k]); e != nil || got != want {
			return fail("response_envelope", false)
		}
	}
	for _, k := range []string{"id", "model"} {
		if got, e := jsonString(m[k]); e != nil || got == "" {
			return fail("response_envelope", false)
		}
	}
	stop, err := jsonString(m["stop_reason"])
	if err != nil {
		return fail("response_envelope", false)
	}
	if stop == "refusal" {
		return fail("refusal", false)
	}
	if b := m["stop_details"]; b != nil && !isNull(b) {
		details, e := exactObject(b, []string{"type"}, "category", "explanation")
		if e != nil {
			return fail("response_envelope", false)
		}
		kind, e := jsonString(details["type"])
		if e != nil {
			return fail("response_envelope", false)
		}
		if kind == "refusal" {
			return fail("refusal", false)
		}
		return fail("incomplete_stop", true)
	}
	if stop == "max_tokens" {
		return fail("truncated", true)
	}
	if stop != "end_turn" {
		return fail("incomplete_stop", true)
	}
	for _, k := range []string{"stop_sequence", "container"} {
		if b := m[k]; b != nil && !isNull(b) {
			return fail("response_envelope", false)
		}
	}
	usage, err := exactObject(m["usage"], []string{"input_tokens", "output_tokens"}, "cache_creation_input_tokens", "cache_read_input_tokens", "cache_creation", "output_tokens_details", "service_tier", "inference_geo", "speed", "server_tool_use")
	if err != nil {
		return fail("response_envelope", false)
	}
	for _, k := range []string{"input_tokens", "output_tokens", "cache_creation_input_tokens", "cache_read_input_tokens"} {
		if b := usage[k]; b != nil {
			var n int64
			if isNull(b) || json.Unmarshal(b, &n) != nil || n < 0 {
				return fail("response_envelope", false)
			}
		}
	}
	for _, k := range []string{"service_tier", "inference_geo", "speed"} {
		if b := usage[k]; b != nil {
			if _, e := jsonString(b); e != nil {
				return fail("response_envelope", false)
			}
		}
	}
	for k, names := range map[string][]string{"cache_creation": {"ephemeral_5m_input_tokens", "ephemeral_1h_input_tokens"}, "output_tokens_details": {"thinking_tokens"}, "server_tool_use": {"web_search_requests", "web_fetch_requests"}} {
		if b := usage[k]; b != nil && !isNull(b) {
			counts, e := exactObject(b, nil, names...)
			if e != nil {
				return fail("response_envelope", false)
			}
			for _, v := range counts {
				var n int64
				if isNull(v) || json.Unmarshal(v, &n) != nil || n < 0 || k == "server_tool_use" && n != 0 {
					return fail("response_envelope", false)
				}
			}
		}
	}
	if b := m["diagnostics"]; b != nil && !isNull(b) {
		diag, e := exactObject(b, []string{"cache_miss_reason"})
		if e != nil {
			return fail("response_envelope", false)
		}
		if b = diag["cache_miss_reason"]; !isNull(b) {
			v, e := exactObject(b, []string{"type", "cache_missed_input_tokens"})
			var n int64
			if e != nil {
				return fail("response_envelope", false)
			}
			if _, e = jsonString(v["type"]); e != nil || isNull(v["cache_missed_input_tokens"]) || json.Unmarshal(v["cache_missed_input_tokens"], &n) != nil || n < 0 {
				return fail("response_envelope", false)
			}
		}
	}
	var blocks []json.RawMessage
	if isNull(m["content"]) || json.Unmarshal(m["content"], &blocks) != nil {
		return fail("response_content", false)
	}
	text, texts := "", 0
	for _, b := range blocks {
		block, e := exactObject(b, []string{"type"}, "text", "citations", "thinking", "signature", "data")
		if e != nil {
			return fail("response_content", false)
		}
		kind, e := jsonString(block["type"])
		if e != nil {
			return fail("response_content", false)
		}
		switch kind {
		case "text":
			if _, e = exactObject(b, []string{"type", "text"}, "citations"); e != nil {
				return fail("response_content", false)
			}
			if v := block["citations"]; v != nil && !isNull(v) {
				var citations []json.RawMessage
				if json.Unmarshal(v, &citations) != nil || len(citations) != 0 {
					return fail("response_content", false)
				}
			}
			text, e = jsonString(block["text"])
			if e != nil {
				return fail("response_content", false)
			}
			texts++
		case "thinking":
			if _, e = exactObject(b, []string{"type", "thinking", "signature"}); e != nil {
				return fail("response_content", false)
			}
			for _, k := range []string{"thinking", "signature"} {
				if _, e = jsonString(block[k]); e != nil {
					return fail("response_content", false)
				}
			}
		case "redacted_thinking":
			if _, e = exactObject(b, []string{"type", "data"}); e != nil {
				return fail("response_content", false)
			}
			if _, e = jsonString(block["data"]); e != nil {
				return fail("response_content", false)
			}
		default:
			return fail("response_content", false)
		}
	}
	if texts != 1 {
		return fail("response_content", false)
	}
	return text, nil
}
