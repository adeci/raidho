package proxy

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/keys"
	"github.com/adeci/raidho/internal/upstream"
)

type request struct {
	id          string
	route       upstream.Route
	path        string
	query       string
	key         keys.Key
	client      string
	start       time.Time
	header      http.Header // forwardable client headers
	body        []byte
	model       string
	stream      bool
	session     string
	scrubHits   int
	scrubRules  map[string]int
	scrubAction string
}

func (r *request) upstreamRequest(model string) *upstream.Request {
	return &upstream.Request{
		Route: r.route, Path: r.path, Query: r.query, Header: r.header, Body: r.body,
		Model: model, Stream: r.stream,
	}
}

const maxSession = 200

func (r *request) parseBody(h http.Header) error {
	var b struct {
		Model          string          `json:"model"`
		Stream         bool            `json:"stream"`
		PromptCacheKey string          `json:"prompt_cache_key"`
		Metadata       json.RawMessage `json:"metadata"`
	}
	if err := json.Unmarshal(r.body, &b); err != nil {
		return errors.New("request body must be a JSON object with the route's fields")
	}
	r.model, r.stream = b.Model, b.Stream
	for _, s := range []string{
		h.Get("X-Claude-Code-Session-Id"),
		metadataSession(b.Metadata),
		b.PromptCacheKey,
		h.Get("Session-Id"),
		h.Get("Session_id"),
	} {
		if s = strings.TrimSpace(s); s != "" {
			r.session = truncateRunes(s, maxSession)
			break
		}
	}
	return nil
}

// metadataSession best-effort extracts a session ID from metadata.user_id when
// metadata is a JSON object with a string user_id. Non-object metadata or
// non-string user_id values are ignored so valid requests are never rejected.
func metadataSession(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var m struct {
		UserID json.RawMessage `json:"user_id"`
	}
	if json.Unmarshal(raw, &m) != nil || len(m.UserID) == 0 {
		return ""
	}
	var userID string
	if json.Unmarshal(m.UserID, &userID) != nil {
		return ""
	}
	return userIDSession(userID)
}

// metadata.user_id is a JSON object with session_id, or in older Claude Code
// versions "user_..._account_..._session_<id>".
func userIDSession(userID string) string {
	var v struct {
		SessionID string `json:"session_id"`
	}
	if json.Unmarshal([]byte(userID), &v) == nil {
		return v.SessionID
	}
	_, session, _ := strings.Cut(userID, "_session_")
	return session
}

func clientName(ua string) string {
	name, _, _ := strings.Cut(strings.TrimSpace(ua), " ")
	return truncateRunes(name, 64)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i]
		}
		n++
	}
	return s
}
