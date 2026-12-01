package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/adeci/raidho/internal/upstream"
)

var account = &upstream.Account{ID: 7, Alias: "a", Credentials: upstream.Credentials{AccessToken: "at_1", AccountID: "acct-1"}}

// codexCLIRequest is a Codex CLI call after the router removed the client key
// and hop-by-hop headers.
func codexCLIRequest(body string) *upstream.Request {
	return &upstream.Request{
		Route: upstream.RouteResponses,
		Path:  "/v1/responses",
		Header: http.Header{
			"Accept":             {"text/event-stream"},
			"Content-Type":       {"application/json"},
			"Originator":         {"codex_cli_rs"},
			"User-Agent":         {"codex_cli_rs/0.171.0 (Mac OS 26.1.0; arm64) iTerm.app/3.6.5"},
			"Session_id":         {"019a8f2e-7c1d-7b45-9e0a-3f6d2c8b1a90"},
			"Chatgpt-Account-Id": {"from-the-client"},
		},
		Body:   []byte(body),
		Model:  "gpt-6-sol",
		Stream: true,
	}
}

func TestPrepare(t *testing.T) {
	const body = `{"model":"gpt-6-sol","instructions":"Use <tools> & be brief","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}],"tools":[],"tool_choice":"auto","parallel_tool_calls":true,"reasoning":{"effort":"medium","summary":"auto"},"store":true,"stream":true,"include":["reasoning.encrypted_content"],"prompt_cache_key":"019a8f2e-7c1d-7b45-9e0a-3f6d2c8b1a90"}`
	r := codexCLIRequest(body)
	header := r.Header.Clone()

	req, err := newTest("https://chatgpt.test/backend-api/", "").Prepare(context.Background(), r, account)
	if err != nil {
		t.Fatal(err)
	}
	if req.Method != http.MethodPost || req.URL.String() != "https://chatgpt.test/backend-api/codex/responses" {
		t.Errorf("%s %s", req.Method, req.URL)
	}
	for name, want := range map[string]string{
		"Authorization":      "Bearer at_1",
		"ChatGPT-Account-Id": "acct-1",
		"Originator":         "codex_cli_rs",
		"User-Agent":         "codex_cli_rs/0.171.0 (Mac OS 26.1.0; arm64) iTerm.app/3.6.5",
		"Session_id":         "019a8f2e-7c1d-7b45-9e0a-3f6d2c8b1a90",
		"Accept":             "text/event-stream",
		"Content-Type":       "application/json",
	} {
		if got := req.Header.Values(name); len(got) != 1 || got[0] != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}

	got, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	if req.ContentLength != int64(len(got)) {
		t.Errorf("content length %d for %d bytes", req.ContentLength, len(got))
	}
	var sent, orig map[string]any
	if err := json.Unmarshal(got, &sent); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(body), &orig); err != nil {
		t.Fatal(err)
	}
	orig["store"] = false
	if !reflect.DeepEqual(sent, orig) {
		t.Errorf("body %s", got)
	}
	if !bytes.Contains(got, []byte(`"Use <tools> & be brief"`)) {
		t.Errorf("body escaped: %s", got)
	}

	if !reflect.DeepEqual(r.Header, header) || string(r.Body) != body {
		t.Error("Prepare modified the request")
	}
}

func TestPrepareAddsStore(t *testing.T) {
	r := codexCLIRequest(`{"model":"gpt-6-sol","input":"hi","stream":true}`)
	r.Query = "trace=1"
	req, err := newTest("", "").Prepare(context.Background(), r, &upstream.Account{Credentials: upstream.Credentials{AccessToken: "at_2"}})
	if err != nil {
		t.Fatal(err)
	}
	if req.URL.String() != defaultAPIURL+"/codex/responses?trace=1" {
		t.Errorf("url %s", req.URL)
	}
	got, _ := io.ReadAll(req.Body)
	var sent map[string]any
	if err := json.Unmarshal(got, &sent); err != nil {
		t.Fatal(err)
	}
	if store, ok := sent["store"]; !ok || store != false || len(sent) != 4 {
		t.Errorf("body %s", got)
	}
	if v := req.Header.Values("ChatGPT-Account-Id"); len(v) != 0 {
		t.Errorf("kept the client's ChatGPT-Account-Id %q for an account without one", v)
	}
	if v := req.Header.Get("Authorization"); v != "Bearer at_2" {
		t.Errorf("authorization %q", v)
	}
}

