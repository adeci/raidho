package usage

import (
	"bytes"
	"encoding/json"
	"strings"
)

type Dialect int

const (
	Anthropic Dialect = iota
	Responses
	Chat
)

const (
	Completed     = "completed"
	Failed        = "failed"
	Incomplete    = "incomplete"
	Truncated     = "truncated"
	ClientClosed  = "client_closed"
	UpstreamError = "upstream_error"
)

type End int

const (
	EOF End = iota
	UpstreamBroke
	ClientGone
)

type Report struct {
	Tokens    Tokens
	Outcome   string
	ErrorCode string
	// Tier is the service tier or speed the upstream reports.
	Tier      string
	SawOutput bool
}

// Terminal events such as response.completed carry the whole output, so the
// caps leave room for long answers.
const (
	maxEvent = 16 << 20 // per SSE event
	maxBody  = 16 << 20 // per non-stream body
)

// Feed a Tap every byte with Write, then call Report once. The result does
// not depend on how the body was split into writes.
type Tap struct {
	dialect Dialect
	stream  bool

	line         []byte
	data         []byte
	event        string
	lineOverflow bool // the current line exceeded maxEvent
	overflow     bool // the current event (or non-stream body) exceeded its cap
	body         []byte

	sawOutput bool
	sawFinish bool // chat: saw a clean finish_reason ("stop" / "tool_calls")
	terminal  bool
	outcome   string
	code      string
	tier      string

	anthro *anthropicUsage // anthropic: overlaid usage across start and delta events
	usage  json.RawMessage // responses and chat: the last usage object
}

// stream is true for text/event-stream bodies.
func NewTap(d Dialect, stream bool) *Tap {
	return &Tap{dialect: d, stream: stream}
}

// Write never fails.
func (t *Tap) Write(p []byte) (int, error) {
	n := len(p)
	if !t.stream {
		if !t.overflow {
			if len(t.body)+len(p) > maxBody {
				t.overflow, t.body = true, nil
			} else {
				t.body = append(t.body, p...)
			}
		}
		return n, nil
	}
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			t.appendLine(p)
			break
		}
		t.appendLine(p[:i])
		t.endLine()
		p = p[i+1:]
	}
	return n, nil
}

func (t *Tap) SawOutput() bool { return t.sawOutput }

func (t *Tap) appendLine(p []byte) {
	if t.lineOverflow {
		return
	}
	if len(t.line)+len(p) > maxEvent {
		t.lineOverflow, t.overflow = true, true
		t.line = t.line[:0]
		return
	}
	t.line = append(t.line, p...)
}

func (t *Tap) endLine() {
	if t.lineOverflow {
		t.lineOverflow = false
		t.line = t.line[:0]
		return
	}
	line := bytes.TrimSuffix(t.line, []byte("\r"))
	t.line = t.line[:0]
	switch {
	case len(line) == 0:
		t.dispatch()
	case bytes.HasPrefix(line, []byte("event:")):
		t.event = strings.TrimSpace(string(line[len("event:"):]))
	case bytes.HasPrefix(line, []byte("data:")):
		if t.overflow {
			return
		}
		data := bytes.TrimPrefix(line[len("data:"):], []byte(" "))
		if len(t.data)+len(data)+1 > maxEvent {
			t.overflow = true
			t.data = t.data[:0]
			return
		}
		if len(t.data) > 0 {
			t.data = append(t.data, '\n')
		}
		t.data = append(t.data, data...)
	}
}

// An oversized event keeps only its event name, which is enough to classify
// a terminal event.
func (t *Tap) dispatch() {
	data := t.data
	if t.overflow {
		data = nil
	}
	if len(data) > 0 || t.event != "" {
		switch t.dialect {
		case Anthropic:
			t.anthropicEvent(t.event, data)
		case Responses:
			t.responsesEvent(t.event, data)
		case Chat:
			t.chatEvent(data)
		}
	}
	t.data, t.event, t.overflow = t.data[:0], "", false
}

func (t *Tap) setTerminal(outcome, code string) {
	if !t.terminal {
		t.terminal, t.outcome, t.code = true, outcome, code
	}
}

// A body without a terminal event ended as the transfer did: truncated at
// EOF, upstream_error or client_closed.
func (t *Tap) Report(end End) Report {
	if t.stream && end == EOF {
		// Tolerate a last event that is not followed by a blank line.
		if len(t.line) > 0 || t.lineOverflow {
			t.endLine()
		}
		if len(t.data) > 0 || t.event != "" {
			t.dispatch()
		}
	}
	if !t.stream && end == EOF && !t.overflow {
		t.parseBody()
	}
	r := Report{Tier: t.tier, SawOutput: t.sawOutput}
	switch {
	case t.terminal:
		r.Outcome, r.ErrorCode = t.outcome, t.code
	case end == UpstreamBroke:
		r.Outcome = UpstreamError
	case end == ClientGone:
		r.Outcome = ClientClosed
	case t.stream && t.sawFinish:
		r.Outcome = Completed
	case t.stream:
		r.Outcome = Truncated
	default:
		r.Outcome = Completed
	}
	switch t.dialect {
	case Anthropic:
		r.Tokens, r.Tier = anthropicTokens(t.anthro), anthropicTier(t.anthro)
	case Responses:
		r.Tokens = responsesTokens(t.usage)
	case Chat:
		r.Tokens = chatTokens(t.usage)
	}
	return r
}

func (t *Tap) parseBody() {
	switch t.dialect {
	case Anthropic:
		t.anthropicBody(t.body)
	case Responses:
		t.responsesBody(t.body)
	case Chat:
		t.chatBody(t.body)
	}
}

func isObject(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && raw[0] == '{'
}

func isNonEmptyArray(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) < 2 || raw[0] != '[' || raw[len(raw)-1] != ']' {
		return false
	}
	return len(bytes.TrimSpace(raw[1:len(raw)-1])) > 0
}
