package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"

	"github.com/adeci/raidho/internal/ledger"
	"github.com/adeci/raidho/internal/upstream"
)

const maxProbeBody = 4096

type probeMessage struct {
	ID           string           `json:"id"`
	Type         string           `json:"type"`
	Role         string           `json:"role"`
	Model        string           `json:"model"`
	Content      []probeTextBlock `json:"content"`
	StopReason   string           `json:"stop_reason"`
	StopSequence *string          `json:"stop_sequence"`
	Usage        probeUsage       `json:"usage"`
}

type probeTextBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type probeUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// isGatewayHealthProbe matches Claude Desktop's exact Messages health probe:
// {"model":"...","max_tokens":1,"messages":[{"role":"user","content":"."}]}
// (also accepting content as [{"type":"text","text":"."}]). Keys are matched
// strictly with no extras or duplicates.
func isGatewayHealthProbe(rq *request) bool {
	if rq.route != upstream.RouteMessages || len(rq.body) == 0 || len(rq.body) > maxProbeBody {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(rq.body))
	dec.UseNumber()
	if !matchProbeRoot(dec) {
		return false
	}
	_, err := dec.Token()
	return err == io.EOF
}

func (p *Proxy) answerProbe(w http.ResponseWriter, rq *request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(probeMessage{
		ID:         "msg_raidho_probe_" + rq.id,
		Type:       "message",
		Role:       "assistant",
		Model:      rq.model,
		Content:    []probeTextBlock{{Type: "text", Text: "."}},
		StopReason: "max_tokens",
		Usage:      probeUsage{},
	})
	p.record(rq, ledger.Row{
		RequestID: rq.id, TS: rq.start, KeyID: rq.key.ID, Session: rq.session, Route: rq.route,
		Model: rq.model, Status: http.StatusOK, Outcome: ledger.Probe,
		Duration: p.Now().Sub(rq.start),
	}, 0, "")
}

func matchDelim(dec *json.Decoder, want json.Delim) bool {
	tok, err := dec.Token()
	return err == nil && tok == want
}

func matchProbeRoot(dec *json.Decoder) bool {
	if !matchDelim(dec, '{') {
		return false
	}
	var sawModel, sawMaxTokens, sawMessages bool
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		key, ok := tok.(string)
		if !ok {
			return false
		}
		switch key {
		case "model":
			if sawModel {
				return false
			}
			v, err := dec.Token()
			if s, ok := v.(string); err != nil || !ok || s == "" {
				return false
			}
			sawModel = true
		case "max_tokens":
			if sawMaxTokens {
				return false
			}
			v, err := dec.Token()
			if n, ok := v.(json.Number); err != nil || !ok || n != "1" {
				return false
			}
			sawMaxTokens = true
		case "messages":
			if sawMessages || !matchProbeMessages(dec) {
				return false
			}
			sawMessages = true
		default:
			return false
		}
	}
	return sawModel && sawMaxTokens && sawMessages && matchDelim(dec, '}')
}

func matchProbeMessages(dec *json.Decoder) bool {
	if !matchDelim(dec, '[') || !dec.More() {
		return false
	}
	if !matchProbeMessage(dec) {
		return false
	}
	return !dec.More() && matchDelim(dec, ']')
}

func matchProbeMessage(dec *json.Decoder) bool {
	if !matchDelim(dec, '{') {
		return false
	}
	var sawRole, sawContent bool
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		key, ok := tok.(string)
		if !ok {
			return false
		}
		switch key {
		case "role":
			if sawRole {
				return false
			}
			v, err := dec.Token()
			if s, ok := v.(string); err != nil || !ok || s != "user" {
				return false
			}
			sawRole = true
		case "content":
			if sawContent || !matchProbeContent(dec) {
				return false
			}
			sawContent = true
		default:
			return false
		}
	}
	return sawRole && sawContent && matchDelim(dec, '}')
}

func matchProbeContent(dec *json.Decoder) bool {
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	if s, ok := tok.(string); ok {
		return s == "."
	}
	if tok != json.Delim('[') || !dec.More() {
		return false
	}
	if !matchProbeTextBlock(dec) {
		return false
	}
	return !dec.More() && matchDelim(dec, ']')
}

func matchProbeTextBlock(dec *json.Decoder) bool {
	if !matchDelim(dec, '{') {
		return false
	}
	var sawType, sawText bool
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		key, ok := tok.(string)
		if !ok {
			return false
		}
		switch key {
		case "type":
			if sawType {
				return false
			}
			v, err := dec.Token()
			if s, ok := v.(string); err != nil || !ok || s != "text" {
				return false
			}
			sawType = true
		case "text":
			if sawText {
				return false
			}
			v, err := dec.Token()
			if s, ok := v.(string); err != nil || !ok || s != "." {
				return false
			}
			sawText = true
		default:
			return false
		}
	}
	return sawType && sawText && matchDelim(dec, '}')
}