func TestPrepareRejects(t *testing.T) {
	c := newTest("", "")
	if _, err := c.Prepare(context.Background(), codexCLIRequest(`[1,2]`), account); err == nil {
		t.Error("prepared a body that is not a JSON object")
	}
	r := codexCLIRequest(`{"model":"gpt-6-sol","messages":[]}`)
	r.Route, r.Path = upstream.RouteChat, "/v1/chat/completions"
	if _, err := c.Prepare(context.Background(), r, account); err == nil || !strings.Contains(err.Error(), "/v1/chat/completions") {
		t.Errorf("err %v", err)
	}
}

func TestPrepareWithoutHeaders(t *testing.T) {
	r := codexCLIRequest(`{}`)
	r.Header = nil
	req, err := newTest("", "").Prepare(context.Background(), r, account)
	if err != nil {
		t.Fatal(err)
	}
	if req.Header.Get("Authorization") != "Bearer at_1" || req.Header.Get("ChatGPT-Account-Id") != "acct-1" {
		t.Errorf("headers %v", req.Header)
	}
}

func TestPrepareStripsMaxOutputTokens(t *testing.T) {
	r := codexCLIRequest(`{"model":"gpt-6-sol","input":"hi","max_output_tokens":16384,"stream":true}`)
	req, err := newTest("", "").Prepare(context.Background(), r, account)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(req.Body)
	var sent map[string]any
	if err := json.Unmarshal(got, &sent); err != nil {
		t.Fatal(err)
	}
	if _, has := sent["max_output_tokens"]; has {
		t.Errorf("max_output_tokens was not stripped: %s", got)
	}
	if sent["store"] != false {
		t.Errorf("store not set to false: %s", got)
	}
}

func TestPrepareDefaultsAdditionalToolsStrict(t *testing.T) {
	const body = `{"model":"gpt-6.2-sol","input":[{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"omit_me","description":"a < b & c","parameters":{"type":"object"}},{"type":"function","name":"keep_true","strict":true,"parameters":{"type":"object"}},{"type":"function","name":"keep_false","strict":false,"parameters":{"type":"object"}},{"type":"function","name":"keep_null","strict":null,"parameters":{"type":"object"}},{"type":"custom","name":"grammar_tool","format":{"type":"grammar"}}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}],"stream":true}`
	req, err := newTest("", "").Prepare(context.Background(), codexCLIRequest(body), account)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(got, []byte(`"a < b & c"`)) {
		t.Errorf("escaped HTML in additional_tools: %s", got)
	}
	var sent struct {
		Input []struct {
			Type  string           `json:"type"`
			Tools []map[string]any `json:"tools"`
		} `json:"input"`
	}
	if err := json.Unmarshal(got, &sent); err != nil {
		t.Fatal(err)
	}
	tools := sent.Input[0].Tools
	if len(tools) != 5 {
		t.Fatalf("got %d tools, want 5", len(tools))
	}
	if v, ok := tools[0]["strict"]; !ok || v != false {
		t.Errorf("omit_me strict = (%v, %v), want (false, true)", v, ok)
	}
	if v, ok := tools[1]["strict"]; !ok || v != true {
		t.Errorf("keep_true strict = (%v, %v), want (true, true)", v, ok)
	}
	if v, ok := tools[2]["strict"]; !ok || v != false {
		t.Errorf("keep_false strict = (%v, %v), want (false, true)", v, ok)
	}
	if v, ok := tools[3]["strict"]; !ok || v != nil {
		t.Errorf("keep_null strict = (%v, %v), want (nil, true)", v, ok)
	}
	if _, ok := tools[4]["strict"]; ok {
		t.Errorf("grammar_tool unexpectedly gained strict: %v", tools[4])
	}
}
