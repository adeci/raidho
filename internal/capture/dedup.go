package capture

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

const (
	// MaxAttachmentBytes caps inline base64 payloads stored verbatim;
	// larger ones become $omitted_attachment placeholders.
	MaxAttachmentBytes = 8 << 20

	blobKindEnvelope     = "envelope"
	blobKindRawRequest   = "raw_request"
	blobKindSystem       = "system"
	blobKindInstructions = "instructions"
	blobKindTool         = "tool"
	blobKindMessage      = "message"
	blobKindInput        = "input"
	blobKindAttachment   = "attachment"

	maxRehydrateDepth  = 512
	bodyCacheCapacity  = 32
	knownBlobsCapacity = 16384
)

type BlobData struct {
	Kind string
	Data []byte
}

type blobRecord struct {
	hash        [32]byte
	codec       int
	kind        string
	mediaType   string
	rawBytes    int64
	storedBytes int64
	data        []byte
}

type dedupResult struct {
	envelopeHash [32]byte
	blobs        []blobRecord
	blobHashes   [][32]byte
}

// bodyCacheEntry caches recent whole-body SHA-256 -> (envelopeHash, blobHashes)
// on the writer goroutine so retries of large requests skip JSON parsing.
type bodyCacheEntry struct {
	bodyHash     [32]byte
	envelopeHash [32]byte
	blobHashes   [][32]byte
}

type bodyCache struct {
	entries [bodyCacheCapacity]bodyCacheEntry
	index   map[[32]byte]int
	next    int
}

func newBodyCache() *bodyCache {
	return &bodyCache{index: make(map[[32]byte]int, bodyCacheCapacity)}
}

func (c *bodyCache) get(bodyHash [32]byte) ([32]byte, [][32]byte, bool) {
	if c == nil {
		return [32]byte{}, nil, false
	}
	slot, ok := c.index[bodyHash]
	if !ok {
		return [32]byte{}, nil, false
	}
	e := c.entries[slot]
	return e.envelopeHash, e.blobHashes, true
}

func (c *bodyCache) put(bodyHash, envelopeHash [32]byte, blobHashes [][32]byte) {
	if c == nil {
		return
	}
	if slot, exists := c.index[bodyHash]; exists {
		c.entries[slot] = bodyCacheEntry{
			bodyHash:     bodyHash,
			envelopeHash: envelopeHash,
			blobHashes:   blobHashes,
		}
		return
	}
	slot := c.next
	if old := c.entries[slot]; old.blobHashes != nil {
		delete(c.index, old.bodyHash)
	}
	c.entries[slot] = bodyCacheEntry{
		bodyHash:     bodyHash,
		envelopeHash: envelopeHash,
		blobHashes:   blobHashes,
	}
	c.index[bodyHash] = slot
	c.next = (c.next + 1) % bodyCacheCapacity
}

func (c *bodyCache) clear() {
	if c == nil {
		return
	}
	clear(c.index)
	c.entries = [bodyCacheCapacity]bodyCacheEntry{}
	c.next = 0
}

// blobHashCache is a bounded FIFO set of SHA-256 hashes already committed to
// the blobs table, owned exclusively by writerLoop. Hits let dedupRequest skip
// zstd compression and INSERT OR IGNORE round-trips for repeated history blocks.
type blobHashCache struct {
	ring  [knownBlobsCapacity][32]byte
	set   map[[32]byte]struct{}
	count int
	next  int
}

func newBlobHashCache() *blobHashCache {
	return &blobHashCache{set: make(map[[32]byte]struct{}, 256)}
}

func (c *blobHashCache) has(h [32]byte) bool {
	if c == nil {
		return false
	}
	_, ok := c.set[h]
	return ok
}

func (c *blobHashCache) add(h [32]byte) {
	if c == nil {
		return
	}
	if _, exists := c.set[h]; exists {
		return
	}
	if c.count == knownBlobsCapacity {
		delete(c.set, c.ring[c.next])
	} else {
		c.count++
	}
	c.ring[c.next] = h
	c.set[h] = struct{}{}
	c.next = (c.next + 1) % knownBlobsCapacity
}

func (c *blobHashCache) clear() {
	if c == nil {
		return
	}
	clear(c.set)
	c.count = 0
	c.next = 0
}

type blobCollector struct {
	known     *blobHashCache
	byHash    map[[32]byte]int // hash -> index in list, or -1 if already in known
	allHashes [][32]byte       // every unique hash referenced by this request
	list      []blobRecord     // only blobs not in known
}

