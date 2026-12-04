package upstream

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"

	"github.com/adeci/raidho/internal/usage"
)

// Get sends a GET with headers h and returns the body of a 2xx answer, read
// up to limit bytes.
func Get(ctx context.Context, client *http.Client, url string, h http.Header, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header = h
	status, body, err := do(client, req, limit)
	if err != nil {
		return nil, err
	}
	if status/100 != 2 {
		return nil, StatusError(status, usage.ErrorCode(body))
	}
	return body, nil
}

func Post(ctx context.Context, client *http.Client, url string, h http.Header, body []byte, limit int64) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header = h
	return do(client, req, limit)
}

func do(client *http.Client, req *http.Request, limit int64) (int, []byte, error) {
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, body, nil
}

// HTTPStatusError is returned by Get for non-2xx responses without carrying
// the raw response body.
type HTTPStatusError struct {
	Status int
	Code   string
}

func (e *HTTPStatusError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("status %d", e.Status)
	}
	return fmt.Sprintf("status %d %s", e.Status, e.Code)
}

// StatusError leaves the body out so it never reaches an error or a log.
func StatusError(status int, code string) error {
	return &HTTPStatusError{Status: status, Code: code}
}
