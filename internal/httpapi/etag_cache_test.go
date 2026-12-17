package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
)

type etagServer struct {
	mu      sync.Mutex
	version map[string]int
	inm     map[string]string
}

func newETagServer(t *testing.T) (*etagServer, *httptest.Server) {
	t.Helper()
	es := &etagServer{version: map[string]int{}, inm: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		es.mu.Lock()
		etag := `"` + r.URL.Path + `-` + strconv.Itoa(es.version[r.URL.Path]) + `"`
		got := r.Header.Get("If-None-Match")
		es.inm[r.URL.Path] = got
		es.mu.Unlock()
		w.Header().Set("ETag", etag)
		if got == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = w.Write([]byte(`{"path":"` + r.URL.Path + `"}`))
	}))
	t.Cleanup(srv.Close)
	return es, srv
}

func (es *etagServer) lastINM(p string) string {
	es.mu.Lock()
	defer es.mu.Unlock()
	return es.inm[p]
}

func (es *etagServer) bump(p string) {
	es.mu.Lock()
	es.version[p]++
	es.mu.Unlock()
}

func newCapClient(srv *httptest.Server, n int) *Client {
	c := New(srv.URL, Options{ETagCache: true})
	c.cache = newETagCache(n)
	return c
}

func get(t *testing.T, c *Client, p string) {
	t.Helper()
	body, _, err := c.send(context.Background(), http.MethodGet, p, nil, nil, true)
	if err != nil {
		t.Fatalf("GET %s: %v", p, err)
	}
	if want := `{"path":"` + p + `"}`; string(body) != want {
		t.Fatalf("GET %s body = %q, want %q", p, body, want)
	}
}

func revalidated(t *testing.T, es *etagServer, c *Client, p string) bool {
	t.Helper()
	get(t, c, p)
	return es.lastINM(p) != ""
}

func TestETagCacheRecentlyUsedSurvives(t *testing.T) {
	es, srv := newETagServer(t)
	c := newCapClient(srv, 2)
	get(t, c, "/a")
	get(t, c, "/b")
	get(t, c, "/a")
	if es.lastINM("/a") == "" {
		t.Fatal("second GET /a did not revalidate")
	}
	get(t, c, "/c")
	get(t, c, "/a")
	if es.lastINM("/a") == "" {
		t.Error("/a was evicted, want it kept as recently used")
	}
	get(t, c, "/b")
	if got := es.lastINM("/b"); got != "" {
		t.Errorf("/b sent If-None-Match %q, want it evicted", got)
	}
}

func TestETagCacheEvictsLeastRecentlyUsed(t *testing.T) {
	es, srv := newETagServer(t)
	c := newCapClient(srv, 2)
	get(t, c, "/a")
	get(t, c, "/b")
	get(t, c, "/c")
	if !revalidated(t, es, c, "/c") || !revalidated(t, es, c, "/b") {
		t.Error("/b and /c should be cached")
	}
	if revalidated(t, es, c, "/a") {
		t.Error("/a still cached, want it evicted")
	}
}

func TestETagCacheOverwriteDoesNotEvict(t *testing.T) {
	es, srv := newETagServer(t)
	c := newCapClient(srv, 2)
	get(t, c, "/a")
	get(t, c, "/b")
	es.bump("/a")
	get(t, c, "/a")
	if !revalidated(t, es, c, "/b") {
		t.Error("overwrite of /a evicted /b")
	}
	get(t, c, "/a")
	if want := `"/a-1"`; es.lastINM("/a") != want {
		t.Errorf("/a If-None-Match = %q, want %q", es.lastINM("/a"), want)
	}
}

func TestETagCacheCapacityBound(t *testing.T) {
	es, srv := newETagServer(t)
	c := newCapClient(srv, 3)
	for _, p := range []string{"/a", "/b", "/c", "/d", "/e", "/f", "/g"} {
		get(t, c, p)
	}
	for _, p := range []string{"/g", "/f", "/e"} {
		if !revalidated(t, es, c, p) {
			t.Errorf("%s not cached", p)
		}
	}
	if revalidated(t, es, c, "/d") {
		t.Error("/d cached, want at most 3 entries")
	}
}
