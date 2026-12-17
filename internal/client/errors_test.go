package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/httpapi"
)

func TestIsNetworkRealClient(t *testing.T) {
	ctx := context.Background()
	tok := strings.Repeat("t", 20)

	if _, err := New("http://nonexistent.invalid", tok).Do(ctx, "POST", "/api/worker/heartbeat", map[string]int{}, nil); err == nil || !httpapi.IsNetwork(err) {
		t.Errorf("DNS: httpapi.IsNetwork(%v) = false", err)
	}

	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()
	if _, err := New(closedURL, tok).Do(ctx, "GET", "/x", nil, nil); err == nil || !httpapi.IsNetwork(err) {
		t.Errorf("refused: httpapi.IsNetwork(%v) = false", err)
	}

	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release)
	c := New(slow.URL, tok)
	c.HTTP.Timeout = 50 * time.Millisecond
	if _, err := c.Do(ctx, "GET", "/x", nil, nil); err == nil || !httpapi.IsNetwork(err) {
		t.Errorf("timeout: httpapi.IsNetwork(%v) = false", err)
	}

	fail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"boom"}`, 500)
	}))
	defer fail.Close()
	if _, err := New(fail.URL, tok).Do(ctx, "GET", "/x", nil, nil); err == nil || httpapi.IsNetwork(err) {
		t.Errorf("500: httpapi.IsNetwork(%v) = true", err)
	}
	var out map[string]int
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("not json")) }))
	defer bad.Close()
	if _, err := New(bad.URL, tok).Do(ctx, "GET", "/x", nil, &out); err == nil || httpapi.IsNetwork(err) {
		t.Errorf("invalid body: httpapi.IsNetwork(%v) = true", err)
	}
}
