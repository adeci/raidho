package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/adeci/raidho/internal/capture"
	"github.com/adeci/raidho/internal/ledger"
	"github.com/adeci/raidho/internal/live"
	"github.com/adeci/raidho/internal/metrics"
	"github.com/adeci/raidho/internal/pool"
	"github.com/adeci/raidho/internal/prices"
	"github.com/adeci/raidho/internal/upstream"
	"github.com/adeci/raidho/internal/usage"
)

type result struct {
	status          int
	report          usage.Report
	ttft            time.Duration
	output          bool // ttft is set
	respHeader      http.Header
	respContentType string
	stream          bool
	respBody        []byte
	respRawBytes    int64
	respTruncated   bool
}

func (p *Proxy) shouldCapture(rq *request) bool {
	return p.Capture != nil && rq.key.Capture && rq.route != upstream.RouteCountTokens
}

// attempt retries once on the same account after a 401/403 and a successful
// forced refresh. done means a response went to the client; otherwise failed
// is the upstream response to fall back on, if one arrived.
func (p *Proxy) attempt(w http.ResponseWriter, r *http.Request, rq *request, pick pool.Pick, ureq *upstream.Request) (done bool, failed *response) {
	up := pick.Upstream
	_, oauth := up.(upstream.OAuth)
	refreshed := false
	var nextAcct *upstream.Account
	for {
		if r.Context().Err() != nil {
			return true, nil
		}
		start, liveID := p.begin(rq, pick)
		fail := func(status int, outcome, code string) {
			p.finish(rq, pick, start, liveID, result{
				status: status,
				report: usage.Report{Outcome: outcome, ErrorCode: code},
				stream: rq.stream,
			})
		}
		var acct upstream.Account
		if nextAcct != nil {
			acct, nextAcct = *nextAcct, nil
		} else {
			var err error
			acct, err = p.Pool.Account(r.Context(), pick.Key)
			if err != nil {
				fail(0, usage.UpstreamError, codeRefreshFailed)
				return false, nil
			}
		}
		ctx, cancel := context.WithCancel(r.Context())
		out, err := up.Prepare(ctx, ureq, &acct)
		if err != nil {
			cancel()
			p.Log.Error("prepare upstream request", "upstream", up.Name(), "err", err)
			fail(0, usage.UpstreamError, codePrepareFailed)
			return false, nil
		}
		resp, err := p.Client.Do(out)
		if err != nil {
			cancel()
			if r.Context().Err() != nil {
				fail(0, usage.ClientClosed, "")
				return true, nil
			}
			fail(0, usage.UpstreamError, codeNetwork)
			return false, nil
		}
		if q := up.Quota(resp.Header, p.Now()); q != nil {
			p.Pool.ObserveQuota(pick.Key, q, false)
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			p.Pool.CommitBinding(pick.Key, rq.session, rq.key.ID)
			res := p.relay(w, r, rq, resp, start, liveID)
			cancel()
			if rep := res.report; rep.Outcome == usage.Failed && !rep.SawOutput && isAvoidableStreamError(rep.ErrorCode) {
				p.Pool.Avoid(pick.Key, rq.session, p.Now().Add(avoidFor))
			}
			p.finish(rq, pick, start, liveID, res)
			return true, nil
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		if readErr != nil {
			resp.Body.Close()
			cancel()
			outcome, code := usage.UpstreamError, codeNetwork
			if r.Context().Err() != nil {
				outcome, code = usage.ClientClosed, ""
			}
			res := result{
				status:          resp.StatusCode,
				report:          usage.Report{Outcome: outcome, ErrorCode: code},
				respHeader:      resp.Header,
				respContentType: resp.Header.Get("Content-Type"),
				stream:          rq.stream,
			}
			if p.shouldCapture(rq) {
				res.respBody = body
				res.respRawBytes = int64(len(body))
			}
			p.finish(rq, pick, start, liveID, res)
			return outcome == usage.ClientClosed, nil
		}
		now := p.Now()
		outcome := up.Classify(resp.StatusCode, resp.Header, body, now)
		res := result{
			status:          resp.StatusCode,
			report:          usage.Report{Outcome: usage.Failed, ErrorCode: usage.ErrorCode(body)},
			respHeader:      resp.Header,
			respContentType: resp.Header.Get("Content-Type"),
			stream:          rq.stream,
		}
		if outcome.Action == upstream.Return {
			var reader io.Reader = io.MultiReader(bytes.NewReader(body), resp.Body)
			var bodyTap *capture.BodyTap
			if p.shouldCapture(rq) {
				bodyTap = capture.NewBodyTap(capture.DefaultMaxResponseBytes)
				_, _ = bodyTap.Write(body)
				reader = io.MultiReader(bytes.NewReader(body), io.TeeReader(resp.Body, bodyTap))
			}
			writeUpstream(w, resp.StatusCode, resp.Header, reader)
			resp.Body.Close()
			cancel()
			if bodyTap != nil {
				res.respBody = bodyTap.Bytes()
				res.respRawBytes = bodyTap.RawBytes()
				res.respTruncated = bodyTap.Truncated()
			}
			p.finish(rq, pick, start, liveID, res)
			return true, nil
		}
		resp.Body.Close()
		cancel()
		if p.shouldCapture(rq) {
			res.respBody = body
			res.respRawBytes = int64(len(body))
			res.respTruncated = len(body) >= maxErrorBody
		}
		p.finish(rq, pick, start, liveID, res)
		kept := &response{status: resp.StatusCode, header: resp.Header, body: body}

		switch outcome.Action {
		case upstream.AuthRejected:
			if oauth && !refreshed {
				if r.Context().Err() != nil {
					return true, nil
				}
				refreshed = true
				if refreshedAcct, err := p.Pool.ForceRefresh(r.Context(), pick.Key, acct.AccessToken); err == nil {
					nextAcct = &refreshedAcct
					continue
				}
				// A failed refresh has already marked the account auth_error
				// if the issuer rejected it; other errors change nothing.
				return false, kept
			}
			if refreshed {
				p.Metrics.Drift("auth_rejected_after_refresh")
			}
			p.Pool.MarkAuthError(pick.Key)
		case upstream.CoolAccount:
			var retryAfter time.Time
			if ra, ok := upstream.RetryAfter(resp.Header, now); ok {
				if outcome.Until.After(ra) {
					retryAfter = ra
				} else {
					retryAfter = outcome.Until
				}
			}
			p.Pool.CoolAccount(pick.Key, outcome.Until, retryAfter)
		case upstream.CoolModel:
			p.Pool.CoolModel(pick.Key, ureq.Model, outcome.Until)
		}
		return false, kept
	}
}

func isAvoidableStreamError(code string) bool {
	if usage.IsOverloadCode(code) {
		return true
	}
	switch strings.ToLower(code) {
	case "rate_limit_exceeded", "usage_limit_reached", "insufficient_quota", "server_error", "service_unavailable":
		return true
	}
	return false
}

func (p *Proxy) relay(w http.ResponseWriter, r *http.Request, rq *request, resp *http.Response, start time.Time, liveID int64) result {
	defer resp.Body.Close()
	copyResponseHeaders(w.Header(), resp.Header)
	// ChatGPT streams events as text/plain.
	rawCT := resp.Header.Get("Content-Type")
	ct := strings.ToLower(strings.TrimSpace(rawCT))
	stream := strings.HasPrefix(ct, "text/event-stream") || rq.stream && !strings.HasPrefix(ct, "application/json")
	if stream {
		w.Header().Set("X-Accel-Buffering", "no") // nginx must pass events on as they come
	}
	w.WriteHeader(resp.StatusCode)
	rc := http.NewResponseController(w)
	tap := usage.NewTap(dialect(rq.route), stream)
	var bodyTap *capture.BodyTap
	if p.shouldCapture(rq) {
		bodyTap = capture.NewBodyTap(capture.DefaultMaxResponseBytes)
	}
	res := result{
		status:          resp.StatusCode,
		respHeader:      resp.Header,
		respContentType: rawCT,
		stream:          stream,
	}
	buf := make([]byte, 32<<10)
	end := usage.EOF
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			tap.Write(buf[:n])
			if bodyTap != nil {
				_, _ = bodyTap.Write(buf[:n])
			}
			if !res.output && tap.SawOutput() {
				res.output, res.ttft = true, p.Now().Sub(start)
				p.Live.Output(liveID, res.ttft)
			}
			if _, werr := w.Write(buf[:n]); werr != nil {
				end = usage.ClientGone
				break
			}
			if stream {
				if ferr := rc.Flush(); ferr != nil && !errors.Is(ferr, http.ErrNotSupported) {
					end = usage.ClientGone
					break
				}
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			end = usage.UpstreamBroke
			if r.Context().Err() != nil {
				end = usage.ClientGone
			}
			break
		}
	}
	if bodyTap != nil {
		res.respBody = bodyTap.Bytes()
		res.respRawBytes = bodyTap.RawBytes()
		res.respTruncated = bodyTap.Truncated()
	}
	res.report = tap.Report(end)
	if rq.route == upstream.RouteCountTokens {
		res.report.Tokens = usage.Tokens{}
	} else if stream && res.report.Outcome == usage.Completed && !res.report.Tokens.Known() {
		p.Metrics.Drift("stream_without_usage")
	}
	return res
}

