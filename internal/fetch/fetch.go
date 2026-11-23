// Package fetch is a small HTTP helper with retries and backoff, shared by
// the index, proxy, repo-mapping, and GitHub stages.
package fetch

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

const userAgent = "godecay/0.1 (COSC 445 course project; Go module decay study)"

// Client is safe for concurrent use.
var Client = &http.Client{Timeout: 30 * time.Second}

// Response is the outcome of a Get after retries.
type Response struct {
	Status int
	Body   []byte
	Header http.Header
}

// Get fetches url, retrying on network errors, 429, and 5xx responses.
// Any other status (including 404/410) is returned without error so callers
// can treat "not found" as data rather than failure.
func Get(ctx context.Context, url string, header map[string]string) (*Response, error) {
	const maxAttempts = 5
	backoff := time.Second
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", userAgent)
		for k, v := range header {
			req.Header.Set(k, v)
		}
		resp, err := Client.Do(req)
		if err == nil {
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
			resp.Body.Close()
			if readErr == nil && resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
				return &Response{Status: resp.StatusCode, Body: body, Header: resp.Header}, nil
			}
			if readErr != nil {
				lastErr = readErr
			} else {
				lastErr = fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
				if s := resp.Header.Get("Retry-After"); s != "" {
					if secs, convErr := strconv.Atoi(s); convErr == nil && secs > 0 && secs < 300 {
						backoff = time.Duration(secs) * time.Second
					}
				}
			}
		} else {
			lastErr = err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if attempt < maxAttempts {
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			backoff *= 2
		}
	}
	return nil, lastErr
}
