package vcs

import (
	"bytes"
	"container/list"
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

type APIError struct {
	Method string
	Path   string
	Status int
	Body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Body)
}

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

func IsRateLimit(err error) (*RateLimitError, bool) {
	var rl *RateLimitError
	ok := errors.As(err, &rl)
	return rl, ok
}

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

type apiClient struct {
	base string
	hc   *http.Client
	auth func(*http.Request)

	mu       sync.Mutex
	ll       *list.List
	idx      map[string]*list.Element
	cacheCap int
}

type cacheItem struct {
	key   string
	entry cacheEntry
}

func newAPIClient(base string, auth func(*http.Request)) *apiClient {
	return &apiClient{
		base:     strings.TrimRight(base, "/"),
		hc:       &http.Client{Timeout: 60 * time.Second},
		auth:     auth,
		ll:       list.New(),
		idx:      map[string]*list.Element{},
		cacheCap: maxCacheEntries,
	}
}

func (c *apiClient) cacheGet(u string) (cacheEntry, bool) {
	el, ok := c.idx[u]
	if !ok {
		return cacheEntry{}, false
	}
	c.ll.MoveToFront(el)
	return el.Value.(*cacheItem).entry, true
}

func (c *apiClient) cachePut(u string, e cacheEntry) {
	if el, ok := c.idx[u]; ok {
		el.Value.(*cacheItem).entry = e
		c.ll.MoveToFront(el)
		return
	}
	if c.ll.Len() >= c.cacheCap {
		if back := c.ll.Back(); back != nil {
			c.ll.Remove(back)
			delete(c.idx, back.Value.(*cacheItem).key)
		}
	}
	c.idx[u] = c.ll.PushFront(&cacheItem{key: u, entry: e})
}

func (c *apiClient) url(p string) string {
	if strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://") {
		return p
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return c.base + p
}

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
		cached, haveCached = c.cacheGet(u)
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
			c.cachePut(u, cacheEntry{etag: et, body: data, header: resp.Header.Clone()})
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

func safePath(u string) string {
	pu, err := url.Parse(u)
	if err != nil {
		return "<url>"
	}
	return pu.Path
}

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
	cut := n
	for cut > 0 && cut < len(s) && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}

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
			pending = true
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
