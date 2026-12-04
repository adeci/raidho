package capture

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func decodeCanonical(t *testing.T, raw []byte) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("decodeCanonical: %v\nraw=%s", err, string(raw))
	}
	return v
}

func roundTripDedup(t *testing.T, raw []byte) (dedupResult, json.RawMessage) {
	t.Helper()
	res, err := dedupRequest(raw)
	if err != nil {
		t.Fatalf("dedupRequest: %v", err)
	}
	blobs := make(map[[32]byte]BlobData, len(res.blobs))
	for _, b := range res.blobs {
		dec, err := decompressBytes(b.data, b.codec)
		if err != nil {
			t.Fatalf("decompress blob %s: %v", b.kind, err)
		}
		blobs[b.hash] = BlobData{Kind: b.kind, Data: dec}
	}
	env := blobs[res.envelopeHash]
	rehydrated, err := RehydrateRequest(env.Kind, env.Data, blobs)
	if err != nil {
		t.Fatalf("RehydrateRequest: %v", err)
	}
	return res, rehydrated
}

func TestDedupRoundTripClaudeCodeFixture(t *testing.T) {
	for _, name := range []string{"interactive-main.json", "pi-shaped.json"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join("..", "upstream", "claude", "testdata", "gate", name)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read fixture %s: %v", path, err)
			}
			var wrapper struct {
				Body json.RawMessage `json:"body"`
			}
			if err := json.Unmarshal(data, &wrapper); err != nil {
				t.Fatalf("unmarshal wrapper: %v", err)
			}

			res, rehydrated := roundTripDedup(t, wrapper.Body)

			if bytes.Contains(wrapper.Body, []byte("<system-reminder>")) {
				if !bytes.Contains(rehydrated, []byte("<system-reminder>")) {
					t.Fatal("rehydrated output lost literal <system-reminder>")
				}
				if bytes.Contains(rehydrated, []byte(`\u003c`)) {
					t.Fatal("rehydrated output HTML-escaped '<' to \\u003c")
				}
			}

			want := decodeCanonical(t, wrapper.Body)
			got := decodeCanonical(t, rehydrated)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("semantic round-trip mismatch for %s", name)
			}

			kinds := map[string]int{}
			for _, b := range res.blobs {
				kinds[b.kind]++
			}
			if kinds[blobKindEnvelope] != 1 {
				t.Fatalf("envelope blobs = %d, want 1", kinds[blobKindEnvelope])
			}
			if kinds[blobKindSystem] < 2 {
				t.Fatalf("expected element-level system blobs >= 2, got %d", kinds[blobKindSystem])
			}
			if kinds[blobKindMessage] < 1 {
				t.Fatalf("expected message blobs >= 1, got %d", kinds[blobKindMessage])
			}
		})
	}
}

