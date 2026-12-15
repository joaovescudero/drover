package tracker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"strings"
	"time"
)

// maxErrBody caps how much of a response body is echoed in errors.
const maxErrBody = 500

// apiClient is a tiny JSON-over-HTTP helper shared by tracker adapters.
// auth decorates each request with credentials; it is never included in
// error messages.
type apiClient struct {
	base string
	http *http.Client
	auth func(*http.Request)
	// extra headers sent with every request
	headers map[string]string
}

// httpError is returned for non-2xx responses.
type httpError struct {
	Method string
	Path   string
	Status int
	Body   string
}

func (e *httpError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Body)
}

func isStatus(err error, code int) bool {
	he, ok := err.(*httpError)
	return ok && he.Status == code
}

func newAPIClient(base string, auth func(*http.Request), headers map[string]string) *apiClient {
	return &apiClient{
		base:    strings.TrimRight(base, "/"),
		http:    &http.Client{Timeout: 60 * time.Second},
		auth:    auth,
		headers: headers,
	}
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// uploadFile POSTs a local file as multipart/form-data (field `field`) with
// extra per-request headers and decodes a JSON response into out.
func (c *apiClient) uploadFile(ctx context.Context, path, field, filename, mime, file string, headers map[string]string, out any) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, field, filename))
	if mime == "" {
		mime = "application/octet-stream"
	}
	h.Set("Content-Type", mime)
	part, err := mw.CreatePart(h)
	if err != nil {
		return err
	}
	part.Write(data)
	if err := mw.Close(); err != nil {
		return err
	}
	hs := map[string]string{"Content-Type": mw.FormDataContentType()}
	for k, v := range headers {
		hs[k] = v
	}
	return c.send(ctx, http.MethodPost, path, &buf, hs, out)
}

// do sends a request to base+path (or an absolute URL) with an optional JSON
// body and decodes a JSON response into out (if non-nil).
func (c *apiClient) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	var hs map[string]string
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		body = bytes.NewReader(b)
		hs = map[string]string{"Content-Type": "application/json"}
	}
	return c.send(ctx, method, path, body, hs, out)
}

func (c *apiClient) send(ctx context.Context, method, path string, body io.Reader, reqHeaders map[string]string, out any) error {
	url := path
	if !strings.HasPrefix(path, "http://") && !strings.HasPrefix(path, "https://") {
		url = c.base + path
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	for k, v := range reqHeaders {
		req.Header.Set(k, v)
	}
	if c.auth != nil {
		c.auth(req)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// url.Error contains only the URL, which never carries credentials.
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return fmt.Errorf("%s %s: read response: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &httpError{Method: method, Path: path, Status: resp.StatusCode, Body: truncate(string(raw), maxErrBody)}
	}
	if out != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("%s %s: decode response: %w (body: %s)", method, path, err, truncate(string(raw), maxErrBody))
		}
	}
	return nil
}
