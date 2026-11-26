package scrub

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func testKey() [32]byte {
	var k [32]byte
	for i := range k {
		k[i] = byte(i + 1)
	}
	return k
}

func newTestScrubber(t *testing.T, cfg Config) *Scrubber {
	t.Helper()
	s, err := New(testKey(), cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func TestParseModeAndValid(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want Mode
		ok   bool
	}{
		{"off", Off, true},
		{"redact", Redact, true},
		{"block", Block, true},
		{"  REDACT \n", Redact, true},
		{"Off", Off, true},
		{"", "", false},
		{"audit", "", false},
		{"no-go", "", false},
	} {
		got, err := ParseMode(tc.in)
		if tc.ok {
			if err != nil || got != tc.want || !got.Valid() {
				t.Errorf("ParseMode(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
			}
		} else if err == nil {
			t.Errorf("ParseMode(%q) succeeded with %q, want error", tc.in, got)
		}
	}
	if Mode("bogus").Valid() || Mode("").Valid() {
		t.Error("invalid modes reported Valid() == true")
	}
}

func TestLoadOrCreateKey(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "sub", "scrub.key")

	// Auto-create with 0600 permissions.
	k1, err := LoadOrCreateKey(keyPath, nil)
	if err != nil {
		t.Fatalf("create key: %v", err)
	}
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat key: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("key permissions = %04o, want 0600", perm)
	}

	// Reload returns identical key.
	k2, err := LoadOrCreateKey(keyPath, nil)
	if err != nil {
		t.Fatalf("reload key: %v", err)
	}
	if k1 != k2 {
		t.Fatal("reloaded key differs from created key")
	}

	// Raw 32-byte override.
	raw := bytes.Repeat([]byte{0xab}, 32)
	ko, err := LoadOrCreateKey(keyPath, raw)
	if err != nil {
		t.Fatalf("raw override: %v", err)
	}
	if !bytes.Equal(ko[:], raw) {
		t.Fatal("raw override mismatch")
	}

	// 64-hex override with trailing newline.
	hexStr := hex.EncodeToString(raw) + "\n"
	kh, err := LoadOrCreateKey(keyPath, []byte(hexStr))
	if err != nil {
		t.Fatalf("hex override: %v", err)
	}
	if !bytes.Equal(kh[:], raw) {
		t.Fatal("hex override mismatch")
	}

	// Malformed overrides rejected.
	for _, bad := range [][]byte{
		[]byte("short"),
		[]byte(strings.Repeat("z", 64)),
		[]byte("   \n"),
		bytes.Repeat([]byte{1}, 33),
	} {
		if _, err := LoadOrCreateKey(keyPath, bad); err == nil {
			t.Errorf("override %q accepted, want error", bad)
		}
	}

	// Existing raw 32-byte key file is accepted.
	rawPath := filepath.Join(dir, "raw.key")
	if err := os.WriteFile(rawPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	kr, err := LoadOrCreateKey(rawPath, nil)
	if err != nil || !bytes.Equal(kr[:], raw) {
		t.Fatalf("raw file load = (%x, %v)", kr, err)
	}

	// Existing key file with group/world permissions (0644, 0640) fails closed.
	for _, perm := range []os.FileMode{0o644, 0o640, 0o604} {
		p := filepath.Join(dir, fmt.Sprintf("perm_%o.key", perm))
		if err := os.WriteFile(p, []byte(hexStr), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, perm); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadOrCreateKey(p, nil); err == nil {
			t.Errorf("key file with perm %04o accepted, want error", perm)
		}
	}

	// Existing malformed key file fails closed.
	for _, name := range []string{"empty.key", "short.key", "badhex.key"} {
		p := filepath.Join(dir, name)
		var content []byte
		switch name {
		case "empty.key":
			content = nil
		case "short.key":
			content = []byte("abcd")
		case "badhex.key":
			content = []byte(strings.Repeat("g", 64))
		}
		if err := os.WriteFile(p, content, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadOrCreateKey(p, nil); err == nil {
			t.Errorf("malformed key file %s accepted, want error", name)
		}
	}

	// Concurrent EEXIST race: all goroutines converge on the same key.
	racePath := filepath.Join(dir, "race.key")
	const workers = 16
	keys := make([][32]byte, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			keys[idx], errs[idx] = LoadOrCreateKey(racePath, nil)
		}(i)
	}
	close(start)
	wg.Wait()
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if keys[i] != keys[0] {
			t.Fatalf("worker %d got different key than worker 0", i)
		}
	}
}