func dialect(r upstream.Route) usage.Dialect {
	switch r.Format() {
	case upstream.Responses:
		return usage.Responses
	case upstream.Chat:
		return usage.Chat
	}
	return usage.Anthropic
}

func (p *Proxy) begin(rq *request, pick pool.Pick) (time.Time, int64) {
	start := p.Now()
	id := p.Live.Start(live.Entry{
		RequestID: rq.id, TS: start, Key: rq.key.Name, Client: rq.client, Route: string(rq.route),
		Stream: rq.stream, Model: rq.model, Upstream: pick.Key.Upstream, Account: pick.Alias,
		Sticky: string(pick.Sticky), ScrubHits: rq.scrubHits, ScrubAction: rq.scrubAction,
	})
	return start, id
}

func (p *Proxy) finish(rq *request, pick pool.Pick, start time.Time, liveID int64, res result) {
	rep := res.report
	row := ledger.Row{
		RequestID: rq.id, TS: start, KeyID: rq.key.ID, Session: rq.session, Route: rq.route,
		Upstream: pick.Key.Upstream, AccountID: pick.Key.Account, Model: rq.model,
		Status: res.status, Outcome: rep.Outcome, ErrorCode: rep.ErrorCode, Tier: rep.Tier,
		Duration: p.Now().Sub(start), Sticky: string(pick.Sticky), Tokens: rep.Tokens,
		CostMicros: p.Cost(pick.Key.Upstream, rq.model, rq.route, rep.Tier, rep.Tokens),
		ScrubHits:  rq.scrubHits, ScrubRules: rq.scrubRules,
	}
	if res.output {
		row.TTFT = new(res.ttft.Milliseconds())
	}
	p.record(rq, row, liveID, pick.Alias)
	if p.shouldCapture(rq) {
		var ttftMS int64
		if row.TTFT != nil {
			ttftMS = *row.TTFT
		}
		// Enqueue calls capture.Options.OnDrop (wired to Metrics.CaptureDropped)
		// whenever the queue is full or closed, so drops are counted once.
		p.Capture.Enqueue(capture.Pending{
			TS:              start,
			RequestID:       rq.id,
			KeyID:           rq.key.ID,
			KeyName:         rq.key.Name,
			Route:           string(rq.route),
			Format:          string(rq.route.Format()),
			Model:           rq.model,
			Upstream:        pick.Key.Upstream,
			Account:         pick.Alias,
			StickyKey:       rq.session,
			Stream:          res.stream,
			Status:          res.status,
			Outcome:         rep.Outcome,
			ErrorCode:       rep.ErrorCode,
			TTFTMS:          ttftMS,
			DurationMS:      row.Duration.Milliseconds(),
			InTok:           usage.Val(rep.Tokens.Input),
			CacheReadTok:    usage.Val(rep.Tokens.CacheRead),
			CacheWriteTok:   usage.Val(rep.Tokens.CacheWrite) + usage.Val(rep.Tokens.CacheWriteLong),
			OutTok:          usage.Val(rep.Tokens.Output),
			ReasoningTok:    usage.Val(rep.Tokens.Reasoning),
			CostMicros:      usage.Val(row.CostMicros),
			ReqHeaders:      rq.header,
			ReqBody:         rq.body,
			RespHeaders:     res.respHeader,
			RespContentType: res.respContentType,
			RespBody:        res.respBody,
			RespRawBytes:    res.respRawBytes,
			RespTruncated:   res.respTruncated,
			ScrubHits:       rq.scrubHits,
			ScrubRules:      rq.scrubRules,
		})
	}
}

