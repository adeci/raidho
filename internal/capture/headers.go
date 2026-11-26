package capture

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

var strippedHeaders = map[string]bool{
	"authorization":             true,
	"proxy-authorization":       true,
	"x-api-key":                 true,
	"cookie":                    true,
	"set-cookie":                true,
	"anthropic-organization-id": true,
	"openai-organization":       true,
}

// SanitizeHeaders clones h without credential, session, or organization headers.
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
