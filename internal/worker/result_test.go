package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

type resultServer struct {
	mu       sync.Mutex
	codes    []int
	calls    int
	bodies   [][]byte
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
			rs.onResult()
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
	rs2 := newResultServer(t, "/result")
	w2, _ := newResultWorker(t, rs2.srv.URL)
	if err := w2.postResult(ctx, "/api/worker/x/result", nil); err != nil || rs2.count() != 1 {
		t.Fatalf("err=%v calls=%d", err, rs2.count())
	}
}

func TestPostResultPerAttemptTimeout(t *testing.T) {
	if !temporaryResultErr(context.DeadlineExceeded) {
		t.Fatal("timeout not temporary")
	}
}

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

type ingestAPI struct {
	mu        sync.Mutex
	claim     []protocol.Ingest
	renewCode int
	renews    []string
	results   []string
	resCodes  []int
	onResult  func(id string)
	srv       *httptest.Server
}

func newIngestAPI(t *testing.T, claim ...protocol.Ingest) *ingestAPI {
	a := &ingestAPI{claim: claim, renewCode: 204}
	a.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case r.Method == "GET" && p == "/api/worker/ingest":
			json.NewEncoder(w).Encode(a.claim)
		case strings.HasSuffix(p, "/renew"):
			a.mu.Lock()
			a.renews = append(a.renews, p)
			code := a.renewCode
			a.mu.Unlock()
			w.WriteHeader(code)
			if code >= 300 {
				w.Write([]byte(`{"error":"nope"}`))
			}
		case strings.HasSuffix(p, "/result"):
			id := strings.TrimSuffix(strings.TrimPrefix(p, "/api/worker/ingest/"), "/result")
			a.mu.Lock()
			code := 204
			if len(a.resCodes) > 0 {
				code, a.resCodes = a.resCodes[0], a.resCodes[1:]
			}
			if code < 300 {
				a.results = append(a.results, id)
			}
			cb := a.onResult
			a.mu.Unlock()
			if cb != nil {
				cb(id)
			}
			w.WriteHeader(code)
			if code >= 300 {
				w.Write([]byte(`{"error":"nope"}`))
			}
		default:
			w.WriteHeader(204)
		}
	}))
	t.Cleanup(a.srv.Close)
	return a
}

func ingestAPIWorker(t *testing.T, a *ingestAPI, pol config.ExternalWrites, transitions map[string]string) (*Worker, *logBuf, *fakeTracker) {
	tr := &fakeTracker{}
	w, lb := newResultWorker(t, a.srv.URL)
	w.bundles["p"] = &config.Bundle{Project: config.Project{ID: "p", ExternalWrites: pol,
		Tracker: config.TrackerConfig{Type: "github_issues", Transitions: transitions}}}
	w.NewTracker = func(config.TrackerConfig, *secrets.Resolver) (tracker.Tracker, error) { return tr, nil }
	return w, lb, tr
}

func orphanReports(w *Worker) []protocol.ProcessError {
	var out []protocol.ProcessError
	for _, pe := range w.errs.take() {
		if pe.Op == "orphan_task" {
			out = append(out, pe)
		}
	}
	return out
}

func TestIngestBatchRenewed(t *testing.T) {
	items := []protocol.Ingest{{ID: "in1", Project: "p", Title: "a"}, {ID: "in2", Project: "p", Title: "b"}, {ID: "in3", Project: "p", Title: "c"}}
	a := newIngestAPI(t, items...)
	w, _, _ := ingestAPIWorker(t, a, config.ExternalWrites{}, nil)
	var mu sync.Mutex
	seen := map[string][]string{}
	a.onResult = func(id string) {
		ids := w.ingestIDs()
		slices.Sort(ids)
		mu.Lock()
		seen[id] = ids
		mu.Unlock()
	}
	w.processIngest(context.Background())
	mu.Lock()
	defer mu.Unlock()
	want := map[string]string{"in1": "in1,in2,in3", "in2": "in2,in3", "in3": "in3"}
	for id, ids := range want {
		if got := strings.Join(seen[id], ","); got != ids {
			t.Fatalf("ingestIDs during %s result = %q, want %q", id, got, ids)
		}
	}
	if len(w.ingestIDs()) != 0 || len(a.results) != 3 || len(a.renews) != 3 {
		t.Fatalf("ingesting=%v results=%v renews=%v", w.ingestIDs(), a.results, a.renews)
	}
}

func TestIngestFirstResponseLost(t *testing.T) {
	a := newIngestAPI(t)
	a.resCodes = []int{503, 204}
	w, lb, tr := ingestAPIWorker(t, a, config.ExternalWrites{}, map[string]string{"closed": "close"})
	w.processIngestItem(context.Background(), protocol.Ingest{ID: "in1", Project: "p", Title: "t", Briefing: "b"})
	if tr.createN != 1 || tr.commentN != 0 || tr.transN != 0 || len(a.results) != 1 {
		t.Fatalf("create=%d comment=%d trans=%d results=%v", tr.createN, tr.commentN, tr.transN, a.results)
	}
	if strings.Contains(lb.String(), "claim lost") || len(orphanReports(w)) != 0 || w.errOp("ingest_result") {
		t.Fatalf("log=%s", lb.String())
	}
}