func newBlobCollector(known *blobHashCache) *blobCollector {
	return &blobCollector{known: known, byHash: make(map[[32]byte]int)}
}

func (bc *blobCollector) add(kind, mediaType string, raw []byte) [32]byte {
	hash := sha256.Sum256(raw)
	if idx, exists := bc.byHash[hash]; exists {
		// Preserve richer mediaType if a duplicate blob was previously added without one.
		if idx >= 0 && bc.list[idx].mediaType == "" && mediaType != "" {
			bc.list[idx].mediaType = mediaType
		}
		return hash
	}
	bc.allHashes = append(bc.allHashes, hash)
	if bc.known != nil && bc.known.has(hash) {
		bc.byHash[hash] = -1
		return hash
	}
	stored, codec := compressBytes(raw)
	stored = nonNilBytes(stored)
	bc.byHash[hash] = len(bc.list)
	bc.list = append(bc.list, blobRecord{
		hash:        hash,
		codec:       codec,
		kind:        kind,
		mediaType:   mediaType,
		rawBytes:    int64(len(raw)),
		storedBytes: int64(len(stored)),
		data:        stored,
	})
	return hash
}

func (bc *blobCollector) hashes() [][32]byte {
	return bc.allHashes
}

func dedupRequest(raw []byte) (dedupResult, error) {
	return dedupRequestWithKnown(raw, nil)
}

func dedupRequestWithKnown(raw []byte, known *blobHashCache) (dedupResult, error) {
	bc := newBlobCollector(known)
	obj, ok := decodeJSONObject(raw)
	if !ok {
		h := bc.add(blobKindRawRequest, "", raw)
		return dedupResult{
			envelopeHash: h,
			blobs:        bc.list,
			blobHashes:   bc.hashes(),
		}, nil
	}

	// Extract inline attachments before hashing each element so shared
	// attachments dedup independently.
	dedupFields := []struct {
		key  string
		kind string
	}{
		{"system", blobKindSystem},
		{"instructions", blobKindInstructions},
		{"tools", blobKindTool},
		{"messages", blobKindMessage},
		{"input", blobKindInput},
	}

	for _, f := range dedupFields {
		val, present := obj[f.key]
		if !present || val == nil {
			continue
		}
		if arr, isArr := val.([]any); isArr {
			for i, elem := range arr {
				if elem == nil {
					continue
				}
				cleaned := extractAttachments(elem, bc)
				b, err := marshalNoEscape(cleaned)
				if err != nil {
					return dedupResult{}, fmt.Errorf("marshal %s[%d]: %w", f.key, i, err)
				}
				h := bc.add(f.kind, "", b)
				arr[i] = blobMarker(h)
			}
			obj[f.key] = arr
			continue
		}
		cleaned := extractAttachments(val, bc)
		b, err := marshalNoEscape(cleaned)
		if err != nil {
			return dedupResult{}, fmt.Errorf("marshal %s: %w", f.key, err)
		}
		h := bc.add(f.kind, "", b)
		obj[f.key] = blobMarker(h)
	}

	envBytes, err := marshalNoEscape(obj)
	if err != nil {
		return dedupResult{}, fmt.Errorf("marshal envelope: %w", err)
	}
	envHash := bc.add(blobKindEnvelope, "", envBytes)
	return dedupResult{
		envelopeHash: envHash,
		blobs:        bc.list,
		blobHashes:   bc.hashes(),
	}, nil
}

func decodeJSONObject(raw []byte) (map[string]any, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, false
	}
	return obj, true
}

func blobMarker(h [32]byte) map[string]any {
	return map[string]any{
		"$blob": hex.EncodeToString(h[:]),
	}
}

func stringBlobMarker(h [32]byte) map[string]any {
	return map[string]any{
		"$blob": hex.EncodeToString(h[:]),
		"$as":   "string",
	}
}

func omittedAttachmentMarker(blockType, mediaType string, payload []byte) map[string]any {
	sum := sha256.Sum256(payload)
	return map[string]any{
		"$omitted_attachment": true,
		"type":                blockType,
		"media_type":          mediaType,
		"bytes":               len(payload),
		"sha256":              hex.EncodeToString(sum[:]),
	}
}