func TestDedupClaudeCodeInlineAndOmittedAttachments(t *testing.T) {
	smallImg := strings.Repeat("iVBORw0KGgoAAAANSUhEUg==", 20)
	oversizedPDF := strings.Repeat("A", MaxAttachmentBytes+17)
	oversizedSum := sha256.Sum256([]byte(oversizedPDF))
	oversizedHex := hex.EncodeToString(oversizedSum[:])

	reqObj := map[string]any{
		"model":      "claude-opus-5-5",
		"max_tokens": 16384,
		"system": []any{
			map[string]any{"type": "text", "text": "x-anthropic-billing-header: cc_version=2.1.325; cch=abc123;"},
			map[string]any{"type": "text", "text": "<system-reminder>Stable prompt & instructions</system-reminder>", "cache_control": map[string]any{"type": "ephemeral"}},
		},
		"tools": []any{
			map[string]any{"name": "Bash", "description": "Run shell commands", "input_schema": map[string]any{"type": "object"}},
		},
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "text", "text": "<system-reminder>Check screenshot & pdf</system-reminder>"},
					map[string]any{
						"type":        "tool_result",
						"tool_use_id": "toolu_01",
						"content": []any{
							map[string]any{"type": "text", "text": "Screenshot captured:"},
							map[string]any{
								"type": "image",
								"source": map[string]any{
									"type":       "base64",
									"media_type": "image/png",
									"data":       smallImg,
								},
								"cache_control": map[string]any{"type": "ephemeral"},
							},
						},
					},
					map[string]any{
						"type": "document",
						"source": map[string]any{
							"type":       "base64",
							"media_type": "application/pdf",
							"data":       oversizedPDF,
						},
					},
				},
			},
		},
	}

	raw, err := marshalNoEscape(reqObj)
	if err != nil {
		t.Fatal(err)
	}
	res, rehydrated := roundTripDedup(t, raw)

	var attCount int
	for _, b := range res.blobs {
		if b.kind == blobKindAttachment {
			attCount++
			if b.mediaType != "image/png" {
				t.Fatalf("attachment media_type = %q, want image/png", b.mediaType)
			}
			if b.rawBytes != int64(len(smallImg)) {
				t.Fatalf("attachment raw_bytes = %d, want %d", b.rawBytes, len(smallImg))
			}
		}
		if b.rawBytes > MaxAttachmentBytes {
			t.Fatalf("blob of kind %s exceeded MaxAttachmentBytes (%d)", b.kind, b.rawBytes)
		}
	}
	if attCount != 1 {
		t.Fatalf("attachment blob count = %d, want 1", attCount)
	}

	if bytes.Contains(rehydrated, []byte(`\u003c`)) || bytes.Contains(rehydrated, []byte(`\u0026`)) {
		t.Fatalf("rehydrated JSON HTML-escaped characters: %s", string(rehydrated))
	}

	got := decodeCanonical(t, rehydrated).(map[string]any)
	msgs := got["messages"].([]any)
	content := msgs[0].(map[string]any)["content"].([]any)

	toolRes := content[1].(map[string]any)["content"].([]any)
	imgBlock := toolRes[1].(map[string]any)
	if imgBlock["source"].(map[string]any)["data"] != smallImg {
		t.Fatal("small inline base64 image did not round-trip verbatim")
	}
	if imgBlock["cache_control"].(map[string]any)["type"] != "ephemeral" {
		t.Fatal("sibling field cache_control lost on inline attachment")
	}

	omitted := content[2].(map[string]any)
	if omitted["$omitted_attachment"] != true {
		t.Fatalf("expected $omitted_attachment=true, got %#v", omitted)
	}
	if omitted["type"] != "document" || omitted["media_type"] != "application/pdf" {
		t.Fatalf("unexpected omitted metadata: %#v", omitted)
	}
	if omitted["bytes"].(json.Number).String() != "8388625" {
		t.Fatalf("omitted bytes = %v, want 8388625", omitted["bytes"])
	}
	if omitted["sha256"] != oversizedHex {
		t.Fatalf("omitted sha256 = %v, want %s", omitted["sha256"], oversizedHex)
	}
}

