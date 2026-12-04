package keys

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adeci/raidho/internal/store"
)

func newKeys(t *testing.T) (*Keys, *store.Store) {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	k, err := New(context.Background(), st, func() time.Time { return time.UnixMilli(1763800000000) })
	if err != nil {
		t.Fatal(err)
	}
	return k, st
}

func TestCreateStoresOnlyTheHash(t *testing.T) {
	ctx := context.Background()
	k, st := newKeys(t)
	secret, key, err := k.Create(ctx, "laptop", 0, nil, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^raidho_[0-9a-f]{64}$`).MatchString(secret) {
		t.Errorf("secret %q is not raidho_ + 32 bytes of hex", secret)
	}
	if key.Cap != defaultCap || key.Scrub != "off" {
		t.Errorf("key = %+v", key)
	}
	rows, _ := st.Keys(ctx)
	sum := sha256.Sum256([]byte(secret))
	if len(rows) != 1 || string(rows[0].Hash) != string(sum[:]) {
		t.Errorf("stored %+v", rows)
	}
	var stored int
	st.DB().QueryRowContext(ctx, `SELECT count(*) FROM keys WHERE CAST(hash AS TEXT) LIKE '%' || ? || '%'`, secret[3:]).Scan(&stored)
	if stored != 0 {
		t.Error("the secret is stored")
	}
	if _, _, err := k.Create(ctx, "laptop", 0, nil, false, ""); err == nil {
		t.Error("two active keys with one name")
	}
	if _, _, err := k.Create(ctx, "bad name", 0, nil, false, ""); err == nil {
		t.Error("name with a space accepted")
	}
	if _, _, err := k.Create(ctx, "bad-scrub", 0, nil, false, "invalid"); err == nil {
		t.Error("invalid scrub mode accepted")
	}
}

func TestAuthenticate(t *testing.T) {
	ctx := context.Background()
	k, _ := newKeys(t)
	secret, _, _ := k.Create(ctx, "laptop", 2, nil, false, "")
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ := FromContext(r.Context())
		w.Write([]byte(got.Name))
	})
	deny := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) }
	h := k.Require(deny, ok)
	tests := []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{"bearer", map[string]string{"Authorization": "Bearer " + secret}, 200},
		{"lower-case bearer", map[string]string{"Authorization": "bearer " + secret}, 200},
		{"x-api-key", map[string]string{"X-Api-Key": secret}, 200},
		{"wrong bearer, right x-api-key", map[string]string{"Authorization": "Bearer sk-ant-oat-x", "X-Api-Key": secret}, 200},
		{"right bearer, wrong x-api-key", map[string]string{"Authorization": "Bearer " + secret, "X-Api-Key": "nope"}, 200},
		{"none", nil, 401},
		{"unknown", map[string]string{"Authorization": "Bearer raidho_00"}, 401},
		{"basic", map[string]string{"Authorization": "Basic " + secret}, 401},
	}
	for _, tt := range tests {
		r := httptest.NewRequest("POST", "/v1/messages", nil)
		for name, v := range tt.headers {
			r.Header.Set(name, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tt.want || (tt.want == 200 && w.Body.String() != "laptop") {
			t.Errorf("%s: status %d body %q", tt.name, w.Code, w.Body)
		}
	}

	if err := k.Revoke(ctx, "laptop"); err != nil {
		t.Fatal(err)
	}
	if _, found := k.lookup(secret); found {
		t.Error("revoked key still accepted")
	}
	if err := k.Revoke(ctx, "laptop"); err == nil {
		t.Error("revoked twice")
	}
}

func TestInFlightCap(t *testing.T) {
	ctx := context.Background()
	k, _ := newKeys(t)
	secret, _, _ := k.Create(ctx, "agent", 2, nil, false, "")
	key, _ := k.lookup(secret)
	r1, ok1 := k.Acquire(key)
	r2, ok2 := k.Acquire(key)
	if _, ok3 := k.Acquire(key); !ok1 || !ok2 || ok3 {
		t.Fatalf("acquire: %v %v %v; want the third refused", ok1, ok2, ok3)
	}
	r1()
	r1() // releasing twice counts once
	if key, _ := k.lookup(secret); key.InFlight != 1 {
		t.Errorf("in flight = %d", key.InFlight)
	}
	if err := k.SetCap(ctx, "agent", 3); err != nil {
		t.Fatal(err)
	}
	key, _ = k.lookup(secret)
	if _, ok := k.Acquire(key); !ok {
		t.Error("raised cap not applied")
	}
	r2()
	list, _ := k.List(ctx)
	if len(list) != 1 || list[0].InFlight != 1 || list[0].Cap != 3 {
		t.Errorf("list = %+v", list)
	}
}

func TestParseAllow(t *testing.T) {
	for _, c := range []struct {
		in   []string
		want string // "error" for a rejected list
	}{
		{nil, "[*]"},
		{[]string{"", " "}, "[*]"},
		{[]string{"Claude", "unlid/GLM-*", "claude/*"}, "[claude/* unlid/glm-*]"},
		{[]string{"claude", "*"}, "[*]"},
		{[]string{"*/*"}, "[*]"},
		{[]string{"lab/meta/llama-3"}, "[lab/meta/llama-3]"},
		{[]string{"!grok"}, "[* !grok/*]"},
		{[]string{"!grok", "!claude/claude-fable-*"}, "[* !grok/* !claude/claude-fable-*]"},
		{[]string{"claude", "!claude/claude-fable-*"}, "[claude/* !claude/claude-fable-*]"},
		{[]string{"*", "!claude", "claude/claude-haiku-5-5"}, "[* !claude/* claude/claude-haiku-5-5]"},
		{[]string{"!*"}, "[!*]"},
		{[]string{"*", "!*"}, "[!*]"},
		{[]string{"!*", "*"}, "[*]"},
		{[]string{"!*", "claude"}, "[claude/*]"},
		{[]string{"claude", "!claude/claude-fable-*", "claude"}, "[claude/* !claude/claude-fable-* claude/*]"},
		{[]string{"!"}, "error"},
		{[]string{"!!claude"}, "error"},
		{[]string{"!claude/"}, "error"},
		{[]string{"claude/"}, "error"},
		{[]string{"/opus"}, "error"},
		{[]string{"claude opus"}, "error"},
		{[]string{"claude/opus,sonnet"}, "error"},
	} {
		got, err := ParseAllow(c.in)
		if s := fmt.Sprint(got); err != nil && c.want != "error" || err == nil && s != c.want {
			t.Errorf("ParseAllow(%q) = %s, %v; want %s", c.in, s, err, c.want)
		}
	}
}

func TestAllows(t *testing.T) {
	key := Key{Allow: []string{"claude/claude-opus-*", "unlid/*-uncensored", "lab/meta/*", "*/gpt-5*-mini"}}
	for _, c := range []struct {
		upstream, model string
		want            bool
	}{
		{"claude", "claude-opus-5-5", true},
		{"claude", "Claude-Opus-5", true},
		{"Claude", "Claude-Opus-5", true},
		{"UNLID", "glm-5.3-uncensored", true},
		{"claude", "claude-sonnet-5-5", false},
		{"unlid", "glm-5.3-uncensored", true},
		{"unlid", "glm-5.3-abliterated", false},
		{"lab", "meta/llama-3", true},
		{"lab", "qwen3", false},
		{"codex", "gpt-5.1-codex-mini", true},
		{"codex", "gpt-5.1-codex", false},
		{"claudex", "claude-opus-5", false},
	} {
		if got := key.Allows(c.upstream, c.model); got != c.want {
			t.Errorf("Allows(%s, %s) = %v", c.upstream, c.model, got)
		}
	}
	if !(Key{Allow: []string{AllowAll}}).Allows("anything", "at-all") {
		t.Error("* does not allow everything")
	}
	if (Key{}).Allows("claude", "claude-opus-5") {
		t.Error("a key without rules allows a model")
	}
	if (Key{Allow: []string{DenyAll}}).Allows("claude", "claude-opus-5") {
		t.Error("!* allows a model")
	}

	// Deny rules (ordered last-match-wins).
	denyProvider := Key{Allow: []string{"*", "!grok/*", "!claude/claude-fable-*"}}
	for _, c := range []struct {
		u, m string
		want bool
	}{
		{"claude", "claude-opus-5-5", true},
		{"claude", "claude-fable-5-2", false},
		{"codex", "gpt-6.1-sol", true},
		{"grok", "grok-4.7", false},
	} {
		if got := denyProvider.Allows(c.u, c.m); got != c.want {
			t.Errorf("denyProvider.Allows(%s, %s) = %v, want %v", c.u, c.m, got, c.want)
		}
	}

	// Provider whitelist with model blacklist.
	claudeNoFable := Key{Allow: []string{"claude/*", "!claude/claude-fable-*"}}
	if !claudeNoFable.Allows("claude", "claude-opus-5-5") || claudeNoFable.Allows("claude", "claude-fable-5-2") || claudeNoFable.Allows("codex", "gpt-6.1-sol") {
		t.Errorf("claudeNoFable unexpected results")
	}

	// Allow all except claude, except claude-haiku-5-5.
	reAllow := Key{Allow: []string{"*", "!claude/*", "claude/claude-haiku-5-5"}}
	if !reAllow.Allows("codex", "gpt-6.1-sol") || reAllow.Allows("claude", "claude-opus-5-5") || !reAllow.Allows("claude", "claude-haiku-5-5") {
		t.Errorf("reAllow unexpected results")
	}
}

func TestSetAllow(t *testing.T) {
	ctx := context.Background()
	k, _ := newKeys(t)
	secret, key, err := k.Create(ctx, "omp", 0, []string{"claude"}, false, "")
	if err != nil || fmt.Sprint(key.Allow) != "[claude/*]" {
		t.Fatalf("created %+v, %v", key, err)
	}
	if err := k.SetAllow(ctx, "omp", []string{"unlid/glm-*"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := k.lookup(secret); !got.Allows("unlid", "glm-5.3") || got.Allows("claude", "claude-opus-5") {
		t.Errorf("after SetAllow the key allows %v", got.Allow)
	}
	if err := k.SetAllow(ctx, "omp", []string{"bad rule"}); err == nil {
		t.Error("a bad rule was stored")
	}
	if err := k.SetAllow(ctx, "nobody", nil); err == nil {
		t.Error("SetAllow on an unknown key succeeded")
	}
}

func TestCaptureToggleAndJSONRedaction(t *testing.T) {
	ctx := context.Background()
	k, _ := newKeys(t)
	secret, key, err := k.Create(ctx, "cap-on", 0, nil, true, "")
	if err != nil || !key.Capture {
		t.Fatalf("created %+v, %v", key, err)
	}
	raw, err := json.Marshal(key)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "capture") {
		t.Fatalf("keys.Key serialized capture field into public JSON: %s", raw)
	}
	snap, ok := k.lookup(secret)
	if !ok || !snap.Capture {
		t.Fatalf("lookup before toggle = %+v, %v", snap, ok)
	}
	if err := k.SetCapture(ctx, "cap-on", false); err != nil {
		t.Fatal(err)
	}
	// Existing snapshot keeps its value; new lookup sees false immediately.
	if !snap.Capture {
		t.Error("in-flight snapshot mutated unexpectedly")
	}
	afterOff, ok := k.lookup(secret)
	if !ok || afterOff.Capture {
		t.Fatalf("lookup after off = %+v, %v", afterOff, ok)
	}
	if err := k.SetCapture(ctx, "cap-on", true); err != nil {
		t.Fatal(err)
	}
	afterOn, ok := k.lookup(secret)
	if !ok || !afterOn.Capture {
		t.Fatalf("lookup after on = %+v, %v", afterOn, ok)
	}
	list, err := k.List(ctx)
	if err != nil || len(list) != 1 || !list[0].Capture {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if err := k.SetCapture(ctx, "nobody", true); err == nil {
		t.Error("SetCapture on unknown key succeeded")
	}
}

func TestConcurrentMutationsNeverResurrectRevokedKey(t *testing.T) {
	ctx := context.Background()
	k, _ := newKeys(t)
	victim, _, err := k.Create(ctx, "victim", 4, []string{"claude"}, false, "")
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := k.Create(ctx, "other", 4, nil, false, "")
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	// Hammer mutations on another key while revoking victim and looking up both.
	wg.Go(func() {
		for i := range 25 {
			_ = k.SetCap(ctx, "other", 4+(i%5))
			_ = k.SetAllow(ctx, "other", []string{"claude"})
			_ = k.SetCapture(ctx, "other", i%2 == 0)
			_ = k.SetScrub(ctx, "other", []string{"off", "redact", "block"}[i%3])
			name := fmt.Sprintf("tmp-%d", i)
			if _, _, err := k.Create(ctx, name, 2, nil, false, "redact"); err == nil {
				_ = k.Revoke(ctx, name)
			}
		}
	})
	wg.Go(func() {
		if err := k.Revoke(ctx, "victim"); err != nil {
			t.Errorf("revoke victim: %v", err)
		}
	})
	wg.Wait()

	if _, ok := k.lookup(victim); ok {
		t.Fatal("revoked victim key resurrected in cache")
	}
	if _, ok := k.lookup(other); !ok {
		t.Fatal("active other key missing from cache")
	}

	// Reusing the revoked key's name must only authenticate the new secret.
	replacement, _, err := k.Create(ctx, "victim", 2, []string{"codex"}, false, "block")
	if err != nil {
		t.Fatalf("recreate victim: %v", err)
	}
	if _, ok := k.lookup(victim); ok {
		t.Fatal("old victim secret accepted after name reuse")
	}
	got, ok := k.lookup(replacement)
	if !ok || !got.Allows("codex", "gpt-5") || got.Allows("claude", "claude-x") || got.Scrub != "block" {
		t.Fatalf("replacement key = %+v, ok=%v", got, ok)
	}
}

func TestScrubModeAndJSONRedaction(t *testing.T) {
	ctx := context.Background()
	k, _ := newKeys(t)
	secret, key, err := k.Create(ctx, "scrubbed", 0, nil, false, "REDACT")
	if err != nil || key.Scrub != "redact" {
		t.Fatalf("created %+v, %v", key, err)
	}
	raw, err := json.Marshal(key)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"scrub"`) {
		t.Fatalf("keys.Key serialized scrub field into public JSON: %s", raw)
	}
	snap, ok := k.lookup(secret)
	if !ok || snap.Scrub != "redact" {
		t.Fatalf("lookup = %+v, %v", snap, ok)
	}
	if err := k.SetScrub(ctx, "scrubbed", "block"); err != nil {
		t.Fatal(err)
	}
	if snap.Scrub != "redact" {
		t.Error("existing snapshot mutated")
	}
	afterBlock, ok := k.lookup(secret)
	if !ok || afterBlock.Scrub != "block" {
		t.Fatalf("lookup after block = %+v, %v", afterBlock, ok)
	}
	list, err := k.List(ctx)
	if err != nil || len(list) != 1 || list[0].Scrub != "block" {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if err := k.SetScrub(ctx, "scrubbed", "invalid"); err == nil {
		t.Error("invalid scrub mode accepted")
	}
	if err := k.SetScrub(ctx, "nobody", "off"); err == nil {
		t.Error("SetScrub on unknown key succeeded")
	}
}

func TestKeyColor(t *testing.T) {
	for _, c := range []struct {
		in   string
		want string
		bad  bool
	}{
		{"", "", false},
		{"auto", "", false},
		{" AUTO ", "", false},
		{"#D8734F", "#d8734f", false},
		{"#abc", "#aabbcc", false},
		{"red", "", true},
		{"#12345", "", true},
		{"123456", "", true},
		{"#gggggg", "", true},
	} {
		got, err := ParseColor(c.in)
		if (err != nil) != c.bad || got != c.want {
			t.Errorf("ParseColor(%q) = (%q, %v), want (%q, bad=%v)", c.in, got, err, c.want, c.bad)
		}
	}

	ctx := context.Background()
	k, _ := newKeys(t)
	secret, key, err := k.Create(ctx, "colored", 0, nil, false, "", "#D8734F")
	if err != nil || key.Color != "#d8734f" {
		t.Fatalf("created = %+v, %v", key, err)
	}
	raw, err := json.Marshal(key)
	if err != nil || !strings.Contains(string(raw), `"color":"#d8734f"`) {
		t.Fatalf("public JSON should include color: %s (%v)", raw, err)
	}
	if snap, ok := k.lookup(secret); !ok || snap.Color != "#d8734f" {
		t.Fatalf("lookup = %+v, %v", snap, ok)
	}
	if err := k.SetColor(ctx, "colored", "#5a9"); err != nil {
		t.Fatal(err)
	}
	if list, err := k.List(ctx); err != nil || len(list) != 1 || list[0].Color != "#55aa99" {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if err := k.SetColor(ctx, "colored", "auto"); err != nil {
		t.Fatal(err)
	}
	if list, err := k.List(ctx); err != nil || list[0].Color != "" {
		t.Fatalf("reset color = %+v, %v", list, err)
	}
	if err := k.SetColor(ctx, "colored", "bogus"); err == nil {
		t.Error("invalid color accepted")
	}
	if err := k.SetColor(ctx, "missing", "#112233"); err == nil {
		t.Error("SetColor on unknown key succeeded")
	}
}
