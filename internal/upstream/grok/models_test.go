package grok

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

// testdata/models.json is api.x.ai's answer to a SuperGrok token, recorded
// 2026-11-23 without the rows' aliases.
func TestModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		if a := r.Header.Get("Authorization"); a != "Bearer at_1" {
			t.Errorf("Authorization %q", a)
		}
		w.Write(fixture(t, "models.json"))
	}))
	defer srv.Close()

	got, err := newTest(srv.URL, "").Models(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	// Every text model takes images and has a 200k long-context tier at 2×;
	// the 4.20 rows name no reasoning effort.
	row := func(id string, window, created int64, effort bool, input, cached, output float64) upstream.Model {
		m := upstream.Model{
			ID: id, ContextWindow: window, Released: time.Unix(created, 0).UTC(), Images: new(true),
			Rates: &upstream.Rates{Input: input, Output: output, CacheRead: cached, CacheWrite: input},
			Tiers: []upstream.Tier{{
				Size:  200000,
				Rates: upstream.Rates{Input: input * 2, Output: output * 2, CacheRead: cached * 2, CacheWrite: input * 2},
			}},
		}
		if effort {
			m.Reasoning = new(true)
		}
		return m
	}
	want := []upstream.Model{
		row("grok-4.20-0309-non-reasoning", 1000000, 1773014400, false, 1.25, 0.2, 2.5),
		row("grok-4.20-0309-reasoning", 1000000, 1773014400, false, 1.25, 0.2, 2.5),
		row("grok-4.20-multi-agent-0309", 1000000, 1773014400, false, 1.25, 0.2, 2.5),
		row("grok-4.3", 1000000, 1776384000, true, 1.25, 0.2, 2.5),
		row("grok-4.5", 500000, 1782691200, true, 2, 0.3, 6),
		row("grok-4.6", 500000, 1785974400, true, 2, 0.5, 6),
		row("grok-4.7", 500000, 1788307200, true, 2, 0.5, 6),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

func TestModelsFails(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{http.StatusBadRequest, `{"code":"invalid-argument","error":"Incorrect API key provided. You can obtain an API key from https://console.x.ai."}`},
		{http.StatusOK, `{"data":{"id":"grok-4.7"}}`},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			io.WriteString(w, tc.body)
		}))
		if _, err := newTest(srv.URL, "").Models(context.Background(), account); err == nil {
			t.Errorf("%d %s: no error", tc.status, tc.body)
		}
		srv.Close()
	}
}