func TestDedupRoundTripCodexAndChatFixtures(t *testing.T) {
	t.Run("codex_responses", func(t *testing.T) {
		imgDataURL := "data:image/webp;base64," + strings.Repeat("UklGRh4=", 30)
		fileRawB64 := strings.Repeat("JVBERi0xLjQK", 30)
		bigDataURL := "data:image/png;base64," + strings.Repeat("B", MaxAttachmentBytes+1)

		reqObj := map[string]any{
			"model":        "gpt-6-codex",
			"instructions": "You are Codex <coding-agent> & reviewer.",
			"tools": []any{
				map[string]any{"type": "function", "name": "shell", "parameters": map[string]any{"type": "object"}},
			},
			"input": []any{
				map[string]any{
					"role": "user",
					"content": []any{
						map[string]any{"type": "input_text", "text": "Inspect these files"},
						map[string]any{"type": "input_image", "image_url": imgDataURL, "detail": "high"},
						map[string]any{"type": "input_image", "image_url": "https://example.com/keep-http.png"},
						map[string]any{"type": "input_file", "filename": "spec.pdf", "file_data": fileRawB64},
						map[string]any{"type": "input_image", "image_url": bigDataURL},
					},
				},
			},
			"reasoning": map[string]any{"effort": "high"},
			"stream":    true,
		}
		raw, err := marshalNoEscape(reqObj)
		if err != nil {
			t.Fatal(err)
		}
		res, rehydrated := roundTripDedup(t, raw)

		attMediaTypes := map[string]bool{}
		for _, b := range res.blobs {
			if b.kind == blobKindAttachment {
				attMediaTypes[b.mediaType] = true
			}
		}
		if !attMediaTypes["image/webp"] || !attMediaTypes["application/pdf"] {
			t.Fatalf("expected image/webp and application/pdf attachment blobs, got %#v", attMediaTypes)
		}

		got := decodeCanonical(t, rehydrated).(map[string]any)
		content := got["input"].([]any)[0].(map[string]any)["content"].([]any)
		if content[1].(map[string]any)["image_url"] != imgDataURL {
			t.Fatal("input_image data URL did not round-trip verbatim")
		}
		if content[1].(map[string]any)["detail"] != "high" {
			t.Fatal("input_image detail field lost")
		}
		if content[2].(map[string]any)["image_url"] != "https://example.com/keep-http.png" {
			t.Fatal("non-data HTTP image_url was modified")
		}
		if content[3].(map[string]any)["file_data"] != fileRawB64 {
			t.Fatal("input_file raw base64 did not round-trip verbatim")
		}
		if content[4].(map[string]any)["$omitted_attachment"] != true {
			t.Fatalf("oversized input_image not omitted: %#v", content[4])
		}
	})

	t.Run("openai_chat", func(t *testing.T) {
		chatDataURL := "data:image/jpeg;base64," + strings.Repeat("/9j/4AAQ", 30)
		reqObj := map[string]any{
			"model": "grok-4.3",
			"tools": []any{
				map[string]any{"type": "function", "function": map[string]any{"name": "search", "parameters": map[string]any{}}},
			},
			"messages": []any{
				map[string]any{"role": "system", "content": "Follow <rules> & be precise."},
				map[string]any{
					"role": "user",
					"content": []any{
						map[string]any{"type": "text", "text": "What is this?"},
						map[string]any{"type": "image_url", "image_url": map[string]any{"url": chatDataURL, "detail": "low"}},
						map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://cdn.example.com/pic.jpg"}},
					},
				},
			},
			"n":      2,
			"stream": true,
		}
		raw, err := marshalNoEscape(reqObj)
		if err != nil {
			t.Fatal(err)
		}
		res, rehydrated := roundTripDedup(t, raw)

		var attCount int
		for _, b := range res.blobs {
			if b.kind == blobKindAttachment {
				attCount++
				if b.mediaType != "image/jpeg" {
					t.Fatalf("got media_type=%q, want image/jpeg", b.mediaType)
				}
			}
		}
		if attCount != 1 {
			t.Fatalf("expected 1 attachment blob (HTTP URL untouched), got %d", attCount)
		}
		if !reflect.DeepEqual(decodeCanonical(t, rehydrated), decodeCanonical(t, raw)) {
			t.Fatal("chat request semantic round-trip mismatch")
		}
	})
}