func extractAttachments(v any, bc *blobCollector) any {
	switch x := v.(type) {
	case map[string]any:
		if replaced, handled := tryExtractAttachment(x, bc); handled {
			return replaced
		}
		for k, val := range x {
			x[k] = extractAttachments(val, bc)
		}
		return x
	case []any:
		for i, elem := range x {
			x[i] = extractAttachments(elem, bc)
		}
		return x
	default:
		return v
	}
}

func tryExtractAttachment(m map[string]any, bc *blobCollector) (any, bool) {
	typ, _ := m["type"].(string)
	switch typ {
	case "image", "document":
		// Anthropic Messages: {"type":"image"|"document","source":{"type":"base64","media_type":"...","data":"..."}}
		src, ok := m["source"].(map[string]any)
		if !ok {
			return nil, false
		}
		if srcType, _ := src["type"].(string); srcType != "base64" {
			return nil, false
		}
		data, ok := src["data"].(string)
		if !ok || data == "" {
			return nil, false
		}
		mediaType, _ := src["media_type"].(string)
		if len(data) > MaxAttachmentBytes {
			return omittedAttachmentMarker(typ, mediaType, []byte(data)), true
		}
		h := bc.add(blobKindAttachment, mediaType, []byte(data))
		src["data"] = stringBlobMarker(h)
		return m, true

	case "image_url":
		// OpenAI Chat: {"type":"image_url","image_url":{"url":"data:<mime>;base64,<b64>"}}
		iu, ok := m["image_url"].(map[string]any)
		if !ok {
			return nil, false
		}
		urlStr, ok := iu["url"].(string)
		if !ok {
			return nil, false
		}
		mediaType, payload, isData := parseBase64DataURL(urlStr)
		if !isData || payload == "" {
			return nil, false
		}
		if len(payload) > MaxAttachmentBytes {
			return omittedAttachmentMarker(typ, mediaType, []byte(payload)), true
		}
		h := bc.add(blobKindAttachment, mediaType, []byte(urlStr))
		iu["url"] = stringBlobMarker(h)
		return m, true

	case "input_image":
		// OpenAI Responses: {"type":"input_image","image_url":"data:<mime>;base64,<b64>"}
		// (also tolerates nested {"image_url":{"url":"data:..."}}).
		if urlStr, ok := m["image_url"].(string); ok {
			mediaType, payload, isData := parseBase64DataURL(urlStr)
			if !isData || payload == "" {
				return nil, false
			}
			if len(payload) > MaxAttachmentBytes {
				return omittedAttachmentMarker(typ, mediaType, []byte(payload)), true
			}
			h := bc.add(blobKindAttachment, mediaType, []byte(urlStr))
			m["image_url"] = stringBlobMarker(h)
			return m, true
		}
		if iu, ok := m["image_url"].(map[string]any); ok {
			if urlStr, ok := iu["url"].(string); ok {
				mediaType, payload, isData := parseBase64DataURL(urlStr)
				if !isData || payload == "" {
					return nil, false
				}
				if len(payload) > MaxAttachmentBytes {
					return omittedAttachmentMarker(typ, mediaType, []byte(payload)), true
				}
				h := bc.add(blobKindAttachment, mediaType, []byte(urlStr))
				iu["url"] = stringBlobMarker(h)
				return m, true
			}
		}
		return nil, false

	case "input_file":
		// OpenAI Responses: {"type":"input_file","file_data":"data:<mime>;base64,<b64>" | "<raw-base64>"}
		fd, ok := m["file_data"].(string)
		if !ok || fd == "" {
			return nil, false
		}
		mediaType, payload, isData := parseBase64DataURL(fd)
		if !isData {
			payload = fd
			mediaType = inferFileMediaType(m)
		}
		if len(payload) > MaxAttachmentBytes {
			return omittedAttachmentMarker(typ, mediaType, []byte(payload)), true
		}
		h := bc.add(blobKindAttachment, mediaType, []byte(fd))
		m["file_data"] = stringBlobMarker(h)
		return m, true
	}
	return nil, false
}

// parseBase64DataURL parses "data:[<mediatype>][;...];base64,<payload>".
func parseBase64DataURL(s string) (mediaType, payload string, ok bool) {
	if len(s) < len("data:;base64,") {
		return "", "", false
	}
	if !strings.EqualFold(s[:5], "data:") {
		return "", "", false
	}
	comma := strings.IndexByte(s, ',')
	if comma < 0 {
		return "", "", false
	}
	meta := s[5:comma]
	lowerMeta := strings.ToLower(meta)
	idx := strings.Index(lowerMeta, ";base64")
	if idx < 0 {
		return "", "", false
	}
	after := idx + len(";base64")
	if after < len(lowerMeta) && lowerMeta[after] != ';' {
		return "", "", false
	}
	mt := strings.TrimSpace(meta[:idx])
	if semi := strings.IndexByte(mt, ';'); semi >= 0 {
		mt = strings.TrimSpace(mt[:semi])
	}
	return mt, s[comma+1:], true
}