func TestConfigLoadAndValidation(t *testing.T) {
	dir := t.TempDir()
	secret := "ghp_a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8"
	sum := sha256.Sum256([]byte(secret))
	cfgPath := filepath.Join(dir, "scrub.json")
	cfgJSON := fmt.Sprintf(`{
		"disable_rules": ["npm_token"],
		"enable_rules": ["generic_env_secret"],
		"custom_rules": [{
			"id": "acme_key",
			"pattern": "acme_[0-9a-z]{20}",
			"keywords": ["acme_"],
			"min_entropy": 2.0,
			"description": "Acme internal key"
		}],
		"allowlist_hashes": ["%s"],
		"allowlist_stopwords": ["ghp_Z9y8X7w6V5u4T3s2R1q0P9o8N7m6L5k4J3i2"]
	}`, hex.EncodeToString(sum[:]))
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	s, err := New(testKey(), cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Verify Rules() reflects default, disabled, enabled, and custom rules.
	byID := map[string]RuleInfo{}
	for _, r := range s.Rules() {
		byID[r.ID] = r
	}
	if len(byID) != len(builtInRules)+1 {
		t.Fatalf("rules count = %d, want %d", len(byID), len(builtInRules)+1)
	}
	if byID["npm_token"].Enabled || !byID["npm_token"].DefaultEnabled {
		t.Errorf("npm_token state unexpected: %+v", byID["npm_token"])
	}
	if !byID["generic_env_secret"].Enabled || byID["generic_env_secret"].DefaultEnabled {
		t.Errorf("generic_env_secret state unexpected: %+v", byID["generic_env_secret"])
	}
	if !byID["acme_key"].Enabled || byID["acme_key"].Category != "custom" {
		t.Errorf("acme_key state unexpected: %+v", byID["acme_key"])
	}

	// Allowlist hash & stopword suppress exact secrets; custom rule redacts; disabled rule skips.
	txt := []byte("h=" + secret + " sw=ghp_Z9y8X7w6V5u4T3s2R1q0P9o8N7m6L5k4J3i2 npm=npm_a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8 c=acme_1a2b3c4d5e6f7g8h9i0j")
	res, err := s.ScrubText(1, Redact, txt)
	if err != nil {
		t.Fatal(err)
	}
	if res.Hits != 1 || res.RuleCounts["acme_key"] != 1 {
		t.Fatalf("hits=%d counts=%v body=%s", res.Hits, res.RuleCounts, res.Body)
	}
	if !strings.Contains(string(res.Body), secret) {
		t.Error("allowlisted hash secret was redacted")
	}
	if !strings.Contains(string(res.Body), "ghp_Z9y8X7w6V5u4T3s2R1q0P9o8N7m6L5k4J3i2") {
		t.Error("allowlisted stopword secret was redacted")
	}
	if !strings.Contains(string(res.Body), "npm_a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8") {
		t.Error("disabled npm_token was redacted")
	}
	if strings.Contains(string(res.Body), "acme_1a2b3c4d5e6f7g8h9i0j") {
		t.Error("custom rule failed to redact")
	}

	// Invalid configs fail at load/validate time.
	badConfigs := []string{
		`{"unknown_field": true}`,
		`{}{}`,
		`{"disable_rules": ["nonexistent_rule"]}`,
		`{"enable_rules": ["nonexistent_rule"]}`,
		`{"custom_rules": [{"id": "", "pattern": "foo", "keywords": ["foo"]}]}`,
		`{"custom_rules": [{"id": "BAD:ID", "pattern": "foo", "keywords": ["foo"]}]}`,
		`{"custom_rules": [{"id": "github_pat", "pattern": "foo", "keywords": ["foo"]}]}`,
		`{"custom_rules": [{"id": "dup", "pattern": "foo", "keywords": ["foo"]},{"id": "dup", "pattern": "bar", "keywords": ["bar"]}]}`,
		`{"custom_rules": [{"id": "badre", "pattern": "[unclosed", "keywords": ["ab"]}]}`,
		`{"custom_rules": [{"id": "nokw", "pattern": "abcd", "keywords": []}]}`,
		`{"custom_rules": [{"id": "shortkw", "pattern": "abcd", "keywords": ["a"]}]}`,
		`{"custom_rules": [{"id": "badgrp", "pattern": "abcd", "keywords": ["ab"], "secret_group": 2}]}`,
		`{"custom_rules": [{"id": "badent", "pattern": "abcd", "keywords": ["ab"], "min_entropy": 9.5}]}`,
		`{"allowlist_hashes": ["tooshort"]}`,
		`{"allowlist_hashes": ["` + strings.Repeat("z", 64) + `"]}`,
		`{"allowlist_stopwords": [""]}`,
	}
	for i, raw := range badConfigs {
		p := filepath.Join(dir, fmt.Sprintf("bad_%d.json", i))
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(p); err == nil {
			t.Errorf("bad config %d (%s) succeeded, want error", i, raw)
		}
	}
}

func TestDeterminismDomainSeparationAndHMACSpec(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "scrub.key")
	k1, err := LoadOrCreateKey(keyPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	s1, err := New(k1, Config{})
	if err != nil {
		t.Fatal(err)
	}

	secret := "ghp_a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8"
	in := []byte(`{"text":"token=` + secret + `"}`)

	rA, err := s1.ScrubJSON(1, Redact, in)
	if err != nil {
		t.Fatal(err)
	}
	rB, err := s1.ScrubJSON(1, Redact, in)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rA.Body, rB.Body) {
		t.Fatalf("non-deterministic output:\n%s\n%s", rA.Body, rB.Body)
	}

	// Verify exact HMAC-SHA256 formula: uint64BE(keyID) || 0x00 || rule || 0x00 || secret.
	mac := hmac.New(sha256.New, k1[:])
	var idBuf [8]byte
	binary.BigEndian.PutUint64(idBuf[:], 1)
	mac.Write(idBuf[:])
	mac.Write([]byte{0})
	mac.Write([]byte("github_pat"))
	mac.Write([]byte{0})
	mac.Write([]byte(secret))
	wantTag := hex.EncodeToString(mac.Sum(nil)[:4])
	wantPlaceholder := "[REDACTED:github_pat:" + wantTag + "]"
	if !strings.Contains(string(rA.Body), wantPlaceholder) {
		t.Fatalf("body %s does not contain expected placeholder %s", rA.Body, wantPlaceholder)
	}

	// Per-key domain separation: keyID=1 vs keyID=2 differ.
	rKey2, err := s1.ScrubJSON(2, Redact, in)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(rA.Body, rKey2.Body) {
		t.Fatalf("keyID=1 and keyID=2 produced identical tag: %s", rA.Body)
	}

	// Restart persistence: reload scrub.key from disk -> identical tag.
	kReloaded, err := LoadOrCreateKey(keyPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := New(kReloaded, Config{})
	if err != nil {
		t.Fatal(err)
	}
	rRestart, err := s2.ScrubJSON(1, Redact, in)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rA.Body, rRestart.Body) {
		t.Fatalf("restarted scrubber changed tag: %s vs %s", rA.Body, rRestart.Body)
	}
}

