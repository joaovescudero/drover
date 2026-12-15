package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/tracker"
	"github.com/joaovescudero/drover/internal/vcs"
)

// resultServer answers the result endpoint with codes[i] for the i-th POST
// (204 once the list is exhausted); code 0 drops the connection. Any other
// path (reporter events) gets 204. onResult runs before each answer.
type resultServer struct {
	mu       sync.Mutex
	codes    []int
	calls    int
	bodies   [][]byte // bodies of the POSTs answered with 2xx
	onResult func()
	srv      *httptest.Server
}

func newResultServer(t *testing.T, suffix string, codes ...int) *resultServer {
	rs := &resultServer{codes: codes}
	rs.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, suffix) {
			w.WriteHeader(204)
			return
		}
		body, _ := io.ReadAll(r.Body)
		rs.mu.Lock()
		i := rs.calls
		rs.calls++
		code := 204
		if i < len(rs.codes) {
			code = rs.codes[i]
		}
		if code >= 200 && code < 300 {
			rs.bodies = append(rs.bodies, body)
		}
		if rs.onResult != nil {
			rs.onResult() // under mu: tests read what it records under mu
		}
		rs.mu.Unlock()
		if code == 0 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
			return
		}
		w.WriteHeader(code)
		if code >= 300 {
			w.Write([]byte(`{"error":"nope"}`))
		}
	}))
	t.Cleanup(rs.srv.Close)
	return rs
}

func (rs *resultServer) count() int {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.calls
}

type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func newResultWorker(t *testing.T, url string) (*Worker, *logBuf) {
	lb := &logBuf{}
	log := slog.New(slog.NewTextHandler(lb, nil))
	w := &Worker{cfg: &Config{DataDir: t.TempDir(), ResultBackoff: time.Millisecond},
		api: client.New(url, strings.Repeat("t", 20)), log: log,
		bundles: map[string]*config.Bundle{}, ingesting: map[string]bool{}, closing: map[string]bool{}}
	w.errs = newErrTracker(log, w.redactFor)
	return w, lb
}

func (w *Worker) errOp(op string) bool {
	w.errs.mu.Lock()
	defer w.errs.mu.Unlock()
	return w.errs.ops[op] != nil
}

func TestPostResult(t *testing.T) {
	for _, tc := range []struct {
		name  string
		codes []int
		ok    bool
		calls int
	}{
		{"retry 5xx", []int{503, 503, 204}, true, 3},
		{"429", []int{429, 200}, true, 2},
		{"dropped connection", []int{0, 204}, true, 2},
		{"409", []int{409}, false, 1},
		{"400", []int{400}, false, 1},
		{"401", []int{401}, false, 1},
		{"404", []int{404}, false, 1},
		{"gives up", []int{503, 502, 500, 503, 503, 204}, false, resultAttempts},
	} {
		rs := newResultServer(t, "/result", tc.codes...)
		w, _ := newResultWorker(t, rs.srv.URL)
		err := w.postResult(context.Background(), "/api/worker/x/result", map[string]int{"a": 1})
		if (err == nil) != tc.ok || rs.count() != tc.calls {
			t.Errorf("%s: err=%v calls=%d (want ok=%v calls=%d)", tc.name, err, rs.count(), tc.ok, tc.calls)
		}
		if tc.name == "409" && (err == nil || !isConflict(err) || !strings.Contains(err.Error(), " 409 ")) {
			t.Errorf("409 error = %v", err)
		}
	}
}

func TestPostResultCancelledCtx(t *testing.T) {
	rs := newResultServer(t, "/result", 503, 503, 204)
	w, _ := newResultWorker(t, rs.srv.URL)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := w.postResult(ctx, "/api/worker/x/result", nil); err == nil {
		t.Fatal("want error")
	}
	if rs.count() != 1 {
		t.Fatalf("calls = %d, want 1", rs.count())
	}
	// a cancelled ctx does not abort the attempt itself
	rs2 := newResultServer(t, "/result")
	w2, _ := newResultWorker(t, rs2.srv.URL)
	if err := w2.postResult(ctx, "/api/worker/x/result", nil); err != nil || rs2.count() != 1 {
		t.Fatalf("err=%v calls=%d", err, rs2.count())
	}
}

func TestPostResultPerAttemptTimeout(t *testing.T) {
	// a timed-out attempt is a transport error: retried
	if !temporaryResultErr(context.DeadlineExceeded) {
		t.Fatal("timeout not temporary")
	}
}

// closeWorker loads newCloseCase's project into a worker whose tracker and
// code host are the case's fakes.
func closeWorker(t *testing.T, rs *resultServer) (*Worker, *logBuf, *closeCase, protocol.CloseJob) {
	cc := newCloseCase(config.ExternalWrites{}, map[string]string{"closed": "close"}, true)
	w, lb := newResultWorker(t, rs.srv.URL)
	w.bundles["p"] = &config.Bundle{Project: *cc.c.project}
	w.NewTracker = func(config.TrackerConfig, *secrets.Resolver) (tracker.Tracker, error) { return cc.tr, nil }
	w.NewVCS = func(config.RepoConfig, *secrets.Resolver) (vcs.Provider, error) { return cc.pr, nil }
	return w, lb, cc, cc.c.job
}

