package upstream

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/usage"
)

// Action is what the router does after a non-2xx upstream response.
type Action int

const (
	// Return hands the response to the client and leaves the account alone.
	Return Action = iota
	// AuthRejected forces one refresh and one retry on the same account. If
	// that is rejected too, the account is marked auth_error and the request
	// fails over.
	AuthRejected
	// CoolAccount cools the account until Until and fails over.
	CoolAccount
	// CoolModel cools the model on this account until Until and fails over.
	CoolModel
	// Overloaded and Transient fail over and leave the account alone.
	Overloaded
	Transient
)

func (a Action) String() string {
	switch a {
	case Return:
		return "return"
	case AuthRejected:
		return "auth_rejected"
	case CoolAccount:
		return "cool_account"
	case CoolModel:
		return "cool_model"
	case Overloaded:
		return "overloaded"
	case Transient:
		return "transient"
	}
	return "action(" + strconv.Itoa(int(a)) + ")"
}

type Outcome struct {
	Action Action
	Until  time.Time
}

// Classify holds the rules that need no kind-specific knowledge. Kinds fall
// back to it.
func Classify(status int, h http.Header, body []byte, now time.Time) Outcome {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return Outcome{Action: AuthRejected}
	case strings.EqualFold(strings.TrimSpace(h.Get("X-Should-Retry")), "false"):
		return Outcome{Action: Return}
	case status == http.StatusTooManyRequests:
		if until, ok := RetryAfter(h, now); ok {
			return Outcome{Action: CoolAccount, Until: until}
		}
		return Outcome{Action: Return}
	case status == 529 || status == http.StatusServiceUnavailable || usage.IsOverloadCode(usage.ErrorCode(body)):
		return Outcome{Action: Overloaded}
	case status >= 500:
		return Outcome{Action: Transient}
	}
	return Outcome{Action: Return}
}

const maxRetryAfter = 366 * 24 * time.Hour

// RetryAfter reads delay seconds or an HTTP date. It reports false when the
// header is absent, malformed, not in the future, or more than 366 days out.
func RetryAfter(h http.Header, now time.Time) (time.Time, bool) {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return time.Time{}, false
	}
	if secs, err := strconv.ParseFloat(v, 64); err == nil {
		if math.IsNaN(secs) || math.IsInf(secs, 0) || secs <= 0 || secs > maxRetryAfter.Seconds() {
			return time.Time{}, false
		}
		return now.Add(time.Duration(secs * float64(time.Second))), true
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) && t.Sub(now) <= maxRetryAfter {
		return t.UTC(), true
	}
	return time.Time{}, false
}
