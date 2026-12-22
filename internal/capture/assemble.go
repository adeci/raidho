package capture

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
)

const DefaultMaxResponseBytes = 32 << 20

// BodyTap buffers up to maxBytes without ever failing Write, counting total
// wire bytes past the cap. Not safe for concurrent writes.
type BodyTap struct {
	max       int
	buf       []byte
	rawBytes  int64
	truncated bool
}

func NewBodyTap(maxBytes int) *BodyTap {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxResponseBytes
	}
	return &BodyTap{max: maxBytes}
}

func (t *BodyTap) Write(p []byte) (int, error) {
	n := len(p)
	t.rawBytes += int64(n)
	if t.truncated {
		return n, nil
	}
	rem := t.max - len(t.buf)
	if n <= rem {
		t.buf = append(t.buf, p...)
		return n, nil
	}
	if rem > 0 {
		t.buf = append(t.buf, p[:rem]...)
	}
	t.truncated = true
	return n, nil
}

// Bytes clips or clones the buffer so oversized backing arrays are not pinned in the queue.
func (t *BodyTap) Bytes() []byte {
	if len(t.buf) == 0 {
		return nil
	}
	slack := cap(t.buf) - len(t.buf)
	if slack >= 64<<10 && slack > len(t.buf)/4 {
		return slices.Clone(t.buf)
	}
	return slices.Clip(t.buf)
}

func (t *BodyTap) RawBytes() int64 { return t.rawBytes }

func (t *BodyTap) Truncated() bool { return t.truncated }

// AssembleResponse turns raw wire bytes (SSE or JSON) into structured JSON,
// falling back to {"raw": ..., "truncated": ...}.
func AssembleResponse(format string, stream bool, contentType string, status int, raw []byte, truncated bool) json.RawMessage {
	ct := normalizeMediaType(contentType)
	is2xx := status >= 200 && status < 300
	// Codex streams SSE as text/plain.
	isSSE := is2xx && (ct == "text/event-stream" || (stream && ct != "application/json"))

	if !isSSE {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 && json.Valid(trimmed) {
			return json.RawMessage(slices.Clone(trimmed))
		}
		return marshalFallback(raw, truncated)
	}

	events := parseSSE(raw)
	if len(events) == 0 {
		return marshalFallback(raw, truncated)
	}

	switch strings.ToLower(strings.TrimSpace(format)) {
	case "messages", "anthropic":
		return assembleAnthropicSSE(events, raw, truncated)
	case "responses", "codex":
		return assembleResponsesSSE(events, raw, truncated)
	case "chat", "chat_completions", "openai":
		return assembleChatSSE(events, raw, truncated)
	default:
		return marshalFallback(raw, truncated)
	}
}

func normalizeMediaType(ct string) string {
	ct = strings.ToLower(strings.TrimSpace(ct))
	if semi := strings.IndexByte(ct, ';'); semi >= 0 {
		ct = strings.TrimSpace(ct[:semi])
	}
	return ct
}

func marshalFallback(raw []byte, truncated bool) json.RawMessage {
	out, err := marshalNoEscape(map[string]any{
		"raw":       string(raw),
		"truncated": truncated,
	})
	if err != nil {
		return json.RawMessage(`{"raw":"","truncated":false}`)
	}
	return json.RawMessage(out)
}

type sseEvent struct {
	event string
	data  []byte
}

func parseSSE(raw []byte) []sseEvent {
	var events []sseEvent
	var curEvent string
	var curData []byte

	flush := func() {
		if len(curData) > 0 || curEvent != "" {
			events = append(events, sseEvent{
				event: curEvent,
				data:  slices.Clone(curData),
			})
		}
		curEvent = ""
		curData = curData[:0]
	}

	for len(raw) > 0 {
		var line []byte
		if i := bytes.IndexByte(raw, '\n'); i >= 0 {
			line = raw[:i]
			raw = raw[i+1:]
		} else {
			line = raw
			raw = nil
		}
		line = bytes.TrimSuffix(line, []byte("\r"))

		switch {
		case len(line) == 0:
			flush()
		case line[0] == ':':
			// SSE comment (keep-alive).
		case bytes.HasPrefix(line, []byte("event:")):
			if len(curData) > 0 {
				flush()
			}
			curEvent = strings.TrimSpace(string(line[len("event:"):]))
		case bytes.HasPrefix(line, []byte("data:")):
			d := bytes.TrimPrefix(line[len("data:"):], []byte(" "))
			if len(curData) > 0 {
				curData = append(curData, '\n')
			}
			curData = append(curData, d...)
		}
	}
	flush()
	return events
}

