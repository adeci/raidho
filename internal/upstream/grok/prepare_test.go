package grok

import (
	"context"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/adeci/raidho/internal/upstream"
)

var account = &upstream.Account{ID: 7, Alias: "a", Credentials: upstream.Credentials{AccessToken: "at_1", AccountID: "acct-1"}}

// ompRequest is an omp call after the router removed the client key and
// hop-by-hop headers.
func ompRequest(body string) *upstream.Request {
	return &upstream.Request{
		Route: upstream.RouteResponses,
		Path:  "/v1/responses",
		Header: http.Header{
			"Accept":         {"application/json"},
			"Content-Type":   {"application/json"},
			"User-Agent":     {"omp/18.20.3"},
			"X-Grok-Conv-Id": {"019a8f2e-7c1d-7b45-9e0a-3f6d2c8b1a90"},
		},
		Body:   []byte(body),
		Model:  "grok-4.7",
		Stream: true,
	}
}

func TestPrepare(t *testing.T) {
	const body = `{"model":"grok-4.7","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}],"reasoning":{"effort":"high"},"include":["reasoning.encrypted_content"],"store":true,"stream":true,"prompt_cache_key":"019a8f2e-7c1d-7b45-9e0a-3f6d2c8b1a90"}`
	r := ompRequest(body)
	r.Query = "trace=1"
	header := r.Header.Clone()

	req, err := newTest("https://api.x.test/", "").Prepare(context.Background(), r, account)
	if err != nil {
		t.Fatal(err)
	}
	if req.Method != http.MethodPost || req.URL.String() != "https://api.x.test/v1/responses?trace=1" {
		t.Errorf("%s %s", req.Method, req.URL)
	}
	want := header.Clone()
	want.Set("Authorization", "Bearer at_1")
	if !reflect.DeepEqual(req.Header, want) {
		t.Errorf("headers %v, want %v", req.Header, want)
	}
	got, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != body || req.ContentLength != int64(len(body)) {
		t.Errorf("body %s (length %d)", got, req.ContentLength)
	}
	if !reflect.DeepEqual(r.Header, header) || string(r.Body) != body {
		t.Error("Prepare modified the request")
	}
}

func TestPrepareRejects(t *testing.T) {
	r := ompRequest(`{"model":"grok-4.7","messages":[]}`)
	r.Route, r.Path = upstream.RouteChat, "/v1/chat/completions"
	if _, err := newTest("", "").Prepare(context.Background(), r, account); err == nil || !strings.Contains(err.Error(), "/v1/chat/completions") {
		t.Errorf("err %v", err)
	}
}

func TestPrepareWithoutHeaders(t *testing.T) {
	r := ompRequest(`{}`)
	r.Header = nil
	req, err := newTest("", "").Prepare(context.Background(), r, account)
	if err != nil {
		t.Fatal(err)
	}
	if req.URL.String() != defaultAPIURL+"/v1/responses" || req.Header.Get("Authorization") != "Bearer at_1" {
		t.Errorf("%s %v", req.URL, req.Header)
	}
}
