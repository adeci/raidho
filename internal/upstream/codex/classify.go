package codex

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/usage"
)

const (
	unsupportedModelCooldown = time.Hour
	usageLimitFallback       = 30 * time.Minute
	// unsupportedModel arrives in a FastAPI-style {"detail": ...} body.
	unsupportedModel = "model is not supported when using Codex with a ChatGPT account"
)

// Classify follows the error handling in codex-rs/codex-api/src/api_bridge.rs.
func (*Codex) Classify(status int, h http.Header, body []byte, now time.Time) upstream.Outcome {
	e := parseError(body)
	switch {
	case usage.IsOverloadCode(e.code) || usage.IsOverloadCode(e.typ):
		return upstream.Outcome{Action: upstream.Overloaded}
	case strings.Contains(e.detail, unsupportedModel):
		return upstream.Outcome{Action: upstream.CoolModel, Until: now.Add(unsupportedModelCooldown)}
	case status == http.StatusForbidden && e.code == "misalignment_policy_violation":
		return upstream.Outcome{Action: upstream.Return}
	case status == http.StatusForbidden && bytes.Contains(body, []byte("Cloudflare")):
		// Cloudflare refused the egress; the credential is not at fault.
		return upstream.Outcome{Action: upstream.Transient}
	case status == http.StatusTooManyRequests && (e.is("usage_limit_reached") || e.is("usage_not_included")):
		return usageLimit(e, h, now)
	}
	return upstream.Classify(status, h, body, now)
}

func usageLimit(e apiError, h http.Header, now time.Time) upstream.Outcome {
	var until time.Time
	if e.resetsAt > 0 {
		until = time.Unix(int64(e.resetsAt), 0).UTC()
	}
	if after, ok := upstream.RetryAfter(h, now); ok && after.After(until) {
		until = after
	}
	if !until.After(now) {
		until = now.Add(usageLimitFallback)
	}
	action := upstream.CoolAccount
	if limit := limitID(h.Get("X-Codex-Active-Limit")); limit != "" && limit != sharedLimit {
		action = upstream.CoolModel
	}
	return upstream.Outcome{Action: action, Until: until}
}

type apiError struct {
	typ, code, detail string
	resetsAt          float64
}

func (e apiError) is(name string) bool { return e.typ == name || e.code == name }

func parseError(body []byte) apiError {
	var v map[string]any
	_ = json.Unmarshal(body, &v)
	obj, _ := v["error"].(map[string]any)
	var e apiError
	e.typ, _ = obj["type"].(string)
	e.code, _ = obj["code"].(string)
	e.resetsAt, _ = obj["resets_at"].(float64)
	e.detail, _ = v["detail"].(string)
	return e
}

// limitID turns a family name as headers spell it, e.g. codex-other, into
// the backend's limit id, codex_other.
func limitID(name string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), "-", "_")
}
