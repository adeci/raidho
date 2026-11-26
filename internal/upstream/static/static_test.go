package static

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

func newStatic(t *testing.T, cfg Config) *Static {
	t.Helper()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	return New(cfg, upstream.Env{Client: http.DefaultClient})
}

func TestValidate(t *testing.T) {
	bad := []Config{
		{Name: "Bad Name", BaseURL: "http://x", Auth: AuthNone, Formats: []upstream.Format{upstream.Chat}},
		{Name: "claude", BaseURL: "http://x", Auth: AuthNone, Formats: []upstream.Format{upstream.Chat}},
		{Name: "grok", BaseURL: "http://x", Auth: AuthNone, Formats: []upstream.Format{upstream.Responses}},
		{Name: "x", BaseURL: "ftp://x", Auth: AuthNone, Formats: []upstream.Format{upstream.Chat}},
		{Name: "x", BaseURL: "http://x#frag", Auth: AuthNone, Formats: []upstream.Format{upstream.Chat}},
		{Name: "x", BaseURL: "http://x#", Auth: AuthNone, Formats: []upstream.Format{upstream.Chat}},
		{Name: "x", BaseURL: "http://x?a=1", Auth: AuthNone, Formats: []upstream.Format{upstream.Chat}},
		{Name: "x", BaseURL: "http://x", Auth: AuthBearer, Formats: []upstream.Format{upstream.Chat}},
		{Name: "x", BaseURL: "http://x", Auth: "basic", APIKey: "k", Formats: []upstream.Format{upstream.Chat}},
		{Name: "x", BaseURL: "http://x", Auth: AuthNone},
		{Name: "x", BaseURL: "http://x", Auth: AuthNone, Formats: []upstream.Format{"embeddings"}},
	}
	for _, c := range bad {
		if err := c.Validate(); err == nil {
			t.Errorf("Validate(%+v) passed", c)
		}
	}
	c := Config{
		Name: "local", BaseURL: "http://127.0.0.1:8080/", Auth: AuthNone, APIKey: "dropped",
		Formats: []upstream.Format{upstream.Responses, upstream.Chat, upstream.Chat}, PriceProvider: " Free ",
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.BaseURL != "http://127.0.0.1:8080" || c.APIKey != "" || len(c.Formats) != 2 || c.PriceProvider != upstream.PriceFree {
		t.Errorf("normalized config = %+v", c)
	}
}

func TestPrepare(t *testing.T) {
	tests := []struct {
		name   string
		auth   string
		route  upstream.Route
		stream bool
		body   string
		want   string
	}{
		{
			name: "model prefix stripped", auth: AuthBearer, route: upstream.RouteResponses,
			body: `{"model":"local/qwen3", "input":"hi"}`,
			want: `{"model":"qwen3", "input":"hi"}`,
		},
		{
			name: "streamed chat asks for usage", auth: AuthNone, route: upstream.RouteChat, stream: true,
			body: `{"model":"local/qwen3","stream":true,"messages":[]}`,
			want: `{"stream_options":{"include_usage":true},"model":"qwen3","stream":true,"messages":[]}`,
		},
		{
			name: "existing stream options extended", auth: AuthNone, route: upstream.RouteChat, stream: true,
			body: `{"model":"local/qwen3","stream":true,"stream_options":{"x":1}}`,
			want: `{"model":"qwen3","stream":true,"stream_options":{"include_usage":true,"x":1}}`,
		},
		{
			name: "client's own include_usage kept", auth: AuthNone, route: upstream.RouteChat, stream: true,
			body: `{"model":"local/qwen3","stream":true,"stream_options":{"include_usage":false}}`,
			want: `{"model":"qwen3","stream":true,"stream_options":{"include_usage":false}}`,
		},
		{
			name: "unstreamed chat untouched but for the model", auth: AuthAPIKey, route: upstream.RouteChat,
			body: `{"model":"local/qwen3","messages":[]}`,
			want: `{"model":"qwen3","messages":[]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newStatic(t, Config{
				Name: "local", BaseURL: "http://upstream.test/base", Auth: tt.auth, APIKey: "sk-up",
				Formats: []upstream.Format{upstream.Chat, upstream.Responses},
			})
			header := http.Header{"Anthropic-Beta": {"x"}, "User-Agent": {"pi/1"}}
			req := &upstream.Request{
				Route: tt.route, Path: "/v1/chat/completions", Query: "a=b", Header: header,
				Body: []byte(tt.body), Model: "qwen3", Stream: tt.stream,
			}
			out, err := s.Prepare(context.Background(), req, &upstream.Account{Alias: "local"})
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(out.Body)
			if string(body) != tt.want {
				t.Errorf("body\n got %s\nwant %s", body, tt.want)
			}
			if out.URL.String() != "http://upstream.test/base/v1/chat/completions?a=b" {
				t.Errorf("url = %s", out.URL)
			}
			switch tt.auth {
			case AuthBearer:
				if out.Header.Get("Authorization") != "Bearer sk-up" || out.Header.Get("X-Api-Key") != "" {
					t.Errorf("bearer headers = %v", out.Header)
				}
			case AuthAPIKey:
				if out.Header.Get("X-Api-Key") != "sk-up" || out.Header.Get("Authorization") != "" {
					t.Errorf("x-api-key headers = %v", out.Header)
				}
			case AuthNone:
				if out.Header.Get("X-Api-Key") != "" || out.Header.Get("Authorization") != "" {
					t.Errorf("auth none sent a credential: %v", out.Header)
				}
			}
			if out.Header.Get("User-Agent") != "pi/1" || out.Header.Get("Anthropic-Beta") != "x" {
				t.Errorf("client headers not forwarded: %v", out.Header)
			}
			if len(header) != 2 {
				t.Errorf("Prepare changed the shared header: %v", header)
			}
		})
	}
}

func TestModels(t *testing.T) {
	var auth, queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("X-Api-Key")+"|"+r.Header.Get("Anthropic-Version"))
		queries = append(queries, r.URL.RawQuery)
		page := map[string]any{"data": []map[string]any{
			{"id": "claude-opus-5-5", "display_name": "Claude Opus 5.5", "max_input_tokens": 1000000, "max_tokens": 128000},
		}, "has_more": true, "last_id": "claude-opus-5-5"}
		if r.URL.Query().Get("after_id") == "claude-opus-5-5" {
			page = map[string]any{"data": []map[string]any{{"id": "claude-haiku-5-5"}}, "has_more": false}
		}
		json.NewEncoder(w).Encode(page)
	}))
	defer srv.Close()
	s := newStatic(t, Config{
		Name: "anthropic-api", BaseURL: srv.URL, Auth: AuthAPIKey, APIKey: "sk-ant",
		Formats: []upstream.Format{upstream.Messages}, PriceProvider: "anthropic",
	})
	models, err := s.Models(context.Background(), &upstream.Account{})
	if err != nil {
		t.Fatal(err)
	}
	want := []upstream.Model{
		{ID: "claude-opus-5-5", DisplayName: "Claude Opus 5.5", ContextWindow: 1000000, MaxOutputTokens: 128000},
		{ID: "claude-haiku-5-5"},
	}
	if !reflect.DeepEqual(models, want) {
		t.Errorf("models = %+v, want %+v", models, want)
	}
	if len(auth) != 2 || auth[0] != "sk-ant|2023-06-01" {
		t.Errorf("requests carried %v", auth)
	}
	if !slices.Equal(queries, []string{"limit=1000", "after_id=claude-opus-5-5&limit=1000"}) {
		t.Errorf("queries = %q", queries)
	}
}

func TestModelsLimitQueryParam(t *testing.T) {
	for _, tc := range []struct {
		name      string
		auth      string
		formats   []upstream.Format
		wantQuery string
	}{
		{"anthropic x-api-key messages", AuthAPIKey, []upstream.Format{upstream.Messages}, "limit=1000"},
		{"messages only bearer", AuthBearer, []upstream.Format{upstream.Messages}, "limit=1000"},
		{"anthropic x-api-key multi-format", AuthAPIKey, []upstream.Format{upstream.Chat, upstream.Messages}, "limit=1000"},
		{"multi-format aggregator bearer", AuthBearer, []upstream.Format{upstream.Chat, upstream.Responses, upstream.Messages}, ""},
		{"multi-format aggregator none", AuthNone, []upstream.Format{upstream.Chat, upstream.Responses, upstream.Messages}, ""},
		{"chat only x-api-key", AuthAPIKey, []upstream.Format{upstream.Chat}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotQuery string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotQuery = r.URL.RawQuery
				io.WriteString(w, `{"data":[{"id":"m1"}]}`)
			}))
			defer srv.Close()
			key := "sk-test"
			if tc.auth == AuthNone {
				key = ""
			}
			s := newStatic(t, Config{Name: "up", BaseURL: srv.URL, Auth: tc.auth, APIKey: key, Formats: tc.formats})
			if _, err := s.Models(context.Background(), &upstream.Account{}); err != nil {
				t.Fatal(err)
			}
			if gotQuery != tc.wantQuery {
				t.Errorf("query = %q, want %q", gotQuery, tc.wantQuery)
			}
		})
	}
}

// The first two rows are unlid's, recorded 2026-11-25 and cut to the fields
// read here: it keeps a model's facts in an object named after itself.
func TestModelsOwnFacts(t *testing.T) {
	rows := `{"id":"glm-5.3-flash-uncensored","object":"model","created":1787875200,"owned_by":"unlid","a_meta":{"max_output":null},"unlid":{"name":"GLM 5.3 Flash","pricing":{"input_usd_per_m":0.24,"output_usd_per_m":0.96,"cached_input_usd_per_m":0.084,"checked_at":"2026-09-10"},"context_length":262144,"max_output":null,"supports_reasoning":true,"free":false}},` +
		`{"id":"kimi-k3.1-pro","object":"model","created":1795573700,"owned_by":"unlid","a_meta":{"max_output":null},"unlid":{"pricing":{"input_usd_per_m":0.2675,"output_usd_per_m":2.675},"context_length":1048576,"max_output":65536,"supports_reasoning":false}},` +
		`{"id":"top-wins","created":1792000000,"context_length":500000,"a_meta":{"context_length":99999}},` +
		`{"id":"quote-on-request","created":1790000000,"pricing":"ask","supports_reasoning":"sometimes"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[`+rows+`]}`)
	}))
	defer srv.Close()
	s := newStatic(t, Config{Name: "unlid", BaseURL: srv.URL, Auth: AuthBearer, APIKey: "ul-1", Formats: []upstream.Format{upstream.Chat}})
	got, err := s.Models(context.Background(), &upstream.Account{})
	if err != nil {
		t.Fatal(err)
	}
	want := []upstream.Model{
		{
			ID: "glm-5.3-flash-uncensored", ContextWindow: 262144, Released: time.Unix(1787875200, 0).UTC(), Reasoning: new(true),
			Rates: &upstream.Rates{Input: 0.24, Output: 0.96, CacheRead: 0.084, CacheWrite: 0.24},
		},
		{
			ID: "kimi-k3.1-pro", ContextWindow: 1048576, MaxOutputTokens: 65536, Released: time.Unix(1795573700, 0).UTC(), Reasoning: new(false),
			Rates: &upstream.Rates{Input: 0.2675, Output: 2.675, CacheRead: 0.2675, CacheWrite: 0.2675},
		},
		{ID: "top-wins", ContextWindow: 500000, Released: time.Unix(1792000000, 0).UTC()},
		{ID: "quote-on-request", Released: time.Unix(1790000000, 0).UTC()},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

func TestModelsReleaseDates(t *testing.T) {
	for _, tt := range []struct {
		name string
		rows string
		want []string // the release date of each model, "" for none
	}{
		{
			"OpenAI and Anthropic times",
			`{"id":"a","created":1787875200},{"id":"b","created_at":"2026-09-21T00:00:00Z"},{"id":"c"}`,
			[]string{"2026-08-28", "2026-09-21", ""},
		},
		{"one constant in every row", `{"id":"a","created":1677610602},{"id":"b","created":1677610602}`, []string{"", ""}},
		{"the time of the request", `{"id":"a","created":1795400000},{"id":"b","created":1795400001}`, []string{"", ""}},
		{"single model keeps valid release date", `{"id":"only","created":1787875200}`, []string{"2026-08-28"}},
		{
			"values that are no time",
			`{"id":"a","created":"soon","created_at":true},{"id":"b","created":1787875200},{"id":"c","created_at":1790000000}`,
			[]string{"", "2026-08-28", "2026-09-21"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, `{"data":[`+tt.rows+`]}`)
			}))
			defer srv.Close()
			s := newStatic(t, Config{Name: "local", BaseURL: srv.URL, Auth: AuthNone, Formats: []upstream.Format{upstream.Chat}})
			models, err := s.Models(context.Background(), &upstream.Account{})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, m := range models {
				date := ""
				if !m.Released.IsZero() {
					date = m.Released.UTC().Format(time.DateOnly)
				}
				got = append(got, date)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("release dates = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestClassify403ReturnsWithoutAuthRejected(t *testing.T) {
	s := newStatic(t, Config{Name: "local", BaseURL: "http://upstream.test", Auth: AuthBearer, APIKey: "k", Formats: []upstream.Format{upstream.Chat}})
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	if got := s.Classify(http.StatusForbidden, http.Header{}, []byte(`policy refused`), now); got.Action != upstream.Return {
		t.Errorf("403 classified as %v, want Return", got.Action)
	}
	if got := s.Classify(http.StatusUnauthorized, http.Header{}, []byte(`bad key`), now); got.Action != upstream.AuthRejected {
		t.Errorf("401 classified as %v, want AuthRejected", got.Action)
	}
}

func TestBaseURLVersionedPaths(t *testing.T) {
	cases := []struct {
		base       string
		route      upstream.Route
		path       string
		wantTarget string
		wantModels string
	}{
		{"http://127.0.0.1:8080", upstream.RouteChat, "/v1/chat/completions", "http://127.0.0.1:8080/v1/chat/completions", "http://127.0.0.1:8080/v1/models"},
		{"http://upstream.test/base", upstream.RouteChat, "/v1/chat/completions", "http://upstream.test/base/v1/chat/completions", "http://upstream.test/base/v1/models"},
		{"http://upstream.test/vllm", upstream.RouteChat, "/v1/chat/completions", "http://upstream.test/vllm/v1/chat/completions", "http://upstream.test/vllm/v1/models"},
		{"http://127.0.0.1:11434/v1", upstream.RouteChat, "/v1/chat/completions", "http://127.0.0.1:11434/v1/chat/completions", "http://127.0.0.1:11434/v1/models"},
		{"https://openrouter.ai/api/v1/", upstream.RouteChat, "/v1/chat/completions", "https://openrouter.ai/api/v1/chat/completions", "https://openrouter.ai/api/v1/models"},
		{"https://generativelanguage.googleapis.com/v1beta/openai", upstream.RouteChat, "/v1/chat/completions", "https://generativelanguage.googleapis.com/v1beta/openai/chat/completions", "https://generativelanguage.googleapis.com/v1beta/openai/models"},
		{"https://api.z.ai/api/paas/v4", upstream.RouteChat, "/v1/chat/completions", "https://api.z.ai/api/paas/v4/chat/completions", "https://api.z.ai/api/paas/v4/models"},
		// Cloudflare AI Gateway for Anthropic expects .../anthropic/v1/messages (keep /v1).
		{"https://gateway.ai.cloudflare.com/v1/acct123/my-gw/anthropic", upstream.RouteMessages, "/v1/messages", "https://gateway.ai.cloudflare.com/v1/acct123/my-gw/anthropic/v1/messages", "https://gateway.ai.cloudflare.com/v1/acct123/my-gw/anthropic/v1/models"},
		// Cloudflare AI Gateway for Anthropic when user already included trailing /v1: do not double /v1/v1.
		{"https://gateway.ai.cloudflare.com/v1/acct123/my-gw/anthropic/v1", upstream.RouteMessages, "/v1/messages", "https://gateway.ai.cloudflare.com/v1/acct123/my-gw/anthropic/v1/messages", "https://gateway.ai.cloudflare.com/v1/acct123/my-gw/anthropic/v1/models"},
		// Cloudflare AI Gateway for OpenAI and compat expects .../openai/chat/completions and .../compat/chat/completions (strip /v1).
		{"https://gateway.ai.cloudflare.com/v1/acct123/my-gw/openai", upstream.RouteChat, "/v1/chat/completions", "https://gateway.ai.cloudflare.com/v1/acct123/my-gw/openai/chat/completions", "https://gateway.ai.cloudflare.com/v1/acct123/my-gw/openai/models"},
		{"https://gateway.ai.cloudflare.com/v1/acct123/my-gw/compat", upstream.RouteChat, "/v1/chat/completions", "https://gateway.ai.cloudflare.com/v1/acct123/my-gw/compat/chat/completions", "https://gateway.ai.cloudflare.com/v1/acct123/my-gw/compat/models"},
	}
	for _, tc := range cases {
		s := newStatic(t, Config{Name: "up", BaseURL: tc.base, Auth: AuthNone, Formats: []upstream.Format{tc.route.Format()}})
		req, err := s.Prepare(context.Background(), &upstream.Request{
			Route: tc.route, Path: tc.path, Body: []byte(`{"model":"up/m"}`), Model: "m",
		}, &upstream.Account{})
		if err != nil {
			t.Fatalf("%s: %v", tc.base, err)
		}
		if req.URL.String() != tc.wantTarget {
			t.Errorf("%s target = %s, want %s", tc.base, req.URL, tc.wantTarget)
		}
		if got := s.endpointURL("/v1/models"); got != tc.wantModels {
			t.Errorf("%s models = %s, want %s", tc.base, got, tc.wantModels)
		}
	}
}

func TestPrepareMessagesDefaultAnthropicVersionAndNilHeaders(t *testing.T) {
	s := newStatic(t, Config{Name: "ant", BaseURL: "https://api.anthropic.com/v1", Auth: AuthAPIKey, APIKey: "sk-ant", Formats: []upstream.Format{upstream.Messages}})
	req, err := s.Prepare(context.Background(), &upstream.Request{
		Route: upstream.RouteMessages, Path: "/v1/messages", Body: []byte(`{"model":"ant/claude-x"}`), Model: "claude-x",
	}, &upstream.Account{})
	if err != nil {
		t.Fatal(err)
	}
	if req.URL.String() != "https://api.anthropic.com/v1/messages" {
		t.Errorf("url = %s", req.URL)
	}
	if req.Header.Get("Anthropic-Version") != upstream.AnthropicVersion || req.Header.Get("X-Api-Key") != "sk-ant" {
		t.Errorf("headers = %v", req.Header)
	}
	// Client-supplied version is preserved.
	req2, err := s.Prepare(context.Background(), &upstream.Request{
		Route: upstream.RouteMessages, Path: "/v1/messages",
		Header: http.Header{"Anthropic-Version": {"2026-01-01"}},
		Body:   []byte(`{"model":"ant/claude-x"}`), Model: "claude-x",
	}, &upstream.Account{})
	if err != nil {
		t.Fatal(err)
	}
	if req2.Header.Get("Anthropic-Version") != "2026-01-01" {
		t.Errorf("client Anthropic-Version overwritten: %v", req2.Header)
	}
}
