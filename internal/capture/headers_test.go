package capture

import (
	"net/http"
	"reflect"
	"testing"
)

func TestSanitizeHeaders(t *testing.T) {
	in := http.Header{
		"Authorization":             []string{"Bearer secret-token"},
		"authorization":             []string{"Bearer lower-secret"},
		"Proxy-Authorization":       []string{"Basic c2VjcmV0"},
		"X-Api-Key":                 []string{"sk-ant-secret"},
		"x-api-key":                 []string{"sk-ant-lower"},
		"Cookie":                    []string{"session=abc"},
		"Set-Cookie":                []string{"session=xyz; HttpOnly"},
		"Anthropic-Organization-Id": []string{"org-123"},
		"OPENAI-ORGANIZATION":       []string{"org-456"},
		"Content-Type":              []string{"application/json"},
		"Anthropic-Beta":            []string{"interleaved-thinking-2025-05-14"},
		"User-Agent":                []string{"claude-cli/2.1.325"},
	}

	clean := SanitizeHeaders(in)
	for _, forbidden := range []string{
		"Authorization", "authorization", "Proxy-Authorization",
		"X-Api-Key", "x-api-key", "Cookie", "Set-Cookie",
		"Anthropic-Organization-Id", "OPENAI-ORGANIZATION",
	} {
		if _, exists := clean[forbidden]; exists {
			t.Fatalf("sensitive header %q was not stripped", forbidden)
		}
	}

	if got := clean.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}
	if got := clean.Get("Anthropic-Beta"); got != "interleaved-thinking-2025-05-14" {
		t.Fatalf("Anthropic-Beta = %q", got)
	}

	// Mutating output must not mutate input, and vice versa.
	clean["Content-Type"][0] = "text/plain"
	if in["Content-Type"][0] != "application/json" {
		t.Fatal("SanitizeHeaders aliased input slice")
	}

	// Encode/decode round-trip.
	enc, codec, err := encodeHeaders(in)
	if err != nil {
		t.Fatalf("encodeHeaders: %v", err)
	}
	dec, err := decodeHeaders(enc, codec)
	if err != nil {
		t.Fatalf("decodeHeaders: %v", err)
	}
	want := http.Header{
		"Content-Type":   []string{"application/json"},
		"Anthropic-Beta": []string{"interleaved-thinking-2025-05-14"},
		"User-Agent":     []string{"claude-cli/2.1.325"},
	}
	if !reflect.DeepEqual(dec, want) {
		t.Fatalf("round-trip headers mismatch:\ngot:  %#v\nwant: %#v", dec, want)
	}

	// Empty/nil headers round-trip cleanly.
	encNil, codecNil, err := encodeHeaders(nil)
	if err != nil {
		t.Fatalf("encodeHeaders(nil): %v", err)
	}
	decNil, err := decodeHeaders(encNil, codecNil)
	if err != nil || len(decNil) != 0 {
		t.Fatalf("decodeHeaders(nil) = %#v, %v", decNil, err)
	}
}