func TestScrubTextModesAndZeroCopy(t *testing.T) {
	s := newTestScrubber(t, Config{})

	clean := []byte("hello world https://example.com/path/to/repo no secrets here")
	res, err := s.ScrubText(1, Redact, clean)
	if err != nil {
		t.Fatal(err)
	}
	if res.Changed || res.Hits != 0 || &res.Body[0] != &clean[0] {
		t.Fatalf("clean ScrubText broke zero-copy invariant: changed=%v hits=%d", res.Changed, res.Hits)
	}

	dirty := []byte("key=ghp_a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8")
	rOff, err := s.ScrubText(1, Off, dirty)
	if err != nil || rOff.Changed || rOff.Hits != 0 || &rOff.Body[0] != &dirty[0] {
		t.Fatalf("Off mode modified text: %+v %v", rOff, err)
	}
	rBlk, err := s.ScrubText(1, Block, dirty)
	if err != nil || rBlk.Changed || rBlk.Hits != 1 || &rBlk.Body[0] != &dirty[0] {
		t.Fatalf("Block mode unexpected: %+v %v", rBlk, err)
	}
	if _, err := s.ScrubText(1, Mode("invalid"), dirty); err == nil {
		t.Error("invalid mode accepted")
	}
}

func TestConcurrentScrub(t *testing.T) {
	s := newTestScrubber(t, Config{})
	dirty := []byte(`{"messages":[{"role":"user","content":"token ghp_a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8"}]}`)
	clean := []byte(`{"messages":[{"role":"user","content":"hello world https://github.com/adeci/raidho"}]}`)

	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(id int64) {
			defer wg.Done()
			for range 50 {
				r1, err := s.ScrubJSON(id, Redact, dirty)
				if err != nil || !r1.Changed || r1.Hits != 1 {
					t.Errorf("dirty scrub failed: %+v %v", r1, err)
					return
				}
				r2, err := s.ScrubJSON(id, Redact, clean)
				if err != nil || r2.Changed || r2.Hits != 0 {
					t.Errorf("clean scrub failed: %+v %v", r2, err)
					return
				}
				r3, err := s.ScrubText(id, Redact, dirty)
				if err != nil || !r3.Changed || r3.Hits != 1 {
					t.Errorf("text scrub failed: %+v %v", r3, err)
					return
				}
			}
		}(int64(g + 1))
	}
	wg.Wait()
}
