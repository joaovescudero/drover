package httpapi

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/textutil"
)

const (
	userAgent       = "drover"
	defaultTimeout  = 60 * time.Second
	maxBody         = 32 << 20
	maxErrBody      = 500
	maxCacheEntries = 512
)

type Options struct {
	Auth      func(*http.Request)
	Header    map[string]string
	Timeout   time.Duration
	ETagCache bool
}

type Client struct {
	base   string
	hc     *http.Client
	auth   func(*http.Request)
	header map[string]string
	cache  *etagCache
}

func New(base string, o Options) *Client {
	timeout := o.Timeout
	if timeout == 0 {
		timeout = defaultTimeout
	}
	c := &Client{
		base:   strings.TrimRight(base, "/"),
		hc:     &http.Client{Timeout: timeout},
		auth:   o.Auth,
		header: o.Header,
	}
	if o.ETagCache {
		c.cache = newETagCache(maxCacheEntries)
	}
	return c
}

type APIError struct {
	Method string
	Path   string
	Status int
	Body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Body)
}

func IsStatus(err error, status int) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == status
}

func (c *Client) Do(ctx context.Context, method, path string, in, out any) (http.Header, error) {
	var body io.Reader
	var header map[string]string
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, fmt.Errorf("%s %s: encode request: %w", method, safePath(c.url(path)), err)
		}
		body = bytes.NewReader(b)
		header = map[string]string{"Content-Type": "application/json"}
	}
	raw, h, err := c.send(ctx, method, path, body, header, method == http.MethodGet && c.cache != nil)
	if err != nil {
		return h, err
	}
	return h, c.decode(method, path, raw, out)
}

func (c *Client) Raw(ctx context.Context, method, path string, body io.Reader, header map[string]string) ([]byte, http.Header, error) {
	return c.send(ctx, method, path, body, header, false)
}

func (c *Client) Upload(ctx context.Context, path, field, filename, mime, file string, header map[string]string, out any) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	ph := make(textproto.MIMEHeader)
	ph.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, field, filename))
	if mime == "" {
		mime = "application/octet-stream"
	}
	ph.Set("Content-Type", mime)
	part, err := mw.CreatePart(ph)
	if err != nil {
		return err
	}
	if _, err := part.Write(data); err != nil {
		return err
	}
	if err := mw.Close(); err != nil {
		return err
	}
	hs := map[string]string{"Content-Type": mw.FormDataContentType()}
	for k, v := range header {
		hs[k] = v
	}
	raw, _, err := c.send(ctx, http.MethodPost, path, &buf, hs, false)
	if err != nil {
		return err
	}
	return c.decode(http.MethodPost, path, raw, out)
}

func (c *Client) decode(method, path string, raw []byte, out any) error {
	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s %s: decode response: %w (body: %s)", method, safePath(c.url(path)), err, errBody(raw))
	}
	return nil
}

func origin(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[scheme]
	}
	return scheme + "://" + strings.ToLower(u.Hostname()) + ":" + port
}

func (c *Client) url(p string) string {
	if strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://") {
		return p
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return c.base + p
}

func (c *Client) send(ctx context.Context, method, path string, body io.Reader, header map[string]string, cached bool) ([]byte, http.Header, error) {
	u := c.url(path)
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, nil, fmt.Errorf("%s %s: %w", method, safePath(u), scrubURLError(err))
	}
	if base, err := url.Parse(c.base); err == nil && origin(req.URL) != origin(base) {
		return nil, nil, fmt.Errorf("%s %s: refusing to send credentials to host %q (api host is %q)", method, safePath(u), req.URL.Host, base.Host)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	for k, v := range c.header {
		req.Header.Set(k, v)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	if c.auth != nil {
		c.auth(req)
	}
	var hit cacheEntry
	var haveHit bool
	if cached {
		if hit, haveHit = c.cache.get(u); haveHit {
			req.Header.Set("If-None-Match", hit.etag)
		}
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("%s %s: %w", method, safePath(u), scrubURLError(err))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, resp.Header, fmt.Errorf("%s %s: read response: %w", method, safePath(u), err)
	}
	if resp.StatusCode == http.StatusNotModified && haveHit {
		return hit.body, hit.header, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, resp.Header, &APIError{Method: method, Path: safePath(u), Status: resp.StatusCode, Body: errBody(data)}
	}
	if cached {
		if et := resp.Header.Get("ETag"); et != "" {
			c.cache.put(u, cacheEntry{etag: et, body: data, header: resp.Header.Clone()})
		}
	}
	return data, resp.Header, nil
}

func errBody(b []byte) string { return textutil.Truncate(strings.TrimSpace(string(b)), maxErrBody) }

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

type cacheEntry struct {
	etag   string
	body   []byte
	header http.Header
}

type etagCache struct {
	mu  sync.Mutex
	cap int
	ll  *list.List
	idx map[string]*list.Element
}

type cacheItem struct {
	key   string
	entry cacheEntry
}

func newETagCache(n int) *etagCache {
	return &etagCache{cap: n, ll: list.New(), idx: map[string]*list.Element{}}
}

func (c *etagCache) get(u string) (cacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.idx[u]
	if !ok {
		return cacheEntry{}, false
	}
	c.ll.MoveToFront(el)
	return el.Value.(*cacheItem).entry, true
}

func (c *etagCache) put(u string, e cacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.idx[u]; ok {
		el.Value.(*cacheItem).entry = e
		c.ll.MoveToFront(el)
		return
	}
	if c.ll.Len() >= c.cap {
		if back := c.ll.Back(); back != nil {
			c.ll.Remove(back)
			delete(c.idx, back.Value.(*cacheItem).key)
		}
	}
	c.idx[u] = c.ll.PushFront(&cacheItem{key: u, entry: e})
}
