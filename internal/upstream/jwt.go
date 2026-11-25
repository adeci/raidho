package upstream

import (
	"encoding/base64"
	"encoding/json"
	"strings"
)

// ParseJWTClaims decodes a JWT payload without checking the signature: tokens
// come straight from the issuer over TLS.
func ParseJWTClaims[T any](jwt string) T {
	var zero T
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return zero
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return zero
	}
	var out T
	if json.Unmarshal(payload, &out) != nil {
		return zero
	}
	return out
}
