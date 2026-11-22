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
	id      string
	route   upstream.Route
	path    string
	query   string
	key     keys.Key
	client  string
	start   time.Time
	header  http.Header // forwardable client headers
	body    []byte
	model   string
	stream  bool
	session string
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
		Model          string `json:"model"`
		Stream         bool   `json:"stream"`
		PromptCacheKey string `json:"prompt_cache_key"`
		Metadata       struct {
			UserID string `json:"user_id"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(r.body, &b); err != nil {
		return errors.New("request body must be a JSON object with the route's fields")
	}
	r.model, r.stream = b.Model, b.Stream
	for _, s := range []string{
		h.Get("X-Claude-Code-Session-Id"),
		userIDSession(b.Metadata.UserID),
		b.PromptCacheKey,
		h.Get("Session-Id"),
	} {
		if s = strings.TrimSpace(s); s != "" {
			r.session = s[:min(len(s), maxSession)]
			break
		}
	}
	return nil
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
	return name[:min(len(name), 64)]
}
