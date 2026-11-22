package claude

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

// Two pages in the shape GET /v1/models returns, with entries from a live
// fetch with an OAuth token.
var modelPages = map[string]string{
	"": `{"data":[
		{"type":"model","id":"claude-opus-5-5","display_name":"Claude Opus 5.5","created_at":"2026-09-21T00:00:00Z","line":"opus","lifecycle":"active","max_input_tokens":1000000,"max_tokens":128000,"capabilities":{"batch":{"supported":true},"image_input":{"supported":true},"thinking":{"supported":true,"types":{"adaptive":{"supported":true}}}}},
		{"type":"model","id":"claude-haiku-5-5","display_name":"Claude Haiku 5.5","created_at":"2026-09-21T00:00:00Z","line":"haiku","max_input_tokens":1000000,"max_tokens":128000}
	],"has_more":true,"first_id":"claude-opus-5-5","last_id":"claude-haiku-5-5"}`,
	"claude-haiku-5-5": `{"data":[
		{"type":"model","id":"claude-sonnet-4-5-20250929","display_name":"Claude Sonnet 4.5","max_input_tokens":200000,"max_tokens":64000},
		{"type":"model","id":"claude-mystery","display_name":"Claude Mystery","max_input_tokens":null,"max_tokens":null,"capabilities":{"image_input":{"supported":false}}},
		{"type":"model","id":"","display_name":"nameless"}
	],"has_more":false,"first_id":"claude-sonnet-4-5-20250929","last_id":"claude-mystery"}`,
}

func TestModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" || r.URL.Query().Get("limit") != "1000" {
			t.Errorf("request %s %s", r.Method, r.URL)
		}
		for k, v := range map[string]string{
			"Authorization":     "Bearer sk-ant-oat01-pooled",
			"Anthropic-Version": "2023-06-01",
			"Anthropic-Beta":    "oauth-2025-04-20",
			"User-Agent":        "claude-code/2.1.325",
		} {
			if r.Header.Get(k) != v {
				t.Errorf("%s: %q, want %q", k, r.Header.Get(k), v)
			}
		}
		io.WriteString(w, modelPages[r.URL.Query().Get("after_id")])
	}))
	defer srv.Close()
	models, err := newFixture(srv.URL, "").Models(context.Background(), pooled)
	if err != nil {
		t.Fatal(err)
	}
	want := []upstream.Model{
		{
			ID: "claude-opus-5-5", DisplayName: "Claude Opus 5.5", ContextWindow: 1000000, MaxOutputTokens: 128000,
			Released: time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC), Reasoning: new(true), Images: new(true),
		},
		{ID: "claude-haiku-5-5", DisplayName: "Claude Haiku 5.5", ContextWindow: 1000000, MaxOutputTokens: 128000, Released: time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC)},
		{ID: "claude-sonnet-4-5-20250929", DisplayName: "Claude Sonnet 4.5", ContextWindow: 200000, MaxOutputTokens: 64000},
		{ID: "claude-mystery", DisplayName: "Claude Mystery", Images: new(false)},
	}
	if !reflect.DeepEqual(models, want) {
		t.Errorf("models\n got %+v\nwant %+v", models, want)
	}
}

func TestModelsErrors(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		body   string
	}{
		{"missing anthropic-version", 400, `{"type":"error","error":{"type":"invalid_request_error","message":"anthropic-version: header is required"}}`},
		{"rejected token", 401, `{"type":"error","error":{"type":"authentication_error","message":"Invalid bearer token"}}`},
		{"endless list", 200, `{"data":[{"id":"claude-loop"}],"has_more":true,"last_id":"claude-loop"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.WriteHeader(tt.status)
				io.WriteString(w, tt.body)
			}))
			defer srv.Close()
			if models, err := newFixture(srv.URL, "").Models(context.Background(), pooled); err == nil {
				t.Errorf("models %+v", models)
			}
			if calls > maxModelPages {
				t.Errorf("%d calls", calls)
			}
		})
	}
}
