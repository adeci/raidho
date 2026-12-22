package proxy

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/capture"
	"github.com/adeci/raidho/internal/catalog"
	"github.com/adeci/raidho/internal/keys"
	"github.com/adeci/raidho/internal/ledger"
	"github.com/adeci/raidho/internal/live"
	"github.com/adeci/raidho/internal/metrics"
	"github.com/adeci/raidho/internal/pool"
	"github.com/adeci/raidho/internal/scrub"
	"github.com/adeci/raidho/internal/upstream"
)

const (
	maxBody      = 64 << 20
	maxErrorBody = 1 << 20
	avoidFor     = 2 * time.Minute
)

type Proxy struct{ Deps }

type Deps struct {
	Pool    *pool.Pool
	Catalog *catalog.Catalog
	Ledger  *ledger.Ledger
	Live    *live.Feed
	Keys    *keys.Keys
	Metrics *metrics.Registry
	Capture *capture.Store
	Scrub   *scrub.Scrubber
	Client  *http.Client
	Log     *slog.Logger
	Now     func() time.Time
}

func New(d Deps) *Proxy { return &Proxy{d} }

func (p *Proxy) Routes(mux *http.ServeMux) {
	logUnauthorized := func(r *http.Request) {
		if p.Log != nil {
			p.Log.Warn("unauthorized request", "path", r.URL.Path, "user_agent", truncateRunes(strings.TrimSpace(r.UserAgent()), 128))
		}
	}
	handle := func(pattern string, route upstream.Route, path string) {
		deny := func(w http.ResponseWriter, r *http.Request) {
			logUnauthorized(r)
			writeError(w, route.Format(), http.StatusUnauthorized, codeInvalidKey, "missing or unknown client key")
		}
		mux.Handle(pattern, p.Keys.Require(deny, p.handler(route, path)))
	}
	handle("POST /v1/messages", upstream.RouteMessages, "/v1/messages")
	handle("POST /messages", upstream.RouteMessages, "/v1/messages")
	handle("POST /v1/messages/count_tokens", upstream.RouteCountTokens, "/v1/messages/count_tokens")
	handle("POST /messages/count_tokens", upstream.RouteCountTokens, "/v1/messages/count_tokens")
	handle("POST /v1/responses", upstream.RouteResponses, "/v1/responses")
	handle("POST /v1/chat/completions", upstream.RouteChat, "/v1/chat/completions")
	denyModels := func(w http.ResponseWriter, r *http.Request) {
		logUnauthorized(r)
		f := upstream.Responses
		if anthropicStyle(r) {
			f = upstream.Messages
		}
		writeError(w, f, http.StatusUnauthorized, codeInvalidKey, "missing or unknown client key")
	}
	mux.Handle("GET /v1/models", p.Keys.Require(denyModels, http.HandlerFunc(p.models)))
}

// modelRow is a catalog entry as an OpenAI model object and an Anthropic one
// at once, so it always carries the fields either kind of client requires.
type modelRow struct {
	catalog.Entry
	Type      string `json:"type"`
	Created   int64  `json:"created"`
	CreatedAt string `json:"created_at"`
}

// models lists what the key may call, without the models an upstream hides
// from its own picker; Anthropic-style clients get only the models they can
// call in their format.
func (p *Proxy) models(w http.ResponseWriter, r *http.Request) {
	key, _ := keys.FromContext(r.Context())
	anthropic := anthropicStyle(r)
	rows := []modelRow{}
	for _, e := range p.Catalog.Entries() {
		if e.Hidden || !key.Allows(e.Upstream, e.UpstreamID) || anthropic && !slices.Contains(e.Formats, upstream.Messages) {
			continue
		}
		// An undated model is dated the epoch.
		rows = append(rows, modelRow{Entry: e, Type: "model", Created: e.Created, CreatedAt: cmp.Or(e.CreatedAt, "1970-01-01T00:00:00Z")})
	}
	list := map[string]any{"object": "list", "data": rows, "has_more": false}
	if len(rows) > 0 {
		list["first_id"], list["last_id"] = rows[0].ID, rows[len(rows)-1].ID
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(list)
}

func anthropicStyle(r *http.Request) bool {
	return r.Header.Get("Anthropic-Version") != "" || r.Header.Get("X-Api-Key") != ""
}

func (p *Proxy) handler(route upstream.Route, path string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, _ := keys.FromContext(r.Context())
		rq := &request{
			id: rand.Text(), route: route, path: path, query: r.URL.RawQuery, key: key,
			client: clientName(r.UserAgent()), start: p.Now(),
		}
		w.Header().Set("X-Raidho-Request-Id", rq.id)
		release, ok := p.Keys.Acquire(key)
		if !ok {
			p.reject(w, rq, http.StatusTooManyRequests, codeKeyCap,
				fmt.Sprintf("key %s already has %d requests in flight", key.Name, key.Cap))
			return
		}
		defer release()

		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
				p.reject(w, rq, http.StatusRequestEntityTooLarge, codeBodyTooLarge, "request body is larger than 64 MiB")
			} else {
				p.reject(w, rq, http.StatusBadRequest, codeInvalidBody, "could not read the request body")
			}
			return
		}
		rq.body, rq.header = body, forwardHeaders(r.Header)
		if err := rq.parseBody(r.Header); err != nil {
			p.reject(w, rq, http.StatusBadRequest, codeInvalidBody, err.Error())
			return
		}
		if rq.model == "" {
			p.reject(w, rq, http.StatusBadRequest, codeInvalidBody, "request body has no model")
			return
		}

		target, found := p.Catalog.Resolve(route.Format(), rq.model)
		if !found {
			p.Catalog.RefreshMiss(r.Context(), route.Format())
			target, found = p.Catalog.Resolve(route.Format(), rq.model)
		}
		u, registered := p.Pool.Upstream(target.Upstream)
		if !found || !registered {
			p.reject(w, rq, http.StatusNotFound, codeUnknownModel,
				fmt.Sprintf("model %q is not served on %s", rq.model, path))
			return
		}
		if !key.Allows(target.Upstream, target.Model) {
			// 404, as for an unknown model: on a 403 harnesses retry, fall
			// back to another provider or blame the login.
			p.reject(w, rq, http.StatusNotFound, codeModelNotAllowed, fmt.Sprintf("key %s may not use %s", key.Name, rq.model))
			return
		}
		if err := u.Admit(rq.upstreamRequest(target.Model)); err != nil {
			if isGatewayHealthProbe(rq) {
				p.answerProbe(w, rq)
				return
			}
			if isDesktopDirectTitle(rq) {
				p.refuseDesktopTitle(w, rq)
				return
			}
			p.reject(w, rq, http.StatusForbidden, codeGate, err.Error())
			return
		}
		if !p.scrubRequest(w, rq) {
			return
		}
		ureq := rq.upstreamRequest(target.Model)
		p.serve(w, r, rq, target, ureq)
	})
}