func TestDedupEdgeCases(t *testing.T) {
	// Scalar system/input, >2^53 int, and literal user $blob object.
	req := `{"model":"test","big_id":9007199254740993,"system":"plain <sys>","input":"plain <in>","messages":[{"role":"user","content":{"$blob":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}}]}`
	_, rehydrated := roundTripDedup(t, []byte(req))
	if !reflect.DeepEqual(decodeCanonical(t, rehydrated), decodeCanonical(t, []byte(req))) {
		t.Fatalf("edge-case round-trip mismatch:\ngot:  %s\nwant: %s", string(rehydrated), req)
	}

	nonJSON := []byte("{broken json <tag>")
	res, rehydrated := roundTripDedup(t, nonJSON)
	if len(res.blobs) != 1 || res.blobs[0].kind != blobKindRawRequest {
		t.Fatalf("expected single raw_request blob, got %+v", res.blobs)
	}
	if !json.Valid(rehydrated) {
		t.Fatalf("rehydrated non-JSON is not valid JSON: %s", string(rehydrated))
	}
	got := decodeCanonical(t, rehydrated).(map[string]any)
	if got["raw"] != string(nonJSON) {
		t.Fatalf("raw fallback = %q, want %q", got["raw"], string(nonJSON))
	}

	resEmpty, rehEmpty := roundTripDedup(t, nil)
	if len(resEmpty.blobs) != 1 || resEmpty.blobs[0].kind != blobKindRawRequest {
		t.Fatalf("expected single raw_request blob for empty body")
	}
	if rehEmpty != nil {
		t.Fatalf("expected nil rehydrated JSON for empty body, got %s", string(rehEmpty))
	}

	var deep any = "leaf"
	for range 120 {
		deep = map[string]any{"n": deep}
	}
	deepReq, err := marshalNoEscape(map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": deep}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, rehDeep := roundTripDedup(t, deepReq)
	if !reflect.DeepEqual(decodeCanonical(t, rehDeep), decodeCanonical(t, deepReq)) {
		t.Fatal("deeply nested JSON round-trip mismatch")
	}
}

func TestKnownBlobCacheAndDedupWithKnown(t *testing.T) {
	c := newBlobHashCache()
	makeHash := func(i int) [32]byte {
		var h [32]byte
		h[0] = byte(i)
		h[1] = byte(i >> 8)
		h[2] = byte(i >> 16)
		return h
	}
	h0 := makeHash(1)
	if c.has(h0) {
		t.Fatal("empty cache reported hit")
	}
	c.add(h0)
	c.add(h0) // duplicate add must be a no-op
	if !c.has(h0) || c.count != 1 {
		t.Fatalf("after duplicate add: has=%v count=%d, want true/1", c.has(h0), c.count)
	}

	// Fill past capacity and verify FIFO eviction of oldest hashes.
	for i := 2; i <= knownBlobsCapacity+3; i++ {
		c.add(makeHash(i))
	}
	if c.count != knownBlobsCapacity {
		t.Fatalf("count = %d, want %d", c.count, knownBlobsCapacity)
	}
	for i := 1; i <= 3; i++ {
		if c.has(makeHash(i)) {
			t.Fatalf("hash %d should have been evicted", i)
		}
	}
	for i := 4; i <= knownBlobsCapacity+3; i++ {
		if !c.has(makeHash(i)) {
			t.Fatalf("hash %d should still be cached", i)
		}
	}
	c.clear()
	if c.count != 0 || c.next != 0 || c.has(makeHash(knownBlobsCapacity+3)) {
		t.Fatalf("clear did not reset cache: count=%d next=%d", c.count, c.next)
	}

	// Multi-turn dedup with knownBlobs skips compressing repeated history blocks
	// while retaining all hashes for capture_blobs FK references.
	imgData := strings.Repeat("iVBORw0KGgoAAAANSUhEUg==", 20)
	sys := map[string]any{"type": "text", "text": "You are an assistant."}
	tool := map[string]any{"name": "Bash", "description": "Run commands"}
	msg0 := map[string]any{
		"role": "user",
		"content": []any{
			map[string]any{"type": "text", "text": "See image"},
			map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": imgData}},
		},
	}
	msg1 := map[string]any{"role": "assistant", "content": "Got it."}

	turn1, err := marshalNoEscape(map[string]any{
		"model":    "claude-opus-5-5",
		"system":   []any{sys},
		"tools":    []any{tool},
		"messages": []any{msg0},
	})
	if err != nil {
		t.Fatal(err)
	}
	turn2, err := marshalNoEscape(map[string]any{
		"model":    "claude-opus-5-5",
		"system":   []any{sys},
		"tools":    []any{tool},
		"messages": []any{msg0, msg1},
	})
	if err != nil {
		t.Fatal(err)
	}

	known := newBlobHashCache()
	res1, err := dedupRequestWithKnown(turn1, known)
	if err != nil {
		t.Fatal(err)
	}
	if len(res1.blobs) != len(res1.blobHashes) {
		t.Fatalf("turn1 blobs=%d hashes=%d, want equal", len(res1.blobs), len(res1.blobHashes))
	}
	blobStore := make(map[[32]byte]BlobData, len(res1.blobs)+2)
	for _, b := range res1.blobs {
		known.add(b.hash)
		dec, err := decompressBytes(b.data, b.codec)
		if err != nil {
			t.Fatal(err)
		}
		blobStore[b.hash] = BlobData{Kind: b.kind, Data: dec}
	}

	res2, err := dedupRequestWithKnown(turn2, known)
	if err != nil {
		t.Fatal(err)
	}
	full2, err := dedupRequest(turn2)
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.blobHashes) != len(full2.blobHashes) {
		t.Fatalf("turn2 blobHashes=%d, want %d (must keep all FK refs)", len(res2.blobHashes), len(full2.blobHashes))
	}
	if len(res2.blobs) != 2 { // only msg1 + new envelope
		t.Fatalf("turn2 new blobs=%d, want 2 (msg1 + envelope)", len(res2.blobs))
	}
	for _, b := range res2.blobs {
		dec, err := decompressBytes(b.data, b.codec)
		if err != nil {
			t.Fatal(err)
		}
		blobStore[b.hash] = BlobData{Kind: b.kind, Data: dec}
	}
	env2 := blobStore[res2.envelopeHash]
	rehydrated, err := RehydrateRequest(env2.Kind, env2.Data, blobStore)
	if err != nil {
		t.Fatalf("RehydrateRequest(turn2): %v", err)
	}
	if !reflect.DeepEqual(decodeCanonical(t, rehydrated), decodeCanonical(t, turn2)) {
		t.Fatal("turn2 rehydration mismatch with knownBlobs cache")
	}
}
