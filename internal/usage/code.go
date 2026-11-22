package usage

import (
	"encoding/json"
	"strings"
)

const maxCodeLen = 64

// SanitizeCode keeps free-form upstream text out of logs and the ledger.
func SanitizeCode(raw string) string {
	var b strings.Builder
	for _, c := range raw {
		if b.Len() == maxCodeLen {
			break
		}
		if c < 0x80 && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
			b.WriteRune(c)
		}
	}
	return b.String()
}

func ErrorCode(body []byte) string {
	var v struct {
		Error json.RawMessage `json:"error"`
		Code  any             `json:"code"`
		Type  string          `json:"type"`
	}
	if json.Unmarshal(body, &v) != nil {
		return ""
	}
	if code := objectCode(v.Error); code != "" {
		return code
	}
	return codeOrType(v.Code, v.Type)
}

func objectCode(raw json.RawMessage) string {
	var e struct {
		Code any    `json:"code"`
		Type string `json:"type"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &e) != nil {
		return ""
	}
	return codeOrType(e.Code, e.Type)
}

func codeOrType(code any, typ string) string {
	if s, ok := code.(string); ok && SanitizeCode(s) != "" {
		return SanitizeCode(s)
	}
	return SanitizeCode(typ)
}

func IsOverloadCode(code string) bool {
	code = strings.ToLower(code)
	return code == "slow_down" || strings.Contains(code, "overload") || strings.Contains(code, "capacity")
}
