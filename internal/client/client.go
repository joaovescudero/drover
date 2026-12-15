// Package client is a small HTTP client for the control plane API, used by
// workers and the CLI.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

type Client struct {
	Base  string
	Token string
	HTTP  *http.Client
}

func New(base, token string) *Client {
	return &Client{Base: strings.TrimRight(base, "/"), Token: token, HTTP: &http.Client{Timeout: 60 * time.Second}}
}

// StatusError is returned by Do when the server answers with a status >= 300.
type StatusError struct {
	Method, Path string
	Code         int
	Msg          string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s %s: %d %s", e.Method, e.Path, e.Code, e.Msg)
}

// Do sends a request. out may be nil. Returns (false, nil) on 204.
func (c *Client) Do(ctx context.Context, method, path string, in, out any) (bool, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return false, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Base+path, body)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return false, nil
	}
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		json.Unmarshal(data, &e)
		if e.Error == "" {
			e.Error = strings.TrimSpace(string(data))
		}
		return false, &StatusError{Method: method, Path: path, Code: resp.StatusCode, Msg: e.Error}
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return false, err
		}
	}
	return true, nil
}

// GetRaw fetches a non-JSON resource (up to limit bytes) and its headers.
func (c *Client) GetRaw(ctx context.Context, path string, limit int64) ([]byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+path, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		json.Unmarshal(data, &e)
		return nil, nil, fmt.Errorf("GET %s: %d %s", path, resp.StatusCode, e.Error)
	}
	if int64(len(data)) > limit {
		return nil, nil, fmt.Errorf("GET %s: response larger than %d bytes", path, limit)
	}
	return data, resp.Header, nil
}

// Download streams a binary resource into dst and returns its headers. It
// has no overall timeout of its own (large files on slow links): bound it
// with ctx.
func (c *Client) Download(ctx context.Context, path string, dst io.Writer) (http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	hc := *c.HTTP
	hc.Timeout = 0
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var e struct {
			Error string `json:"error"`
		}
		json.Unmarshal(data, &e)
		return nil, &StatusError{Method: http.MethodGet, Path: path, Code: resp.StatusCode, Msg: e.Error}
	}
	n, err := io.Copy(dst, resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.ContentLength >= 0 && n != resp.ContentLength {
		return nil, fmt.Errorf("GET %s: got %d of %d bytes", path, n, resp.ContentLength)
	}
	return resp.Header, nil
}

// ProjectsSource is GET /api/projects/source: the external source of project
// configs (Configured=false when server.yaml has none).
func (c *Client) ProjectsSource(ctx context.Context) (protocol.ProjectsSourceStatus, error) {
	var st protocol.ProjectsSourceStatus
	_, err := c.Do(ctx, http.MethodGet, "/api/projects/source", nil, &st)
	return st, err
}

// RefreshProjects is POST /api/projects/refresh: the server syncs the source
// and reloads every project now. A failed sync comes back in LastError (the
// last good version stays in use). The sync may take the source's timeout, so
// the client's own timeout is lifted: bound it with ctx.
func (c *Client) RefreshProjects(ctx context.Context) (protocol.ProjectsSourceStatus, error) {
	hc := *c.HTTP
	hc.Timeout = 0
	cc := *c
	cc.HTTP = &hc
	var st protocol.ProjectsSourceStatus
	_, err := cc.Do(ctx, http.MethodPost, "/api/projects/refresh", nil, &st)
	return st, err
}
