package upstreamtest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

type Clock struct {
	mu sync.Mutex
	t  time.Time
}

func NewClock(t time.Time) *Clock { return &Clock{t: t} }

func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *Clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// Kind forwards to BaseURL with the account's access token. On a 429,
// X-Test-Window "shared" cools the account and "model" the model, until
// X-Test-Reset in unix seconds. Quota reads X-Test-Used as a fraction of one
// shared window.
type Kind struct {
	KindName string
	Serves   []upstream.Format
	BaseURL  string
	Provider string
	Gate     func(*upstream.Request) error
	// ModelList is what Models returns unless OnModels is set.
	ModelList []upstream.Model

	mu        sync.Mutex
	refreshes int
	// OnRefresh replaces the default refresh, which issues "<old>+".
	OnRefresh func(upstream.Credentials) (upstream.Credentials, error)
	// OnFetchQuota answers the usage endpoint; nil means not reported.
	OnFetchQuota func(*upstream.Account) (*upstream.Quota, error)
	OnModels     func(*upstream.Account) ([]upstream.Model, error)
	models       int
}

func (k *Kind) Name() string               { return k.KindName }
func (k *Kind) Kind() upstream.Kind        { return upstream.Kind(k.KindName) }
func (k *Kind) Formats() []upstream.Format { return k.Serves }
func (k *Kind) PriceProvider() string      { return k.Provider }
func (k *Kind) LoginStart(context.Context) (*upstream.Login, error) {
	return &upstream.Login{URL: "https://login.test/authorize?state=s1", State: "s1"}, nil
}

func (k *Kind) Admit(r *upstream.Request) error {
	if k.Gate != nil {
		return k.Gate(r)
	}
	return nil
}

func (k *Kind) Models(_ context.Context, acct *upstream.Account) ([]upstream.Model, error) {
	k.mu.Lock()
	k.models++
	f := k.OnModels
	k.mu.Unlock()
	if f != nil {
		return f(acct)
	}
	return k.ModelList, nil
}

func (k *Kind) ModelCalls() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.models
}

func (k *Kind) Prepare(ctx context.Context, r *upstream.Request, acct *upstream.Account) (*http.Request, error) {
	target := k.BaseURL + r.Path
	if r.Query != "" {
		target += "?" + r.Query
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(r.Body))
	if err != nil {
		return nil, err
	}
	req.Header = r.Header.Clone()
	req.Header.Set("Authorization", "Bearer "+acct.AccessToken)
	return req, nil
}

func (k *Kind) Classify(status int, h http.Header, body []byte, now time.Time) upstream.Outcome {
	if status == http.StatusTooManyRequests {
		reset, _ := strconv.ParseInt(h.Get("X-Test-Reset"), 10, 64)
		switch h.Get("X-Test-Window") {
		case "shared":
			return upstream.Outcome{Action: upstream.CoolAccount, Until: time.Unix(reset, 0)}
		case "model":
			return upstream.Outcome{Action: upstream.CoolModel, Until: time.Unix(reset, 0)}
		}
	}
	return upstream.Classify(status, h, body, now)
}

func (k *Kind) Quota(h http.Header, now time.Time) *upstream.Quota {
	used, err := strconv.ParseFloat(h.Get("X-Test-Used"), 64)
	if err != nil {
		return nil
	}
	reset, _ := strconv.ParseInt(h.Get("X-Test-Reset"), 10, 64)
	return &upstream.Quota{
		ObservedAt: now,
		Windows:    []upstream.Window{{Name: "5h", Used: used, ResetsAt: time.Unix(reset, 0), Shared: true}},
	}
}

// LoginFinish accepts the code "good#s1".
func (k *Kind) LoginFinish(_ context.Context, l *upstream.Login, code string) (*upstream.Enrollment, error) {
	if code != "good#"+l.State {
		return nil, fmt.Errorf("bad code %q", code)
	}
	return &upstream.Enrollment{
		Credentials: upstream.Credentials{AccessToken: "at-new", RefreshToken: "rt-new", ExpiresAt: time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)},
		Label:       "new@example.com", Plan: "max",
	}, nil
}

func (k *Kind) Refresh(_ context.Context, c upstream.Credentials) (upstream.Credentials, error) {
	k.mu.Lock()
	k.refreshes++
	f := k.OnRefresh
	k.mu.Unlock()
	if f != nil {
		return f(c)
	}
	return upstream.Credentials{AccessToken: c.AccessToken + "+", RefreshToken: c.RefreshToken + "+", ExpiresAt: c.ExpiresAt.Add(8 * time.Hour)}, nil
}

func (k *Kind) Refreshes() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.refreshes
}

func (k *Kind) FetchQuota(_ context.Context, acct *upstream.Account) (*upstream.Quota, error) {
	if k.OnFetchQuota == nil {
		return nil, errors.New("no usage endpoint")
	}
	return k.OnFetchQuota(acct)
}

func JSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

var _ upstream.OAuth = (*Kind)(nil)

// Static hides k's OAuth methods and quota.
func Static(k *Kind) upstream.Upstream { return staticKind{k} }

type staticKind struct{ upstream.Upstream }

func (staticKind) Kind() upstream.Kind                          { return upstream.KindStatic }
func (staticKind) Quota(http.Header, time.Time) *upstream.Quota { return nil }
