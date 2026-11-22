package usage

import (
	"bytes"
	"cmp"
	"encoding/json"
)

type chatUsage struct {
	PromptTokens        *int64 `json:"prompt_tokens"`
	CompletionTokens    *int64 `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens *int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

type chatObject struct {
	Choices []struct {
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage       json.RawMessage `json:"usage"`
	ServiceTier string          `json:"service_tier"`
	Error       json.RawMessage `json:"error"`
}

func (t *Tap) chatEvent(data []byte) {
	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		t.setTerminal(Completed, "")
		return
	}
	var c chatObject
	if json.Unmarshal(data, &c) != nil {
		return
	}
	if isObject(c.Error) {
		t.setTerminal(Failed, cmp.Or(objectCode(c.Error), "error"))
		return
	}
	t.chatObject(c)
	if len(c.Choices) > 0 {
		t.sawOutput = true
	}
}

func (t *Tap) chatBody(body []byte) {
	var c chatObject
	if json.Unmarshal(body, &c) != nil {
		return
	}
	if isObject(c.Error) {
		t.setTerminal(Failed, cmp.Or(objectCode(c.Error), "error"))
		return
	}
	t.chatObject(c)
	t.setTerminal(Completed, "")
}

func (t *Tap) chatObject(c chatObject) {
	if isObject(c.Usage) {
		t.usage = c.Usage
	}
	if c.ServiceTier != "" {
		t.tier = SanitizeCode(c.ServiceTier)
	}
	for _, ch := range c.Choices {
		switch ch.FinishReason {
		case "length":
			t.setTerminal(Incomplete, "length")
		case "content_filter":
			t.setTerminal(Failed, "content_filter")
		}
	}
}

func chatTokens(raw json.RawMessage) Tokens {
	var u chatUsage
	if raw == nil || json.Unmarshal(raw, &u) != nil {
		return Tokens{}
	}
	t := Tokens{Input: count(u.PromptTokens), Output: count(u.CompletionTokens)}
	if d := u.PromptTokensDetails; d != nil && count(d.CachedTokens) != nil {
		t.CacheRead = count(d.CachedTokens)
		t.Input = minus(count(u.PromptTokens), t.CacheRead, nil)
	}
	if d := u.CompletionTokensDetails; d != nil {
		t.Reasoning = count(d.ReasoningTokens)
	}
	return t
}