func (p *Proxy) reject(w http.ResponseWriter, rq *request, status int, code, message string) {
	// A client is told that a model its key may not use is not found: Codex
	// retries any other code. The ledger keeps the difference.
	wire := code
	if code == codeModelNotAllowed {
		wire = codeUnknownModel
	}
	writeError(w, rq.route.Format(), status, wire, message)
	p.record(rq, ledger.Row{
		RequestID: rq.id, TS: rq.start, KeyID: rq.key.ID, Session: rq.session, Route: rq.route,
		Model: rq.model, Status: status, Outcome: ledger.Rejected, ErrorCode: code,
		Duration: p.Now().Sub(rq.start), ScrubHits: rq.scrubHits, ScrubRules: rq.scrubRules,
	}, 0, "")
}

func (p *Proxy) record(rq *request, row ledger.Row, liveID int64, alias string) {
	if err := p.Ledger.Insert(context.Background(), row); err != nil {
		p.Log.Error("write ledger row", "request_id", row.RequestID, "err", err)
	}
	entry := live.Entry{
		ID: liveID, RequestID: row.RequestID, TS: row.TS, Key: rq.key.Name, Client: rq.client,
		Route: string(row.Route), Stream: rq.stream, Model: row.Model, Upstream: row.Upstream,
		Account: alias, Sticky: row.Sticky, Status: row.Status, Outcome: row.Outcome,
		ErrorCode: row.ErrorCode, DurationMS: row.Duration.Milliseconds(), TTFTMS: row.TTFT, Tokens: row.Tokens,
		CostMicros: row.CostMicros, ScrubHits: rq.scrubHits, ScrubAction: rq.scrubAction,
	}
	p.Live.End(entry)

	p.Metrics.Inc(metrics.Attempts, "upstream", row.Upstream, "outcome", row.Outcome)
	t := row.Tokens
	for class, n := range map[string]*int64{
		"input": t.Input, "cache_read": t.CacheRead, "cache_write": t.CacheWrite,
		"cache_write_long": t.CacheWriteLong, "output": t.Output,
	} {
		if n != nil {
			p.Metrics.Add(metrics.Tokens, float64(*n), "upstream", row.Upstream, "class", class)
		}
	}
	if row.CostMicros != nil {
		p.Metrics.Add(metrics.CostMicros, float64(*row.CostMicros), "upstream", row.Upstream)
	}
	args := []any{
		"request_id", row.RequestID, "key", rq.key.Name, "route", string(row.Route),
		"upstream", row.Upstream, "account", alias, "model", row.Model, "status", row.Status,
		"outcome", row.Outcome, "error_code", row.ErrorCode, "duration_ms", row.Duration.Milliseconds(),
	}
	if row.ScrubHits > 0 {
		args = append(args, "scrub_hits", row.ScrubHits, "scrub_action", rq.scrubAction, "scrub_rules", sortedRuleNames(row.ScrubRules))
	}
	p.Log.Info("attempt", args...)
}

// Cost is the API-equivalent cost in micro-USD, or nil while unknown. It is
// also used by ledger.Reprice when a price appears later. model is the id as
// the client named it.
func (p *Proxy) Cost(upstreamName, model string, route upstream.Route, tier string, t usage.Tokens) *int64 {
	u, ok := p.Pool.Upstream(upstreamName)
	if !ok || !t.Known() {
		return nil
	}
	if u.Kind() == upstream.KindStatic {
		model = strings.TrimPrefix(prices.Normalize(model), upstreamName+"/")
	}
	price, ok := p.Catalog.Price(upstreamName, model)
	if !ok {
		return nil
	}
	return new(price.Cost(route.Format(), tier, t))
}
