package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/adeci/raidho/internal/upstream"
)

// Prepare keeps the client's originator and User-Agent.
func (c *Codex) Prepare(ctx context.Context, r *upstream.Request, acct *upstream.Account) (*http.Request, error) {
	if r.Path != "/v1/responses" {
		return nil, fmt.Errorf("codex serves /v1/responses, not %s", r.Path)
	}
	body, err := upstream.EditJSON(r.Body, func(fields map[string]json.RawMessage) error {
		// The backend requires store:false and rejects max_output_tokens.
		fields["store"] = json.RawMessage("false")
		delete(fields, "max_output_tokens")
		return defaultAdditionalToolsStrict(fields)
	})
	if err != nil {
		return nil, err
	}
	target := c.apiURL + "/codex/responses"
	if r.Query != "" {
		target += "?" + r.Query
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header = r.Header.Clone()
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	setAccount(req.Header, acct)
	return req, nil
}

// defaultAdditionalToolsStrict sets strict:false on function tools declared
// inside input[*].type=="additional_tools" when strict is omitted; the Codex
// backend treats an omitted strict key there as strict:true.
func defaultAdditionalToolsStrict(fields map[string]json.RawMessage) error {
	rawInput, ok := fields["input"]
	if !ok {
		return nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(rawInput, &items); err != nil {
		return nil
	}
	inputChanged := false
	for i, rawItem := range items {
		var item map[string]json.RawMessage
		if err := json.Unmarshal(rawItem, &item); err != nil {
			continue
		}
		var itemType string
		if err := json.Unmarshal(item["type"], &itemType); err != nil || itemType != "additional_tools" {
			continue
		}
		var tools []json.RawMessage
		if err := json.Unmarshal(item["tools"], &tools); err != nil {
			continue
		}
		toolsChanged := false
		for j, rawTool := range tools {
			var tool map[string]json.RawMessage
			if err := json.Unmarshal(rawTool, &tool); err != nil {
				continue
			}
			var toolType string
			if err := json.Unmarshal(tool["type"], &toolType); err != nil || toolType != "function" {
				continue
			}
			if _, hasStrict := tool["strict"]; hasStrict {
				continue
			}
			tool["strict"] = json.RawMessage("false")
			enc, err := marshalNoEscape(tool)
			if err != nil {
				return err
			}
			tools[j] = enc
			toolsChanged = true
		}
		if !toolsChanged {
			continue
		}
		encTools, err := marshalNoEscape(tools)
		if err != nil {
			return err
		}
		item["tools"] = encTools
		encItem, err := marshalNoEscape(item)
		if err != nil {
			return err
		}
		items[i] = encItem
		inputChanged = true
	}
	if !inputChanged {
		return nil
	}
	encInput, err := marshalNoEscape(items)
	if err != nil {
		return err
	}
	fields["input"] = encInput
	return nil
}

func marshalNoEscape(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
