package capture

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// strippedHeaders lists sensitive request/response headers removed before
// storage (matched case-insensitively).
var strippedHeaders = map[string]bool{
	"authorization":             true,
	"proxy-authorization":       true,
	"x-api-key":                 true,
	"cookie":                    true,
	"set-cookie":                true,
	"anthropic-organization-id": true,
	"openai-organization":       true,
}

// SanitizeHeaders returns a cloned copy of h with credential, session, and
// organization headers removed case-insensitively.
func SanitizeHeaders(h http.Header) http.Header {
	if len(h) == 0 {
		return http.Header{}
	}
	out := make(http.Header, len(h))
	for k, vals := range h {
		if strippedHeaders[strings.ToLower(k)] {
			continue
		}
		out[k] = slices.Clone(vals)
	}
	return out
}

func encodeHeaders(h http.Header) ([]byte, int, error) {
	clean := SanitizeHeaders(h)
	raw, err := marshalNoEscape(clean)
	if err != nil {
		return nil, CodecRaw, fmt.Errorf("marshal headers: %w", err)
	}
	data, codec := compressBytes(raw)
	return nonNilBytes(data), codec, nil
}

func decodeHeaders(data []byte, codec int) (http.Header, error) {
	if len(data) == 0 {
		return http.Header{}, nil
	}
	raw, err := decompressBytes(data, codec)
	if err != nil {
		return nil, fmt.Errorf("decompress headers: %w", err)
	}
	if len(raw) == 0 {
		return http.Header{}, nil
	}
	var h http.Header
	if err := json.Unmarshal(raw, &h); err != nil {
		return nil, fmt.Errorf("unmarshal headers: %w", err)
	}
	if h == nil {
		h = http.Header{}
	}
	return h, nil
}
