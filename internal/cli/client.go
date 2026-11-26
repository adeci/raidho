package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// unaryTimeout bounds normal request/response CLI commands. Streaming (live)
// and device-code login approval stay untimed.
var unaryTimeout = 60 * time.Second

type client struct {
	base  string
	token string // empty unless the command is an admin one
	http  *http.Client
}

func newClient(base, token string) *client {
	dial := &net.Dialer{Timeout: 10 * time.Second}
	return &client{
		base:  strings.TrimRight(base, "/"),
		token: token,
		http: &http.Client{
			Transport: &http.Transport{
				DialContext:         dial.DialContext,
				TLSHandshakeTimeout: 10 * time.Second,
				Proxy:               http.ProxyFromEnvironment,
			},
		},
	}
}

type apiError struct {
	status int
	msg    string
}

func (e *apiError) Error() string { return e.msg }

func (c *client) send(parentCtx, reqCtx context.Context, method, path string, body any, accept string) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, c.base+path, rd)
	if err != nil {
		return nil, fmt.Errorf("bad server URL %q: %w", c.base, err)
	}
	req.Header.Set("Accept", accept)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ue, ok := errors.AsType[*url.Error](err); ok {
			err = ue.Err
		}
		if parentCtx.Err() != nil {
			return nil, parentCtx.Err()
		}
		return nil, fmt.Errorf("cannot reach %s: %w", c.base, err)
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, readError(resp)
	}
	return resp, nil
}

// readError falls back to the HTTP status when the body is not the API's
// error JSON, such as a proxy's error page.
func readError(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var e struct {
		Error string `json:"error"`
	}
	msg := resp.Status
	if json.Unmarshal(data, &e) == nil && e.Error != "" {
		msg = e.Error
	}
	if resp.StatusCode == http.StatusUnauthorized && !strings.Contains(msg, "TOKEN") {
		msg += " (check RAIDHO_ADMIN_TOKEN)"
	}
	return &apiError{status: resp.StatusCode, msg: msg}
}

func (c *client) call(ctx context.Context, method, path string, body, out any) (json.RawMessage, error) {
	reqCtx := ctx
	if unaryTimeout > 0 {
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithTimeout(ctx, unaryTimeout)
		defer cancel()
	}
	return c.doCall(ctx, reqCtx, method, path, body, out)
}

// callLong skips unaryTimeout for long-blocking endpoints such as device-code
// login approval and model/price refreshes.
func (c *client) callLong(ctx context.Context, method, path string, body, out any) (json.RawMessage, error) {
	return c.doCall(ctx, ctx, method, path, body, out)
}

func (c *client) doCall(parentCtx, reqCtx context.Context, method, path string, body, out any) (json.RawMessage, error) {
	resp, err := c.send(parentCtx, reqCtx, method, path, body, "application/json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		if parentCtx.Err() != nil {
			return nil, parentCtx.Err()
		}
		return nil, fmt.Errorf("read answer of %s %s: %w", method, path, err)
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return nil, fmt.Errorf("unexpected answer from %s %s: %w", method, path, err)
		}
	}
	return data, nil
}

func (c *client) openStream(ctx context.Context, path, accept string) (io.ReadCloser, error) {
	resp, err := c.send(ctx, ctx, http.MethodGet, path, nil, accept)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

type event struct {
	name string
	data []byte
}

func (c *client) stream(ctx context.Context, path string, fn func(event) error) error {
	resp, err := c.send(ctx, ctx, http.MethodGet, path, nil, "text/event-stream")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	var ev event
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if len(ev.data) > 0 {
				if err := fn(ev); err != nil {
					return err
				}
			}
			ev = event{}
		case strings.HasPrefix(line, ":"):
		case strings.HasPrefix(line, "event:"):
			ev.name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			if len(ev.data) > 0 {
				ev.data = append(ev.data, '\n')
			}
			ev.data = append(ev.data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")...)
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("live stream: %w", err)
	}
	return errStreamEnded
}

var errStreamEnded = errors.New("the server ended the stream")
