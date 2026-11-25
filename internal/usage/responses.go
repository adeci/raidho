package usage

import (
	"cmp"
	"encoding/json"
	"strings"
)

type responsesUsage struct {
	InputTokens        *int64 `json:"input_tokens"`
	InputTokensDetails *struct {
		CachedTokens            *int64 `json:"cached_tokens"`
		CacheWriteTokens        *int64 `json:"cache_write_tokens"`
		CacheWriteTokensDetails *struct {
			TTL30m *int64 `json:"ttl_30m_tokens"`
			TTL12h *int64 `json:"ttl_12h_tokens"`
		} `json:"cache_write_tokens_details"`
	} `json:"input_tokens_details"`
	OutputTokens        *int64 `json:"output_tokens"`
	OutputTokensDetails *struct {
		ReasoningTokens *int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

type responseObject struct {
	Status            string          `json:"status"`
	Usage             json.RawMessage `json:"usage"`
	ServiceTier       string          `json:"service_tier"`
	Error             json.RawMessage `json:"error"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
}

type responsesItem struct {
	Type      string          `json:"type"`
	Status    string          `json:"status"`
	Content   json.RawMessage `json:"content"`
	Summary   json.RawMessage `json:"summary"`
	Arguments string          `json:"arguments"`
	Input     string          `json:"input"`
}

func (it responsesItem) hasOutput() bool {
	return it.Arguments != "" || it.Input != "" || isNonEmptyArray(it.Content) || isNonEmptyArray(it.Summary)
}

func (t *Tap) responsesEvent(name string, data []byte) {
	var ev struct {
		Type      string         `json:"type"`
		Response  responseObject `json:"response"`
		Item      responsesItem  `json:"item"`
		Text      string         `json:"text"`
		Arguments string         `json:"arguments"`
	}
	if json.Unmarshal(data, &ev) != nil || ev.Type == "" {
		ev.Type = name
	}
	t.responseObject(ev.Response)
	switch ev.Type {
	case "response.completed":
		t.setTerminal(Completed, "")
	case "response.failed":
		t.setTerminal(Failed, cmp.Or(objectCode(ev.Response.Error), "failed"))
	case "response.incomplete":
		t.setTerminal(Incomplete, ev.Response.incompleteReason())
	case "response.cancelled":
		t.setTerminal(Incomplete, "cancelled")
	case "error":
		t.setTerminal(Failed, cmp.Or(streamErrorCode(data), "error"))
	default:
		switch {
		case strings.HasSuffix(ev.Type, ".delta"):
			t.sawOutput = true
		case ev.Type == "response.output_item.added":
			if ev.Item.hasOutput() {
				t.sawOutput = true
			}
		case ev.Type == "response.output_item.done":
			if ev.Item.hasOutput() || (ev.Item.Type == "function_call" && ev.Item.Status == "completed") {
				t.sawOutput = true
			}
		case ev.Type == "response.output_text.done" && ev.Text != "",
			ev.Type == "response.function_call_arguments.done" && ev.Arguments != "":
			t.sawOutput = true
		}
	}
}

func streamErrorCode(data []byte) string {
	var ev struct {
		Code  any             `json:"code"`
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(data, &ev) != nil {
		return ""
	}
	if code := codeOrType(ev.Code, ""); code != "" {
		return code
	}
	return objectCode(ev.Error)
}

func (t *Tap) responsesBody(body []byte) {
	var r responseObject
	if json.Unmarshal(body, &r) != nil {
		return
	}
	t.responseObject(r)
	switch {
	case r.Status == "failed" || isObject(r.Error):
		t.setTerminal(Failed, cmp.Or(objectCode(r.Error), "failed"))
	case r.Status == "incomplete":
		t.setTerminal(Incomplete, r.incompleteReason())
	case r.Status == "cancelled":
		t.setTerminal(Incomplete, "cancelled")
	default:
		t.setTerminal(Completed, "")
	}
}

// Every terminal response carries the usage that is billed, including
// incomplete and failed ones.
func (t *Tap) responseObject(r responseObject) {
	if r.ServiceTier != "" {
		t.tier = SanitizeCode(r.ServiceTier)
	}
	if isObject(r.Usage) {
		t.usage = r.Usage
	}
}

func (r responseObject) incompleteReason() string {
	if r.IncompleteDetails == nil {
		return ""
	}
	return SanitizeCode(r.IncompleteDetails.Reason)
}

func responsesTokens(raw json.RawMessage) Tokens {
	var u responsesUsage
	if raw == nil || json.Unmarshal(raw, &u) != nil {
		return Tokens{}
	}
	t := Tokens{Output: count(u.OutputTokens)}
	if d := u.InputTokensDetails; d != nil {
		t.CacheRead = count(d.CachedTokens)
		var cacheWriteTotal *int64
		if w := d.CacheWriteTokensDetails; w != nil && (count(w.TTL30m) != nil || count(w.TTL12h) != nil) {
			t.CacheWrite, t.CacheWriteLong = count(w.TTL30m), count(w.TTL12h)
			if cw := count(d.CacheWriteTokens); cw != nil {
				cacheWriteTotal = cw
			} else {
				sum := Val(t.CacheWrite) + Val(t.CacheWriteLong)
				cacheWriteTotal = &sum
			}
		} else {
			t.CacheWrite = count(d.CacheWriteTokens)
			cacheWriteTotal = t.CacheWrite
		}
		t.Input = minus(count(u.InputTokens), t.CacheRead, cacheWriteTotal)
	} else {
		t.Input = count(u.InputTokens)
	}
	if d := u.OutputTokensDetails; d != nil {
		t.Reasoning = count(d.ReasoningTokens)
	}
	return t
}