func (p *Proxy) scrubRequest(w http.ResponseWriter, rq *request) bool {
	if rq.key.Scrub == "" || rq.key.Scrub == string(scrub.Off) {
		return true
	}
	if p.Scrub == nil {
		p.Metrics.ScrubRequest("error")
		w.Header().Set("X-Should-Retry", "false")
		p.reject(w, rq, http.StatusBadRequest, codeScrubError, "secret scrubber is not configured")
		return false
	}
	mode := scrub.Mode(rq.key.Scrub)
	res, err := p.Scrub.ScrubJSON(rq.key.ID, mode, rq.body)
	if err != nil {
		p.Metrics.ScrubRequest("error")
		w.Header().Set("X-Should-Retry", "false")
		p.reject(w, rq, http.StatusBadRequest, codeScrubError, "could not inspect request body")
		return false
	}
	if res.Hits == 0 {
		p.Metrics.ScrubRequest("clean")
		return true
	}
	if mode == scrub.Block || len(res.Unrewritable) > 0 {
		rq.scrubHits = res.Hits
		rq.scrubRules = res.RuleCounts
		rq.scrubAction = "block"
		p.Metrics.ScrubRequest("block")
		p.Metrics.ScrubRedactions("block", res.Hits)
		w.Header().Set("X-Should-Retry", "false")
		rules := sortedRuleNames(res.RuleCounts)
		msg := fmt.Sprintf("blocked %d secret(s) (%s) [request_id=%s]", res.Hits, strings.Join(rules, ", "), rq.id)
		if len(res.Unrewritable) > 0 && mode == scrub.Redact {
			msg = fmt.Sprintf("blocked %d secret(s) in unrewritable field(s) (%s) [request_id=%s]", res.Hits, strings.Join(rules, ", "), rq.id)
		}
		p.reject(w, rq, http.StatusBadRequest, codeSecretBlocked, msg)
		return false
	}
	rq.body = res.Body
	rq.scrubHits = res.Hits
	rq.scrubRules = res.RuleCounts
	rq.scrubAction = "redact"
	p.Metrics.ScrubRequest("redact")
	p.Metrics.ScrubRedactions("redact", res.Hits)
	w.Header().Set("X-Raidho-Scrubbed", strconv.Itoa(res.Hits))
	return true
}

func sortedRuleNames(counts map[string]int) []string {
	if len(counts) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(counts))
}

// serve tries each account at most once. When all fail, the last upstream
// response goes to the client.
func (p *Proxy) serve(w http.ResponseWriter, r *http.Request, rq *request, target pool.Target, ureq *upstream.Request) {
	tried := map[pool.Key]bool{}
	var last *response
	for {
		if r.Context().Err() != nil {
			return
		}
		pick, err := p.Pool.Select(target, rq.session, rq.key.ID, tried)
		if err != nil {
			switch sat, saturated := errors.AsType[*pool.SaturatedError](err); {
			case last != nil:
				last.write(w)
			case len(tried) > 0:
				p.reject(w, rq, http.StatusBadGateway, codeUnreachable, "no upstream answered")
			case saturated:
				wait := retryAfter(sat.Until, p.Now())
				w.Header().Set("Retry-After", strconv.Itoa(wait))
				p.reject(w, rq, http.StatusTooManyRequests, codeSaturated,
					fmt.Sprintf("every account that serves %s is cooling; retry in %d s", rq.model, wait))
			default:
				w.Header().Set("X-Should-Retry", "false")
				p.reject(w, rq, http.StatusServiceUnavailable, codeNoAccount,
					fmt.Sprintf("no account can serve %s", rq.model))
			}
			return
		}
		tried[pick.Key] = true
		done, failed := p.runAttempt(w, r, rq, pick, ureq)
		if done {
			return
		}
		if failed != nil {
			last = failed
		}
	}
}

func (p *Proxy) runAttempt(w http.ResponseWriter, r *http.Request, rq *request, pick pool.Pick, ureq *upstream.Request) (bool, *response) {
	defer p.Pool.Release(pick.Key)
	return p.attempt(w, r, rq, pick, ureq)
}

// retryAfter is in whole seconds, at least 1.
func retryAfter(t, now time.Time) int {
	return max(1, int(math.Ceil(t.Sub(now).Seconds())))
}
