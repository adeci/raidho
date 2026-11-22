package usage

import (
	"bytes"
	"cmp"
	"encoding/json"
)

type anthropicUsage struct {
	InputTokens              *int64 `json:"input_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
	CacheCreation            *struct {
		Ephemeral5m *int64 `json:"ephemeral_5m_input_tokens"`
		Ephemeral1h *int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
	OutputTokens        *int64 `json:"output_tokens"`
	OutputTokensDetails *struct {
		ThinkingTokens *int64 `json:"thinking_tokens"`
	} `json:"output_tokens_details"`
	ServiceTier string `json:"service_tier"`
	Speed       string `json:"speed"`
}

func (t *Tap) anthropicEvent(name string, data []byte) {
	var ev struct {
		Type    string `json:"type"`
		Message struct {
			Usage json.RawMessage `json:"usage"`
		} `json:"message"`
		Delta struct {
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
		Usage json.RawMessage `json:"usage"`
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(data, &ev) != nil || ev.Type == "" {
		ev.Type = name
	}
	switch ev.Type {
	case "message_start":
		if isObject(ev.Message.Usage) {
			t.start = ev.Message.Usage
		}
	case "message_delta":
		// message_delta usage is cumulative: the last one wins.
		if isObject(ev.Usage) {
			t.delta = ev.Usage
		}
		t.anthropicStop(ev.Delta.StopReason)
	case "message_stop":
		t.setTerminal(Completed, "")
	case "error":
		t.setTerminal(Failed, cmp.Or(objectCode(ev.Error), "error"))
	case "content_block_delta":
		t.sawOutput = true
	}
}

func (t *Tap) anthropicStop(reason string) {
	switch reason {
	case "", "end_turn", "stop_sequence", "tool_use", "pause_turn":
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
		Usage      json.RawMessage `json:"usage"`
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
	if isObject(msg.Usage) {
		t.start = msg.Usage
	}
	t.anthropicStop(msg.StopReason)
	t.setTerminal(Completed, "")
}

// overlay lays every field the last message_delta reports over the
// message_start usage. Nothing is summed.
func overlay(start, delta json.RawMessage) json.RawMessage {
	if delta == nil {
		return start
	}
	fields := map[string]json.RawMessage{}
	if start != nil && json.Unmarshal(start, &fields) != nil {
		fields = map[string]json.RawMessage{}
	}
	var over map[string]json.RawMessage
	if json.Unmarshal(delta, &over) != nil {
		return start
	}
	for k, v := range over {
		if !bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			fields[k] = v
		}
	}
	merged, err := json.Marshal(fields)
	if err != nil {
		return start
	}
	return merged
}

func anthropicTokens(raw json.RawMessage) Tokens {
	var u anthropicUsage
	if raw == nil || json.Unmarshal(raw, &u) != nil {
		return Tokens{}
	}
	t := Tokens{
		Input:     count(u.InputTokens),
		CacheRead: count(u.CacheReadInputTokens),
		Output:    count(u.OutputTokens),
	}
	if c := u.CacheCreation; c != nil && (c.Ephemeral5m != nil || c.Ephemeral1h != nil) {
		t.CacheWrite, t.CacheWriteLong = count(c.Ephemeral5m), count(c.Ephemeral1h)
	} else {
		t.CacheWrite = count(u.CacheCreationInputTokens)
	}
	if d := u.OutputTokensDetails; d != nil {
		t.Reasoning = count(d.ThinkingTokens)
	}
	return t
}

func anthropicTier(raw json.RawMessage) string {
	var u anthropicUsage
	if raw == nil || json.Unmarshal(raw, &u) != nil {
		return ""
	}
	if u.Speed != "" && u.Speed != "standard" {
		return SanitizeCode(u.Speed)
	}
	return SanitizeCode(u.ServiceTier)
}
