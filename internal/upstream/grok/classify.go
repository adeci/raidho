package grok

import (
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

const (
	// creditsFallback is how long an account out of credits rests when the
	// error names no time. The quota poll of cooling accounts ends the rest
	// early or extends it to the end of the credits' period.
	creditsFallback = 30 * time.Minute
	modelCooldown   = time.Hour
)

// outOfCredits are phrases of the errors api.x.ai sends when the account's
// credits or spending limit are used up or it has no subscription, as omp and
// hermes-agent record them: as 403, sometimes as 429.
var outOfCredits = []string{"spending-limit", "spending limit", "out of credits", "out of available resources", "grok subscription"}

// Classify follows the codex kind, adapted to api.x.ai's {"code", "error"}
// bodies. A rejected token comes as 400 "Incorrect API key". A 403 is about
// the account's credits or the request, not the token, so it forces no
// refresh (omp, hermes-agent).
func (*Grok) Classify(status int, h http.Header, body []byte, now time.Time) upstream.Outcome {
	text := strings.ToLower(string(body))
	switch {
	case status == http.StatusBadRequest && strings.Contains(text, "incorrect api key"):
		return upstream.Outcome{Action: upstream.AuthRejected}
	case (status == http.StatusForbidden || status == http.StatusTooManyRequests) &&
		slices.ContainsFunc(outOfCredits, func(s string) bool { return strings.Contains(text, s) }):
		until := now.Add(creditsFallback)
		if after, ok := upstream.RetryAfter(h, now); ok && after.After(until) {
			until = after
		}
		return upstream.Outcome{Action: upstream.CoolAccount, Until: until}
	case status == http.StatusNotFound && strings.Contains(text, "does not have access to it"):
		// Only listed models are routed, so this account's plan lacks it.
		return upstream.Outcome{Action: upstream.CoolModel, Until: now.Add(modelCooldown)}
	case status == http.StatusForbidden:
		// Any other 403 goes to the client: a refresh cannot help, and
		// failing over would repeat a request that may have been refused
		// for its content on every account.
		return upstream.Outcome{Action: upstream.Return}
	}
	return upstream.Classify(status, h, body, now)
}