func decodeJSONMap(data []byte) (map[string]any, bool) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, false
	}
	return m, true
}

func decodeJSONAny(data []byte) (any, bool) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	var extra any
	if err := dec.Decode(&extra); err == nil {
		return nil, false
	}
	return v, true
}

func jsonInt(v any) (int, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := strconv.Atoi(n.String())
		return i, err == nil
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	default:
		return 0, false
	}
}

func jsonString(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func jsonMap(m map[string]any, key string) map[string]any {
	sub, _ := m[key].(map[string]any)
	return sub
}

type anthropicBlockSlot struct {
	block                map[string]any
	textBuf              strings.Builder
	thinkingBuf          strings.Builder
	sigBuf               strings.Builder
	inputJSONBuf         strings.Builder
	sawInputJSON         bool
	compactionContentBuf strings.Builder
	sawCompactionContent bool
	encryptedContentBuf  strings.Builder
	sawEncryptedContent  bool
	citations            []any
}

func newAnthropicBlockSlot(cb map[string]any) *anthropicBlockSlot {
	slot := &anthropicBlockSlot{
		block: make(map[string]any, len(cb)),
	}
	maps.Copy(slot.block, cb)
	if s, ok := cb["text"].(string); ok && s != "" {
		slot.textBuf.WriteString(s)
	}
	if s, ok := cb["thinking"].(string); ok && s != "" {
		slot.thinkingBuf.WriteString(s)
	}
	if s, ok := cb["signature"].(string); ok && s != "" {
		slot.sigBuf.WriteString(s)
	}
	if jsonString(cb, "type") == "compaction" {
		if s, ok := cb["content"].(string); ok && s != "" {
			slot.compactionContentBuf.WriteString(s)
			slot.sawCompactionContent = true
		}
		if s, ok := cb["encrypted_content"].(string); ok && s != "" {
			slot.encryptedContentBuf.WriteString(s)
			slot.sawEncryptedContent = true
		}
	}
	if cits, ok := cb["citations"].([]any); ok && len(cits) > 0 {
		slot.citations = append([]any(nil), cits...)
	}
	return slot
}

func (s *anthropicBlockSlot) finalize() map[string]any {
	typ := jsonString(s.block, "type")
	if typ == "text" || s.textBuf.Len() > 0 {
		s.block["text"] = s.textBuf.String()
	}
	if typ == "thinking" || s.thinkingBuf.Len() > 0 {
		s.block["thinking"] = s.thinkingBuf.String()
	}
	if s.sigBuf.Len() > 0 {
		s.block["signature"] = s.sigBuf.String()
	}
	if s.sawCompactionContent {
		s.block["content"] = s.compactionContentBuf.String()
	}
	if s.sawEncryptedContent {
		s.block["encrypted_content"] = s.encryptedContentBuf.String()
	}
	if len(s.citations) > 0 {
		s.block["citations"] = s.citations
	}
	if s.sawInputJSON {
		rawInput := s.inputJSONBuf.String()
		trimmed := strings.TrimSpace(rawInput)
		if trimmed != "" {
			if parsed, ok := decodeJSONAny([]byte(trimmed)); ok {
				s.block["input"] = parsed
			} else {
				// Keep raw string when tool JSON is truncated or malformed.
				s.block["input"] = rawInput
			}
		} else if _, hasInput := s.block["input"]; !hasInput {
			s.block["input"] = map[string]any{}
		}
	}
	return s.block
}

func assembleAnthropicSSE(events []sseEvent, raw []byte, truncated bool) json.RawMessage {
	var msg map[string]any
	blocks := make(map[int]*anthropicBlockSlot)
	var streamErr any
	sawContent := false
	sawMsgStart := false
	sawStop := false

	getSlot := func(idx int) *anthropicBlockSlot {
		slot, ok := blocks[idx]
		if !ok {
			slot = newAnthropicBlockSlot(map[string]any{})
			blocks[idx] = slot
		}
		return slot
	}

	for _, ev := range events {
		obj, ok := decodeJSONMap(ev.data)
		if !ok {
			continue
		}
		typ := jsonString(obj, "type")
		if typ == "" {
			typ = ev.event
		}
		switch typ {
		case "message_start":
			if m := jsonMap(obj, "message"); m != nil {
				msg = make(map[string]any, len(m))
				maps.Copy(msg, m)
				sawMsgStart = true
			}
		case "content_block_start":
			idx, _ := jsonInt(obj["index"])
			cb := jsonMap(obj, "content_block")
			if cb == nil {
				cb = map[string]any{}
			}
			blocks[idx] = newAnthropicBlockSlot(cb)
			sawContent = true
		case "content_block_delta":
			idx, _ := jsonInt(obj["index"])
			delta := jsonMap(obj, "delta")
			if delta == nil {
				continue
			}
			slot := getSlot(idx)
			sawContent = true
			switch jsonString(delta, "type") {
			case "text_delta":
				if _, exists := slot.block["type"]; !exists {
					slot.block["type"] = "text"
				}
				slot.textBuf.WriteString(jsonString(delta, "text"))
			case "thinking_delta":
				if _, exists := slot.block["type"]; !exists {
					slot.block["type"] = "thinking"
				}
				slot.thinkingBuf.WriteString(jsonString(delta, "thinking"))
			case "signature_delta":
				slot.sigBuf.WriteString(jsonString(delta, "signature"))
			case "input_json_delta":
				slot.sawInputJSON = true
				slot.inputJSONBuf.WriteString(jsonString(delta, "partial_json"))
			case "citations_delta":
				if cit, exists := delta["citation"]; exists && cit != nil {
					slot.citations = append(slot.citations, cit)
				}
			case "compaction_delta":
				if _, exists := slot.block["type"]; !exists {
					slot.block["type"] = "compaction"
				}
				if s, ok := delta["content"].(string); ok {
					slot.compactionContentBuf.WriteString(s)
					slot.sawCompactionContent = true
				}
				if s, ok := delta["encrypted_content"].(string); ok {
					slot.encryptedContentBuf.WriteString(s)
					slot.sawEncryptedContent = true
				}
			}
		case "content_block_stop":
			idx, _ := jsonInt(obj["index"])
			if slot, exists := blocks[idx]; exists {
				slot.finalize()
			}
		case "message_delta":
			if msg == nil {
				msg = map[string]any{"type": "message", "role": "assistant"}
			}
			if delta := jsonMap(obj, "delta"); delta != nil {
				for k, v := range delta {
					if v != nil {
						msg[k] = v
					} else if _, exists := msg[k]; !exists {
						msg[k] = nil
					}
				}
			}
			if u := jsonMap(obj, "usage"); u != nil {
				existing := jsonMap(msg, "usage")
				if existing == nil {
					existing = make(map[string]any, len(u))
				} else {
					cloned := make(map[string]any, len(existing)+len(u))
					maps.Copy(cloned, existing)
					existing = cloned
				}
				for k, v := range u {
					if v != nil {
						existing[k] = v
					}
				}
				msg["usage"] = existing
			}
			sawContent = true
		case "message_stop":
			sawStop = true
		case "error":
			if errObj, exists := obj["error"]; exists && errObj != nil {
				streamErr = errObj
			} else {
				streamErr = obj
			}
		}
	}

	if !sawMsgStart && !sawContent && !sawStop && streamErr == nil {
		return marshalFallback(raw, truncated)
	}
	if !sawMsgStart && !sawContent && streamErr != nil {
		outObj := map[string]any{
			"type":  "error",
			"error": streamErr,
		}
		if truncated {
			outObj["truncated"] = true
		}
		out, err := marshalNoEscape(outObj)
		if err != nil {
			return marshalFallback(raw, truncated)
		}
		return json.RawMessage(out)
	}

	if msg == nil {
		msg = map[string]any{
			"type": "message",
			"role": "assistant",
		}
	}
	indices := make([]int, 0, len(blocks))
	for idx := range blocks {
		indices = append(indices, idx)
	}
	slices.Sort(indices)
	content := make([]any, 0, len(indices))
	for _, idx := range indices {
		content = append(content, blocks[idx].finalize())
	}
	msg["content"] = content
	if streamErr != nil {
		msg["error"] = streamErr
	}
	if truncated {
		msg["truncated"] = true
	}

	out, err := marshalNoEscape(msg)
	if err != nil {
		return marshalFallback(raw, truncated)
	}
	return json.RawMessage(out)
}

type responsesPartSlot struct {
	part    map[string]any
	done    map[string]any
	textBuf strings.Builder
	hasText bool
	refBuf  strings.Builder
	hasRef  bool
}

func (p *responsesPartSlot) finalize(defaultType string) map[string]any {
	if p.done != nil {
		return p.done
	}
	out := make(map[string]any, len(p.part)+2)
	maps.Copy(out, p.part)
	if _, exists := out["type"]; !exists && defaultType != "" {
		out["type"] = defaultType
	}
	if p.hasText {
		out["text"] = p.textBuf.String()
	}
	if p.hasRef {
		out["refusal"] = p.refBuf.String()
	}
	return out
}

type responsesOutputSlot struct {
	doneItem        map[string]any
	liveItem        map[string]any
	contentParts    map[int]*responsesPartSlot
	summaryParts    map[int]*responsesPartSlot
	funcArgsBuf     strings.Builder
	funcArgsDone    string
	hasFuncArgs     bool
	hasFuncArgsDone bool
	customInBuf     strings.Builder
	customInDone    string
	hasCustomIn     bool
	hasCustomInDone bool
}

func newResponsesOutputSlot() *responsesOutputSlot {
	return &responsesOutputSlot{
		contentParts: make(map[int]*responsesPartSlot),
		summaryParts: make(map[int]*responsesPartSlot),
	}
}

func (s *responsesOutputSlot) contentPart(idx int) *responsesPartSlot {
	p, ok := s.contentParts[idx]
	if !ok {
		p = &responsesPartSlot{part: map[string]any{}}
		s.contentParts[idx] = p
	}
	return p
}

func (s *responsesOutputSlot) summaryPart(idx int) *responsesPartSlot {
	p, ok := s.summaryParts[idx]
	if !ok {
		p = &responsesPartSlot{part: map[string]any{"type": "summary_text"}}
		s.summaryParts[idx] = p
	}
	return p
}

func (s *responsesOutputSlot) finalize() map[string]any {
	if s.doneItem != nil {
		return s.doneItem
	}
	out := make(map[string]any, len(s.liveItem)+2)
	maps.Copy(out, s.liveItem)

	if len(s.contentParts) > 0 {
		idxs := make([]int, 0, len(s.contentParts))
		for i := range s.contentParts {
			idxs = append(idxs, i)
		}
		slices.Sort(idxs)
		parts := make([]any, 0, len(idxs))
		for _, i := range idxs {
			parts = append(parts, s.contentParts[i].finalize("output_text"))
		}
		out["content"] = parts
		if _, exists := out["type"]; !exists {
			out["type"] = "message"
			out["role"] = "assistant"
		}
	}

	if len(s.summaryParts) > 0 {
		idxs := make([]int, 0, len(s.summaryParts))
		for i := range s.summaryParts {
			idxs = append(idxs, i)
		}
		slices.Sort(idxs)
		parts := make([]any, 0, len(idxs))
		for _, i := range idxs {
			parts = append(parts, s.summaryParts[i].finalize("summary_text"))
		}
		out["summary"] = parts
		if _, exists := out["type"]; !exists {
			out["type"] = "reasoning"
		}
	}

	if s.hasFuncArgsDone {
		out["arguments"] = s.funcArgsDone
		if _, exists := out["type"]; !exists {
			out["type"] = "function_call"
		}
	} else if s.hasFuncArgs {
		out["arguments"] = s.funcArgsBuf.String()
		if _, exists := out["type"]; !exists {
			out["type"] = "function_call"
		}
	}

	if s.hasCustomInDone {
		out["input"] = s.customInDone
		if _, exists := out["type"]; !exists {
			out["type"] = "custom_tool_call"
		}
	} else if s.hasCustomIn {
		out["input"] = s.customInBuf.String()
		if _, exists := out["type"]; !exists {
			out["type"] = "custom_tool_call"
		}
	}

	return out
}

func assembleResponsesSSE(events []sseEvent, raw []byte, truncated bool) json.RawMessage {
	var resp map[string]any
	var completedOutput []any
	slots := make(map[int]*responsesOutputSlot)
	nextAutoIdx := 0
	var streamErr any
	sawAny := false

	slotIndex := func(obj map[string]any) int {
		if idx, ok := jsonInt(obj["output_index"]); ok {
			if idx >= nextAutoIdx {
				nextAutoIdx = idx + 1
			}
			return idx
		}
		idx := nextAutoIdx
		nextAutoIdx++
		return idx
	}

	getSlot := func(idx int) *responsesOutputSlot {
		s, ok := slots[idx]
		if !ok {
			s = newResponsesOutputSlot()
			slots[idx] = s
		}
		return s
	}

	mergeResponse := func(r map[string]any) {
		if r == nil {
			return
		}
		if resp == nil {
			resp = make(map[string]any, len(r))
		}
		for k, v := range r {
			if k == "output" {
				if arr, ok := v.([]any); ok && len(arr) > 0 {
					completedOutput = arr
				}
				continue
			}
			resp[k] = v
		}
	}

	for _, ev := range events {
		obj, ok := decodeJSONMap(ev.data)
		if !ok {
			continue
		}
		typ := jsonString(obj, "type")
		if typ == "" {
			typ = ev.event
		}
		switch typ {
		case "response.created", "response.in_progress",
			"response.completed", "response.incomplete",
			"response.failed", "response.cancelled":
			sawAny = true
			mergeResponse(jsonMap(obj, "response"))

		case "response.output_item.added":
			sawAny = true
			idx := slotIndex(obj)
			slot := getSlot(idx)
			if item := jsonMap(obj, "item"); item != nil {
				cp := make(map[string]any, len(item))
				maps.Copy(cp, item)
				slot.liveItem = cp
			}

		case "response.output_item.done":
			sawAny = true
			idx := slotIndex(obj)
			slot := getSlot(idx)
			if item := jsonMap(obj, "item"); item != nil {
				cp := make(map[string]any, len(item))
				maps.Copy(cp, item)
				slot.doneItem = cp
			}

		case "response.content_part.added":
			sawAny = true
			idx, _ := jsonInt(obj["output_index"])
			cidx, _ := jsonInt(obj["content_index"])
			p := getSlot(idx).contentPart(cidx)
			if part := jsonMap(obj, "part"); part != nil {
				cp := make(map[string]any, len(part))
				maps.Copy(cp, part)
				p.part = cp
				if t, ok := part["text"].(string); ok && t != "" {
					p.textBuf.Reset()
					p.textBuf.WriteString(t)
					p.hasText = true
				}
			}

		case "response.content_part.done":
			sawAny = true
			idx, _ := jsonInt(obj["output_index"])
			cidx, _ := jsonInt(obj["content_index"])
			p := getSlot(idx).contentPart(cidx)
			if part := jsonMap(obj, "part"); part != nil {
				cp := make(map[string]any, len(part))
				maps.Copy(cp, part)
				p.done = cp
			}

		case "response.output_text.delta":
			sawAny = true
			idx, _ := jsonInt(obj["output_index"])
			cidx, _ := jsonInt(obj["content_index"])
			p := getSlot(idx).contentPart(cidx)
			if _, exists := p.part["type"]; !exists {
				p.part["type"] = "output_text"
			}
			p.textBuf.WriteString(jsonString(obj, "delta"))
			p.hasText = true

		case "response.output_text.done":
			sawAny = true
			idx, _ := jsonInt(obj["output_index"])
			cidx, _ := jsonInt(obj["content_index"])
			p := getSlot(idx).contentPart(cidx)
			if _, exists := p.part["type"]; !exists {
				p.part["type"] = "output_text"
			}
			if t, ok := obj["text"].(string); ok {
				p.textBuf.Reset()
				p.textBuf.WriteString(t)
				p.hasText = true
			}

		case "response.refusal.delta":
			sawAny = true
			idx, _ := jsonInt(obj["output_index"])
			cidx, _ := jsonInt(obj["content_index"])
			p := getSlot(idx).contentPart(cidx)
			if _, exists := p.part["type"]; !exists {
				p.part["type"] = "refusal"
			}
			p.refBuf.WriteString(jsonString(obj, "delta"))
			p.hasRef = true

		case "response.refusal.done":
			sawAny = true
			idx, _ := jsonInt(obj["output_index"])
			cidx, _ := jsonInt(obj["content_index"])
			p := getSlot(idx).contentPart(cidx)
			if _, exists := p.part["type"]; !exists {
				p.part["type"] = "refusal"
			}
			if r, ok := obj["refusal"].(string); ok {
				p.refBuf.Reset()
				p.refBuf.WriteString(r)
				p.hasRef = true
			}

		case "response.reasoning_summary_part.added":
			sawAny = true
			idx, _ := jsonInt(obj["output_index"])
			sidx, _ := jsonInt(obj["summary_index"])
			p := getSlot(idx).summaryPart(sidx)
			if part := jsonMap(obj, "part"); part != nil {
				cp := make(map[string]any, len(part))
				maps.Copy(cp, part)
				p.part = cp
				if t, ok := part["text"].(string); ok && t != "" {
					p.textBuf.Reset()
					p.textBuf.WriteString(t)
					p.hasText = true
				}
			}

		case "response.reasoning_summary_part.done":
			sawAny = true
			idx, _ := jsonInt(obj["output_index"])
			sidx, _ := jsonInt(obj["summary_index"])
			p := getSlot(idx).summaryPart(sidx)
			if part := jsonMap(obj, "part"); part != nil {
				cp := make(map[string]any, len(part))
				maps.Copy(cp, part)
				p.done = cp
			}

		case "response.reasoning_summary_text.delta":
			sawAny = true
			idx, _ := jsonInt(obj["output_index"])
			sidx, _ := jsonInt(obj["summary_index"])
			p := getSlot(idx).summaryPart(sidx)
			p.textBuf.WriteString(jsonString(obj, "delta"))
			p.hasText = true

		case "response.reasoning_summary_text.done":
			sawAny = true
			idx, _ := jsonInt(obj["output_index"])
			sidx, _ := jsonInt(obj["summary_index"])
			p := getSlot(idx).summaryPart(sidx)
			if t, ok := obj["text"].(string); ok {
				p.textBuf.Reset()
				p.textBuf.WriteString(t)
				p.hasText = true
			}

		case "response.function_call_arguments.delta":
			sawAny = true
			idx, _ := jsonInt(obj["output_index"])
			slot := getSlot(idx)
			slot.funcArgsBuf.WriteString(jsonString(obj, "delta"))
			slot.hasFuncArgs = true

		case "response.function_call_arguments.done":
			sawAny = true
			idx, _ := jsonInt(obj["output_index"])
			slot := getSlot(idx)
			if args, ok := obj["arguments"].(string); ok {
				slot.funcArgsDone = args
				slot.hasFuncArgsDone = true
			}

		case "response.custom_tool_call_input.delta":
			sawAny = true
			idx, _ := jsonInt(obj["output_index"])
			slot := getSlot(idx)
			slot.customInBuf.WriteString(jsonString(obj, "delta"))
			slot.hasCustomIn = true

		case "response.custom_tool_call_input.done":
			sawAny = true
			idx, _ := jsonInt(obj["output_index"])
			slot := getSlot(idx)
			if in, ok := obj["input"].(string); ok {
				slot.customInDone = in
				slot.hasCustomInDone = true
			}

		case "error":
			sawAny = true
			if errObj, exists := obj["error"]; exists && errObj != nil {
				streamErr = errObj
			} else {
				streamErr = obj
			}
		}
	}

	if !sawAny {
		return marshalFallback(raw, truncated)
	}
	if resp == nil && len(slots) == 0 && streamErr != nil {
		outObj := map[string]any{
			"type":  "error",
			"error": streamErr,
		}
		if truncated {
			outObj["truncated"] = true
		}
		out, err := marshalNoEscape(outObj)
		if err != nil {
			return marshalFallback(raw, truncated)
		}
		return json.RawMessage(out)
	}

	if resp == nil {
		resp = map[string]any{
			"object": "response",
		}
	}

	// Prefer accumulated output_item.done / delta slots over response.completed.output
	// (Codex streams frequently emit an empty output array in response.completed).
	if len(slots) > 0 {
		idxs := make([]int, 0, len(slots))
		for idx := range slots {
			idxs = append(idxs, idx)
		}
		slices.Sort(idxs)
		output := make([]any, 0, len(idxs))
		for _, idx := range idxs {
			output = append(output, slots[idx].finalize())
		}
		resp["output"] = output
	} else if len(completedOutput) > 0 {
		resp["output"] = completedOutput
	} else {
		resp["output"] = []any{}
	}

	if streamErr != nil {
		resp["error"] = streamErr
	}
	if truncated {
		resp["truncated"] = true
	}

	out, err := marshalNoEscape(resp)
	if err != nil {
		return marshalFallback(raw, truncated)
	}
	return json.RawMessage(out)
}

type chatToolCallSlot struct {
	id       string
	typ      string
	funcName strings.Builder
	funcArgs strings.Builder
}

type chatChoiceSlot struct {
	role             string
	content          strings.Builder
	sawContent       bool
	refusal          strings.Builder
	sawRefusal       bool
	reasoningContent strings.Builder
	sawReasoningCont bool
	reasoning        strings.Builder
	sawReasoning     bool
	toolCalls        map[int]*chatToolCallSlot
	nextToolIdx      int
	finishReason     any
}

func newChatChoiceSlot() *chatChoiceSlot {
	return &chatChoiceSlot{
		toolCalls: make(map[int]*chatToolCallSlot),
	}
}

func (c *chatChoiceSlot) finalize(idx int) map[string]any {
	role := c.role
	if role == "" {
		role = "assistant"
	}
	msg := map[string]any{
		"role": role,
	}
	if c.sawContent {
		msg["content"] = c.content.String()
	} else if len(c.toolCalls) > 0 {
		msg["content"] = nil
	} else {
		msg["content"] = ""
	}
	if c.sawRefusal {
		msg["refusal"] = c.refusal.String()
	}
	if c.sawReasoningCont {
		msg["reasoning_content"] = c.reasoningContent.String()
	}
	if c.sawReasoning {
		msg["reasoning"] = c.reasoning.String()
	}
	if len(c.toolCalls) > 0 {
		tcIdxs := make([]int, 0, len(c.toolCalls))
		for i := range c.toolCalls {
			tcIdxs = append(tcIdxs, i)
		}
		slices.Sort(tcIdxs)
		tcs := make([]any, 0, len(tcIdxs))
		for _, i := range tcIdxs {
			tc := c.toolCalls[i]
			typ := tc.typ
			if typ == "" {
				typ = "function"
			}
			tcs = append(tcs, map[string]any{
				"id":   tc.id,
				"type": typ,
				"function": map[string]any{
					"name":      tc.funcName.String(),
					"arguments": tc.funcArgs.String(),
				},
			})
		}
		msg["tool_calls"] = tcs
	}

	return map[string]any{
		"index":         idx,
		"message":       msg,
		"finish_reason": c.finishReason,
	}
}

func assembleChatSSE(events []sseEvent, raw []byte, truncated bool) json.RawMessage {
	meta := map[string]any{}
	choices := make(map[int]*chatChoiceSlot)
	var usageObj any
	var streamErr any
	sawAny := false

	getChoice := func(idx int) *chatChoiceSlot {
		c, ok := choices[idx]
		if !ok {
			c = newChatChoiceSlot()
			choices[idx] = c
		}
		return c
	}

	for _, ev := range events {
		trimmed := bytes.TrimSpace(ev.data)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("[DONE]")) {
			continue
		}
		obj, ok := decodeJSONMap(trimmed)
		if !ok {
			continue
		}
		sawAny = true

		if errVal, exists := obj["error"]; exists && errVal != nil {
			streamErr = errVal
		}
		for _, k := range []string{"id", "created", "model", "service_tier", "system_fingerprint", "timings"} {
			if v, exists := obj[k]; exists && v != nil {
				meta[k] = v
			}
		}
		if u, exists := obj["usage"]; exists && u != nil {
			usageObj = u
		}

		rawChoices, _ := obj["choices"].([]any)
		for _, rc := range rawChoices {
			cm, ok := rc.(map[string]any)
			if !ok {
				continue
			}
			idx, _ := jsonInt(cm["index"])
			slot := getChoice(idx)

			if fr, exists := cm["finish_reason"]; exists && fr != nil {
				slot.finishReason = fr
			}

			delta := jsonMap(cm, "delta")
			if delta == nil {
				continue
			}
			if r := jsonString(delta, "role"); r != "" && slot.role == "" {
				slot.role = r
			}
			if s, ok := delta["content"].(string); ok {
				slot.content.WriteString(s)
				slot.sawContent = true
			}
			if s, ok := delta["refusal"].(string); ok {
				slot.refusal.WriteString(s)
				slot.sawRefusal = true
			}
			if s, ok := delta["reasoning_content"].(string); ok {
				slot.reasoningContent.WriteString(s)
				slot.sawReasoningCont = true
			}
			if s, ok := delta["reasoning"].(string); ok {
				slot.reasoning.WriteString(s)
				slot.sawReasoning = true
			}
			if rawTCs, ok := delta["tool_calls"].([]any); ok {
				for _, rtc := range rawTCs {
					tcm, ok := rtc.(map[string]any)
					if !ok {
						continue
					}
					tcIdx, hasIdx := jsonInt(tcm["index"])
					if !hasIdx {
						tcIdx = slot.nextToolIdx
						slot.nextToolIdx++
					} else if tcIdx >= slot.nextToolIdx {
						slot.nextToolIdx = tcIdx + 1
					}
					tc, exists := slot.toolCalls[tcIdx]
					if !exists {
						tc = &chatToolCallSlot{}
						slot.toolCalls[tcIdx] = tc
					}
					if id := jsonString(tcm, "id"); id != "" {
						tc.id = id
					}
					if t := jsonString(tcm, "type"); t != "" {
						tc.typ = t
					}
					if fn := jsonMap(tcm, "function"); fn != nil {
						if name := jsonString(fn, "name"); name != "" {
							tc.funcName.WriteString(name)
						}
						if args := jsonString(fn, "arguments"); args != "" {
							tc.funcArgs.WriteString(args)
						}
					}
				}
			}
		}
	}

	if !sawAny {
		return marshalFallback(raw, truncated)
	}
	if len(choices) == 0 && streamErr != nil && len(meta) == 0 {
		outObj := map[string]any{"error": streamErr}
		if truncated {
			outObj["truncated"] = true
		}
		out, err := marshalNoEscape(outObj)
		if err != nil {
			return marshalFallback(raw, truncated)
		}
		return json.RawMessage(out)
	}

	res := make(map[string]any, len(meta)+4)
	maps.Copy(res, meta)
	res["object"] = "chat.completion"

	choiceIdxs := make([]int, 0, len(choices))
	for idx := range choices {
		choiceIdxs = append(choiceIdxs, idx)
	}
	slices.Sort(choiceIdxs)
	outChoices := make([]any, 0, len(choiceIdxs))
	for _, idx := range choiceIdxs {
		outChoices = append(outChoices, choices[idx].finalize(idx))
	}
	res["choices"] = outChoices

	if usageObj != nil {
		res["usage"] = usageObj
	}
	if streamErr != nil {
		res["error"] = streamErr
	}
	if truncated {
		res["truncated"] = true
	}

	out, err := marshalNoEscape(res)
	if err != nil {
		return marshalFallback(raw, truncated)
	}
	return json.RawMessage(out)
}