func inferFileMediaType(m map[string]any) string {
	if mt, ok := m["media_type"].(string); ok && mt != "" {
		return mt
	}
	fn, _ := m["filename"].(string)
	switch strings.ToLower(filepath.Ext(fn)) {
	case ".pdf":
		return "application/pdf"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".txt":
		return "text/plain"
	case ".json":
		return "application/json"
	case ".csv":
		return "text/csv"
	default:
		return ""
	}
}

// RehydrateRequest expands $blob markers in envelope using blobs.
// Non-JSON raw_request envelopes are wrapped in {"raw": "..."}.
func RehydrateRequest(envelopeKind string, envelope []byte, blobs map[[32]byte]BlobData) (json.RawMessage, error) {
	if envelopeKind == blobKindRawRequest {
		if len(envelope) == 0 {
			return nil, nil
		}
		trimmed := bytes.TrimSpace(envelope)
		if len(trimmed) > 0 && json.Valid(trimmed) {
			return json.RawMessage(trimmed), nil
		}
		wrapped, err := marshalNoEscape(map[string]any{"raw": string(envelope)})
		if err != nil {
			return nil, err
		}
		return json.RawMessage(wrapped), nil
	}

	dec := json.NewDecoder(bytes.NewReader(envelope))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return nil, fmt.Errorf("decode request envelope: %w", err)
	}
	resolved, err := rehydrateValue(root, blobs, 0)
	if err != nil {
		return nil, err
	}
	out, err := marshalNoEscape(resolved)
	if err != nil {
		return nil, fmt.Errorf("encode rehydrated request: %w", err)
	}
	return json.RawMessage(out), nil
}

func rehydrateValue(v any, blobs map[[32]byte]BlobData, depth int) (any, error) {
	if depth > maxRehydrateDepth {
		return nil, fmt.Errorf("rehydrate depth exceeded %d", maxRehydrateDepth)
	}
	switch x := v.(type) {
	case map[string]any:
		if resolved, matched, err := tryResolveBlobMarker(x, blobs, depth); matched || err != nil {
			return resolved, err
		}
		for k, val := range x {
			r, err := rehydrateValue(val, blobs, depth+1)
			if err != nil {
				return nil, err
			}
			x[k] = r
		}
		return x, nil
	case []any:
		for i, elem := range x {
			r, err := rehydrateValue(elem, blobs, depth+1)
			if err != nil {
				return nil, err
			}
			x[i] = r
		}
		return x, nil
	default:
		return v, nil
	}
}

func tryResolveBlobMarker(m map[string]any, blobs map[[32]byte]BlobData, depth int) (any, bool, error) {
	hexHash, ok := m["$blob"].(string)
	if !ok || len(hexHash) != 64 {
		return nil, false, nil
	}
	asString := len(m) == 2 && m["$as"] == "string"
	if len(m) != 1 && !asString {
		return nil, false, nil
	}
	h, ok := decodeHexHash(hexHash)
	if !ok {
		return nil, false, nil
	}
	blob, found := blobs[h]
	if !found {
		// Leave unknown $blob objects intact so literal user data is never corrupted.
		return nil, false, nil
	}
	if asString || blob.Kind == blobKindAttachment {
		return string(blob.Data), true, nil
	}
	dec := json.NewDecoder(bytes.NewReader(blob.Data))
	dec.UseNumber()
	var nested any
	if err := dec.Decode(&nested); err != nil {
		return nil, true, fmt.Errorf("decode blob %s: %w", hexHash, err)
	}
	resolved, err := rehydrateValue(nested, blobs, depth+1)
	if err != nil {
		return nil, true, err
	}
	return resolved, true, nil
}

func decodeHexHash(s string) ([32]byte, bool) {
	var h [32]byte
	if len(s) != 64 {
		return h, false
	}
	n, err := hex.Decode(h[:], []byte(s))
	if err != nil || n != 32 {
		return h, false
	}
	return h, true
}