func TestIngestClaimCheckBeforeCreate(t *testing.T) {
	for _, tc := range []struct {
		code   int
		create bool
	}{{409, false}, {404, true}, {500, true}, {204, true}} {
		a := newIngestAPI(t)
		a.renewCode = tc.code
		w, lb, tr := ingestAPIWorker(t, a, config.ExternalWrites{}, nil)
		w.processIngestItem(context.Background(), protocol.Ingest{ID: "in1", Project: "p", Title: "t", Briefing: "b"})
		if (tr.createN == 1) != tc.create || (len(a.results) == 1) != tc.create || len(a.renews) != 1 {
			t.Fatalf("%d: create=%d results=%v renews=%v", tc.code, tr.createN, a.results, a.renews)
		}
		if lost := strings.Contains(lb.String(), "ingest claim lost before create"); lost == tc.create {
			t.Fatalf("%d: log=%s", tc.code, lb.String())
		}
		if len(w.ingestIDs()) != 0 {
			t.Fatalf("%d: ingesting=%v", tc.code, w.ingestIDs())
		}
	}
}

func TestIngestNoClaimCheckForInternalTask(t *testing.T) {
	a := newIngestAPI(t)
	a.resCodes = []int{409}
	off := false
	w, lb, tr := ingestAPIWorker(t, a, config.ExternalWrites{TaskCreate: &off}, map[string]string{"closed": "close"})
	w.processIngestItem(context.Background(), protocol.Ingest{ID: "in1", Project: "p", Title: "t", Briefing: "b"})
	if len(a.renews) != 0 || tr.createN != 0 || tr.commentN != 0 || tr.transN != 0 {
		t.Fatalf("renews=%v create=%d comment=%d trans=%d", a.renews, tr.createN, tr.commentN, tr.transN)
	}
	if !strings.Contains(lb.String(), "ingest claim lost") || len(orphanReports(w)) != 0 {
		t.Fatalf("log=%s", lb.String())
	}
}

func TestIngestOrphanCompensated(t *testing.T) {
	off := false
	for _, tc := range []struct {
		name        string
		pol         config.ExternalWrites
		transitions map[string]string
		err         error
		comments    int
		trans       int
		kept        []string
	}{
		{"closed", config.ExternalWrites{}, map[string]string{"closed": "close"}, nil, 1, 1, nil},
		{"no closed", config.ExternalWrites{}, nil, nil, 1, 0, nil},
		{"blocked", config.ExternalWrites{TaskComments: &off, TaskStatus: &off}, map[string]string{"closed": "close"}, nil, 0, 0,
			[]string{"kind=task_comments", "kind=task_status"}},
		{"tracker error", config.ExternalWrites{}, map[string]string{"closed": "close"}, errors.New("tracker down"), 1, 1, nil},
	} {
		a := newIngestAPI(t)
		a.resCodes = []int{409}
		w, lb, tr := ingestAPIWorker(t, a, tc.pol, tc.transitions)
		tr.commentErr, tr.transErr = tc.err, tc.err
		w.processIngestItem(context.Background(), protocol.Ingest{ID: "in1", Project: "p", Title: "t", Briefing: "b"})
		if tr.createN != 1 || tr.commentN != tc.comments || tr.transN != tc.trans {
			t.Fatalf("%s: create=%d comment=%d trans=%d", tc.name, tr.createN, tr.commentN, tr.transN)
		}
		if tc.comments == 1 && tc.err == nil && (len(tr.comments) != 1 || !strings.HasPrefix(tr.comments[0], "T-1: This task was created by drover ingest in1,")) {
			t.Fatalf("%s: comments=%v", tc.name, tr.comments)
		}
		if tc.trans == 1 && tc.err == nil && (len(tr.transitions) != 1 || tr.transitions[0] != "T-1=close") {
			t.Fatalf("%s: transitions=%v", tc.name, tr.transitions)
		}
		log := lb.String()
		if !strings.Contains(log, "ingest claim lost") || !strings.Contains(log, "ingest orphan task") {
			t.Fatalf("%s: log=%s", tc.name, log)
		}
		for _, k := range tc.kept {
			if !strings.Contains(log, "ingest orphan kept internal") || !strings.Contains(log, k) {
				t.Fatalf("%s: guard did not record %s: %s", tc.name, k, log)
			}
		}
		if tc.err != nil && (!strings.Contains(log, "ingest orphan: comment failed") || !strings.Contains(log, "ingest orphan: transition failed")) {
			t.Fatalf("%s: log=%s", tc.name, log)
		}
		reps := orphanReports(w)
		if len(reps) != 1 || reps[0].Kind != "ingest" || reps[0].Project != "p" || reps[0].IngestID != "in1" ||
			!strings.Contains(reps[0].Message, "in1") || !strings.Contains(reps[0].Message, "T-1") {
			t.Fatalf("%s: reports=%+v", tc.name, reps)
		}
		if w.errOp("ingest_result") || len(w.ingestIDs()) != 0 {
			t.Fatalf("%s: failErr=%v ingesting=%v", tc.name, w.errOp("ingest_result"), w.ingestIDs())
		}
	}
}