func TestCloseResultRetried(t *testing.T) {
	for _, codes := range [][]int{{503}, {503, 0}, {0, 502}} {
		rs := newResultServer(t, "/closes/r1/result", codes...)
		w, _, cc, job := closeWorker(t, rs)
		var seen []bool
		rs.onResult = func() { seen = append(seen, slices.Contains(w.closeIDs(), "r1")) }
		w.processCloseJob(context.Background(), job)

		if rs.count() != len(codes)+1 || len(rs.bodies) != 1 {
			t.Fatalf("%v: calls=%d delivered=%d", codes, rs.count(), len(rs.bodies))
		}
		var res protocol.CloseResult
		json.Unmarshal(rs.bodies[0], &res)
		if !res.OK || strings.Join(res.Done, ",") != "task_comment,transition,pr_comment,pr_closed" {
			t.Fatalf("%v: result = %+v", codes, res)
		}
		if cc.tr.commentN != 1 || cc.tr.transN != 1 || len(cc.pr.comments) != 1 || cc.pr.closeN != 1 {
			t.Fatalf("%v: writes: comments=%d transitions=%d pr comments=%d closes=%d",
				codes, cc.tr.commentN, cc.tr.transN, len(cc.pr.comments), cc.pr.closeN)
		}
		rs.mu.Lock()
		seen = slices.Clone(seen)
		rs.mu.Unlock()
		for i, in := range seen {
			if !in {
				t.Fatalf("%v: run not in closeIDs during attempt %d", codes, i+1)
			}
		}
		if len(w.closeIDs()) != 0 || w.errOp("close_result") {
			t.Fatalf("%v: closing=%v failErr=%v", codes, w.closeIDs(), w.errOp("close_result"))
		}
	}
}

func TestCloseResultConflict(t *testing.T) {
	rs := newResultServer(t, "/closes/r1/result", 409)
	w, lb, _, job := closeWorker(t, rs)
	w.processCloseJob(context.Background(), job)
	if rs.count() != 1 || !strings.Contains(lb.String(), "close claim lost") || w.errOp("close_result") {
		t.Fatalf("calls=%d failErr=%v log=%s", rs.count(), w.errOp("close_result"), lb.String())
	}
}

func TestCloseResultGivesUp(t *testing.T) {
	rs := newResultServer(t, "/closes/r1/result", 503, 503, 503, 503, 503)
	w, lb, _, job := closeWorker(t, rs)
	w.processCloseJob(context.Background(), job)
	if rs.count() != resultAttempts || !strings.Contains(lb.String(), "close result failed") || !w.errOp("close_result") {
		t.Fatalf("calls=%d failErr=%v log=%s", rs.count(), w.errOp("close_result"), lb.String())
	}
}

func ingestWorker(t *testing.T, rs *resultServer) (*Worker, *logBuf, *fakeTracker, protocol.Ingest) {
	tr := &fakeTracker{}
	w, lb := newResultWorker(t, rs.srv.URL)
	w.bundles["p"] = &config.Bundle{Project: config.Project{ID: "p", Tracker: config.TrackerConfig{Type: "github_issues"}}}
	w.NewTracker = func(config.TrackerConfig, *secrets.Resolver) (tracker.Tracker, error) { return tr, nil }
	return w, lb, tr, protocol.Ingest{ID: "in1", Project: "p", Title: "Do it", Briefing: "why"}
}

func TestIngestResultRetried(t *testing.T) {
	for _, codes := range [][]int{{503}, {0, 503}} {
		rs := newResultServer(t, "/ingest/in1/result", codes...)
		w, _, tr, in := ingestWorker(t, rs)
		var seen []bool
		rs.onResult = func() { seen = append(seen, slices.Contains(w.ingestIDs(), "in1")) }
		w.processIngestItem(context.Background(), in)

		if rs.count() != len(codes)+1 || len(rs.bodies) != 1 {
			t.Fatalf("%v: calls=%d delivered=%d", codes, rs.count(), len(rs.bodies))
		}
		var res protocol.IngestResult
		json.Unmarshal(rs.bodies[0], &res)
		if res.Task == nil || res.Task.Key != "T-1" || res.Error != "" {
			t.Fatalf("%v: result = %+v", codes, res)
		}
		if tr.createN != 1 {
			t.Fatalf("%v: Create calls = %d", codes, tr.createN)
		}
		rs.mu.Lock()
		seen = slices.Clone(seen)
		rs.mu.Unlock()
		for i, in := range seen {
			if !in {
				t.Fatalf("%v: ingest not in ingestIDs during attempt %d", codes, i+1)
			}
		}
		if len(w.ingestIDs()) != 0 || w.errOp("ingest_result") {
			t.Fatalf("%v: ingesting=%v failErr=%v", codes, w.ingestIDs(), w.errOp("ingest_result"))
		}
	}
}

func TestIngestResultConflict(t *testing.T) {
	rs := newResultServer(t, "/ingest/in1/result", 409)
	w, lb, tr, in := ingestWorker(t, rs)
	w.processIngestItem(context.Background(), in)
	if rs.count() != 1 || tr.createN != 1 || !strings.Contains(lb.String(), "ingest claim lost") || w.errOp("ingest_result") {
		t.Fatalf("calls=%d create=%d failErr=%v log=%s", rs.count(), tr.createN, w.errOp("ingest_result"), lb.String())
	}
}

func TestIngestResultGivesUp(t *testing.T) {
	rs := newResultServer(t, "/ingest/in1/result", 500, 500, 500, 500, 500)
	w, lb, _, in := ingestWorker(t, rs)
	w.processIngestItem(context.Background(), in)
	if rs.count() != resultAttempts || !strings.Contains(lb.String(), "ingest result failed") || !w.errOp("ingest_result") {
		t.Fatalf("calls=%d failErr=%v log=%s", rs.count(), w.errOp("ingest_result"), lb.String())
	}
}
