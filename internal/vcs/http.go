package vcs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/model"
)

const (
	userAgent       = "drover"
	maxErrBody      = 500
	maxCacheEntries = 512
	maxRespBody     = 32 << 20
)

// APIError is a non-2xx response from a code host API.
type APIError struct {
	Method string
	Path   string // request path (no host, no credentials)
	Status int
	Body   string // truncated response body
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Body)
}

// RateLimitError means the host refused the request because a rate limit was
// hit. Reset is when the caller may retry.
type RateLimitError struct {
	Method string
	Path   string
	Status int
	Reset  time.Time
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("%s %s: rate limited (HTTP %d), retry after %s",
		e.Method, e.Path, e.Status, e.Reset.UTC().Format(time.RFC3339))
}

// IsRateLimit reports whether err is (or wraps) a *RateLimitError and returns it.
func IsRateLimit(err error) (*RateLimitError, bool) {
	var rl *RateLimitError
	ok := errors.As(err, &rl)
	return rl, ok
}

// HTTPStatus returns the HTTP status of an *APIError in err's chain, or 0.
func HTTPStatus(err error) int {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Status
	}
	var rl *RateLimitError
	if errors.As(err, &rl) {
		return rl.Status
	}
	return 0
}

type cacheEntry struct {
	etag   string
	body   []byte
	header http.Header
}

// apiClient is a small JSON-over-HTTP helper with ETag caching for GETs.
// Conditional requests answered with 304 do not count against GitHub's rate
// limit, which matters because the engine polls every ~30s.
type apiClient struct {
	base string
	hc   *http.Client
	auth func(*http.Request)

	mu    sync.Mutex
	cache map[string]cacheEntry
}

func newAPIClient(base string, auth func(*http.Request)) *apiClient {
	return &apiClient{
		base:  strings.TrimRight(base, "/"),
		hc:    &http.Client{Timeout: 60 * time.Second},
		auth:  auth,
		cache: map[string]cacheEntry{},
	}
}

// url resolves a path (or absolute URL, e.g. a pagination link) against base.
func (c *apiClient) url(p string) string {
	if strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://") {
		return p
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return c.base + p
}

// do performs a request. in (if non-nil) is JSON-encoded; out (if non-nil)
// receives the decoded JSON response. Returns the response headers.
func (c *apiClient) do(ctx context.Context, method, p string, in, out any) (http.Header, error) {
	body, hdr, err := c.raw(ctx, method, p, in, nil)
	if err != nil {
		return hdr, err
	}
	if out != nil && len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, out); err != nil {
			return hdr, fmt.Errorf("%s %s: decode response: %w", method, safePath(c.url(p)), err)
		}
	}
	return hdr, nil
}

// raw performs a request and returns the raw body. GETs use the ETag cache.
func (c *apiClient) raw(ctx context.Context, method, p string, in any, extra http.Header) ([]byte, http.Header, error) {
	u := c.url(p)
	var rd io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, vs := range extra {
		for _, v := range vs {
			req.Header.Set(k, v)
		}
	}
	if c.auth != nil {
		c.auth(req)
	}
	cacheable := method == http.MethodGet
	var cached cacheEntry
	var haveCached bool
	if cacheable {
		c.mu.Lock()
		cached, haveCached = c.cache[u]
		c.mu.Unlock()
		if haveCached && cached.etag != "" {
			req.Header.Set("If-None-Match", cached.etag)
		}
	}

	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("%s %s: %w", method, safePath(u), scrubURLError(err))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRespBody))
	if err != nil {
		return nil, resp.Header, fmt.Errorf("%s %s: read body: %w", method, safePath(u), err)
	}

	if resp.StatusCode == http.StatusNotModified && haveCached {
		return cached.body, cached.header, nil
	}
	if rl := rateLimitFrom(resp); rl != nil {
		rl.Method, rl.Path = method, safePath(u)
		return nil, resp.Header, rl
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, resp.Header, &APIError{Method: method, Path: safePath(u), Status: resp.StatusCode, Body: truncate(string(data), maxErrBody)}
	}
	if cacheable {
		if et := resp.Header.Get("ETag"); et != "" {
			c.mu.Lock()
			if len(c.cache) >= maxCacheEntries {
				for k := range c.cache { // evict an arbitrary entry
					delete(c.cache, k)
					break
				}
			}
			c.cache[u] = cacheEntry{etag: et, body: data, header: resp.Header.Clone()}
			c.mu.Unlock()
		}
	}
	return data, resp.Header, nil
}

func rateLimitFrom(resp *http.Response) *RateLimitError {
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
		return nil
	}
	now := time.Now()
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(ra)); err == nil {
			return &RateLimitError{Status: resp.StatusCode, Reset: now.Add(time.Duration(n) * time.Second)}
		}
		if t, err := http.ParseTime(ra); err == nil {
			return &RateLimitError{Status: resp.StatusCode, Reset: t}
		}
	}
	if resp.Header.Get("X-RateLimit-Remaining") == "0" {
		reset := now.Add(time.Minute)
		if n, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil && n > 0 {
			reset = time.Unix(n, 0)
		}
		return &RateLimitError{Status: resp.StatusCode, Reset: reset}
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return &RateLimitError{Status: resp.StatusCode, Reset: now.Add(time.Minute)}
	}
	return nil
}

// safePath strips scheme, host, userinfo and query from a URL for error messages.
func safePath(u string) string {
	pu, err := url.Parse(u)
	if err != nil {
		return "<url>"
	}
	return pu.Path
}

// scrubURLError removes the URL (which may carry a query) from *url.Error.
func scrubURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	// avoid cutting a UTF-8 sequence in half
	cut := n
	for cut > 0 && cut < len(s) && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}

// truncateTail keeps the last n bytes of s.
func truncateTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	start := len(s) - n
	for start < len(s) && s[start]&0xC0 == 0x80 {
		start++
	}
	return "…" + s[start:]
}

// aggregateChecks computes the overall state from individual checks.
//
//	failure: any completed check concluded failure/timed_out/cancelled/action_required
//	pending: any check not completed
//	success: at least one check and all ok (success/neutral/skipped)
//	none:    no checks at all
func aggregateChecks(checks []model.Check) string {
	if len(checks) == 0 {
		return model.CheckNone
	}
	pending := false
	for _, c := range checks {
		if c.Status != "completed" {
			pending = true
			continue
		}
		switch {
		case c.Conclusion == "success" || c.Conclusion == "neutral" || c.Conclusion == "skipped":
		case c.Conclusion == "" || c.Conclusion == "stale":
			pending = true // no verdict yet; never treat as success
		default:
			return model.CheckFailure
		}
	}
	if pending {
		return model.CheckPending
	}
	return model.CheckSuccess
}

func isFailedConclusion(c string) bool {
	switch c {
	case "failure", "timed_out", "cancelled", "action_required", "startup_failure":
		return true
	}
	return false
}

// quote formats text as a markdown blockquote (first maxLines lines).
func quote(author, text string, maxLines int) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) > maxLines {
		lines = append(lines[:maxLines], "…")
	}
	var b strings.Builder
	if author != "" {
		fmt.Fprintf(&b, "> @%s wrote:\n", author)
	}
	for _, l := range lines {
		b.WriteString("> ")
		b.WriteString(l)
		b.WriteString("\n")
	}
	return b.String()
}
