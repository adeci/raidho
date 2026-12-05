package proxy

import (
	"encoding/json"
	"net/http"

	"github.com/adeci/raidho/internal/ledger"
	"github.com/adeci/raidho/internal/upstream"
)

const (
	codeInvalidKey      = "invalid_api_key"
	codeKeyCap          = "key_inflight_cap"
	codeBodyTooLarge    = "body_too_large"
	codeInvalidBody     = "invalid_body"
	codeUnknownModel    = "model_not_found"
	codeModelNotAllowed = "model_not_allowed"
	codeGate            = "client_not_allowed"
	codeClientFallback  = ledger.ClientFallback
	codeSaturated       = "pool_saturated"
	codeNoAccount       = "no_account"
	codeUnreachable     = "upstream_unreachable"
	codeNetwork         = "network_error"
	codeRefreshFailed   = "refresh_failed"
	codePrepareFailed   = "prepare_failed"
	codeSecretBlocked   = "secret_blocked"
	codeScrubError      = "scrub_error"
)

// The "raidho:" prefix lets clients tell router errors from upstream ones.
func writeError(w http.ResponseWriter, f upstream.Format, status int, code, message string) {
	message = "raidho: " + message
	var body any
	if f == upstream.Messages {
		body = map[string]any{
			"type":  "error",
			"error": map[string]string{"type": anthropicType(status), "message": message},
		}
	} else {
		body = map[string]any{
			"error": map[string]any{"message": message, "type": openAIType(status), "param": nil, "code": code},
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func anthropicType(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	}
	return "api_error"
}

func openAIType(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusForbidden:
		return "permission_error"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status >= 500:
		return "server_error"
	}
	return "invalid_request_error"
}
