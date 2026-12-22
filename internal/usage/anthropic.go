package usage

import (
	"cmp"
	"encoding/json"
)

type anthropicCacheCreation struct {
	Ephemeral5m *int64 `json:"ephemeral_5m_input_tokens"`
	Ephemeral1h *int64 `json:"ephemeral_1h_input_tokens"`
}

type anthropicOutputDetails struct {
	ThinkingTokens *int64 `json:"thinking_tokens"`
}

type anthropicUsage struct {
	InputTokens              *int64                  `json:"input_tokens"`
	CacheCreationInputTokens *int64                  `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     *int64                  `json:"cache_read_input_tokens"`
	CacheCreation            *anthropicCacheCreation `json:"cache_creation"`
	OutputTokens             *int64                  `json:"output_tokens"`
	OutputTokensDetails      *anthropicOutputDetails `json:"output_tokens_details"`
	ServiceTier              string                  `json:"service_tier"`
	Speed                    string                  `json:"speed"`
}

func (t *Tap) anthropicEvent(name string, data []byte) {
	var ev struct {
		Type    string `json:"type"`
		Message struct {
			Usage *anthropicUsage `json:"usage"`
		} `json:"message"`
		ContentBlock struct {
			Type string `json:"type"`
		} `json:"content_block"`
		Delta struct {
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
		Usage *anthropicUsage `json:"usage"`
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(data, &ev) != nil || ev.Type == "" {
		ev.Type = name
	}
	switch ev.Type {
	case "message_start":
		t.applyAnthropicUsage(ev.Message.Usage)
	case "message_delta":
		// message_delta usage is cumulative: overlay non-nil fields so earlier
		// delta fields are preserved across multiple message_delta events.
		t.applyAnthropicUsage(ev.Usage)
		t.anthropicStop(ev.Delta.StopReason)
	case "message_stop":
		t.setTerminal(Completed, "")
	case "error":
		t.setTerminal(Failed, cmp.Or(objectCode(ev.Error), "error"))
	case "content_block_start":
		// A zero-arg tool_use or compaction block may emit no content_block_delta events.
		if ev.ContentBlock.Type == "tool_use" || ev.ContentBlock.Type == "server_tool_use" || ev.ContentBlock.Type == "compaction" {
			t.sawOutput = true
		}
	case "content_block_delta":
		t.sawOutput = true
	}
}

func (t *Tap) anthropicStop(reason string) {
	switch reason {
	case "", "end_turn", "stop_sequence", "tool_use", "pause_turn", "compaction":
	case "max_tokens":
		t.setTerminal(Incomplete, "max_tokens")
	case "refusal":
		t.setTerminal(Failed, "refusal")
	default:
		t.setTerminal(Incomplete, SanitizeCode(reason))
	}
}

func (t *Tap) anthropicBody(body []byte) {
	var msg struct {
		Type       string          `json:"type"`
		Usage      *anthropicUsage `json:"usage"`
		StopReason string          `json:"stop_reason"`
		Error      json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &msg) != nil {
		return
	}
	if msg.Type == "error" || isObject(msg.Error) {
		t.setTerminal(Failed, cmp.Or(objectCode(msg.Error), "error"))
		return
	}
	t.applyAnthropicUsage(msg.Usage)
	t.anthropicStop(msg.StopReason)
	t.setTerminal(Completed, "")
}

func (t *Tap) applyAnthropicUsage(over *anthropicUsage) {
	if over == nil {
		return
	}
	if t.anthro == nil {
		t.anthro = new(anthropicUsage)
	}
	t.anthro.overlay(*over)
}

// overlay lays every reported non-nil field over u. Nothing is summed.
func (u *anthropicUsage) overlay(over anthropicUsage) {
	if over.InputTokens != nil {
		u.InputTokens = over.InputTokens
	}
	if over.CacheReadInputTokens != nil {
		u.CacheReadInputTokens = over.CacheReadInputTokens
	}
	if over.CacheCreation != nil && (over.CacheCreation.Ephemeral5m != nil || over.CacheCreation.Ephemeral1h != nil) {
		u.CacheCreation = over.CacheCreation
	} else if over.CacheCreationInputTokens != nil && u.CacheCreation != nil {
		// Drop a stale cache_creation breakdown when a later update changes
		// cache_creation_input_tokens without resending the breakdown.
		if Val(u.CacheCreation.Ephemeral5m)+Val(u.CacheCreation.Ephemeral1h) != *over.CacheCreationInputTokens {
			u.CacheCreation = nil
		}
	}
	if over.CacheCreationInputTokens != nil {
		u.CacheCreationInputTokens = over.CacheCreationInputTokens
	}
	if over.OutputTokens != nil {
		u.OutputTokens = over.OutputTokens
	}
	if over.OutputTokensDetails != nil && over.OutputTokensDetails.ThinkingTokens != nil {
		u.OutputTokensDetails = over.OutputTokensDetails
	}
	if over.ServiceTier != "" {
		u.ServiceTier = over.ServiceTier
	}
	if over.Speed != "" {
		u.Speed = over.Speed
	}
}

func anthropicTokens(u *anthropicUsage) Tokens {
	if u == nil {
		return Tokens{}
	}
	t := Tokens{
		Input:     count(u.InputTokens),
		CacheRead: count(u.CacheReadInputTokens),
		Output:    count(u.OutputTokens),
	}
	if c := u.CacheCreation; c != nil && (count(c.Ephemeral5m) != nil || count(c.Ephemeral1h) != nil) {
		t.CacheWrite, t.CacheWriteLong = count(c.Ephemeral5m), count(c.Ephemeral1h)
	} else {
		t.CacheWrite = count(u.CacheCreationInputTokens)
	}
	if d := u.OutputTokensDetails; d != nil {
		t.Reasoning = count(d.ThinkingTokens)
	}
	return t
}

func anthropicTier(u *anthropicUsage) string {
	if u == nil {
		return ""
	}
	if u.Speed != "" && u.Speed != "standard" {
		return SanitizeCode(u.Speed)
	}
	return SanitizeCode(u.ServiceTier)
}
