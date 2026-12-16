package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/engine"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/workspace"
)

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func noRedact(s string) string { return s }

func TestErrTrackerThresholds(t *testing.T) {
	now := time.Now()
	tr := newErrTracker(quietLog(), nil)
	tr.now = func() time.Time { return now }
	errPoll, errLease := errors.New("poll failed"), errors.New("lease failed")

	for i := 0; i < 4; i++ {
		tr.failErr("intake", "acme", "", errPoll)
	}
	tr.ok("intake", "acme")
	tr.failErr("intake", "acme", "", errPoll)
	if q := tr.take(); len(q) != 0 {
		t.Fatalf("reported before threshold: %+v", q)
	}
	for i := 0; i < 8; i++ {
		tr.failErr("intake", "acme", "", errPoll)
	}
	q := tr.take()
	if len(q) != 1 || q[0].Op != "intake" || q[0].Project != "acme" || q[0].Count != 5 || q[0].Kind != protocol.ProcessErrorProcess {
		t.Fatalf("queue = %+v", q)
	}
	tr.failErr("lease", "", "", errLease)
	now = now.Add(repeatFor)
	tr.failErr("lease", "", "", errLease)
	if q := tr.take(); len(q) != 1 || q[0].Op != "lease" || q[0].Count != 2 {
		t.Fatalf("time threshold: %+v", q)
	}
	tr.fail("bundle", "acme", "invalid bundle")
	tr.fail("bundle", "acme", "invalid bundle")
	if q := tr.take(); len(q) != 1 {
		t.Fatalf("immediate: %+v", q)
	}
	tr.ok("bundle", "acme")
	tr.fail("bundle", "acme", "invalid bundle")
	if q := tr.take(); len(q) != 1 {
		t.Fatalf("after reset: %+v", q)
	}
}

func TestErrTrackerQueueBounded(t *testing.T) {
	tr := newErrTracker(quietLog(), nil)
	for i := 0; i < errQueueMax+7; i++ {
		tr.fail("bundle", fmt.Sprint("p", i), "bad")
	}
	q := tr.take()
	if len(q) != errQueueMax || q[0].Project != "p7" || q[len(q)-1].Project != fmt.Sprint("p", errQueueMax+6) {
		t.Fatalf("len=%d first=%s last=%s", len(q), q[0].Project, q[len(q)-1].Project)
	}
}

func TestErrTrackerFlushAfterReconnect(t *testing.T) {
	var mu sync.Mutex
	down := true
	var got []protocol.ProcessError
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if down {
			w.WriteHeader(503)
			return
		}
		var list []protocol.ProcessError
		json.NewDecoder(r.Body).Decode(&list)
		got = append(got, list...)
		w.WriteHeader(204)
	}))
	defer srv.Close()
	tok := strings.Repeat("t", 20)
	api := client.New(srv.URL, tok)
	w := newWorker(&Config{DataDir: t.TempDir()}, api, quietLog())
	tr := newErrTracker(quietLog(), w.redactFor)
	hbErr := errors.New("Post \"http://x/api/worker/heartbeat\": Authorization: Bearer " + tok + " 502 Bad Gateway")
	for i := 0; i < 7; i++ {
		tr.failErr("heartbeat", "", "heartbeat failed: ", hbErr)
		tr.flush(context.Background(), api)
	}
	mu.Lock()
	down = false
	mu.Unlock()
	tr.flush(context.Background(), api)
	tr.flush(context.Background(), api)
	if len(got) != 1 || got[0].Op != "heartbeat" || got[0].Count != repeatCount {
		t.Fatalf("sent = %+v", got)
	}
	if strings.Contains(got[0].Message, tok) {
		t.Errorf("worker token leaked: %s", got[0].Message)
	}
}

func TestErrTrackerFlushKeepsReportsOn404(t *testing.T) {
	var mu sync.Mutex
	status := http.StatusNotFound
	var got []protocol.ProcessError
	posts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		posts++
		if status != http.StatusNoContent {
			w.WriteHeader(status)
			return
		}
		var list []protocol.ProcessError
		json.NewDecoder(r.Body).Decode(&list)
		got = append(got, list...)
		w.WriteHeader(status)
	}))
	defer srv.Close()
	api := client.New(srv.URL, strings.Repeat("t", 20))
	tr := newErrTracker(quietLog(), nil)
	tr.fail("bundle", "acme", "invalid bundle")
	tr.fail("bundle", "beta", "invalid bundle")
	for i := 0; i < 3; i++ {
		tr.flush(context.Background(), api)
	}
	mu.Lock()
	if posts != 3 || len(got) != 0 {
		t.Fatalf("posts=%d got=%+v", posts, got)
	}
	status = http.StatusNoContent
	mu.Unlock()
	tr.flush(context.Background(), api)
	tr.flush(context.Background(), api)
	mu.Lock()
	defer mu.Unlock()
	if posts != 4 || len(got) != 2 || got[0].Project != "acme" || got[1].Project != "beta" {
		t.Fatalf("posts=%d sent=%+v", posts, got)
	}
}

func TestRedaction(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "secrets"), 0o700)
	os.WriteFile(filepath.Join(dir, "secrets", "acme.env"), []byte("JIRA=jira-secret-123\n"), 0o600)
	tok := strings.Repeat("k", 20)
	w := newWorker(&Config{DataDir: dir}, client.New("http://x", tok), quietLog())
	got := w.redactFor("acme", "GET https://jira: jira-secret-123 with "+tok+` headers {"Authorization":"Basic abcdefgh"}`)
	for _, leak := range []string{"jira-secret-123", tok, "abcdefgh"} {
		if strings.Contains(got, leak) {
			t.Errorf("leaked %q: %s", leak, got)
		}
	}
	if got := w.redactFor("other", "jira-secret-123"); got != "jira-secret-123" {
		t.Errorf("other project's secrets applied: %s", got)
	}
	os.WriteFile(filepath.Join(dir, "secrets", "broken.env"), []byte("JIRA=jira-secret-123\n"), 0o644)
	if got := w.redactFor("broken", "jira-secret-123"); strings.Contains(got, "jira-secret-123") || !strings.Contains(got, "chmod 600") {
		t.Errorf("unreadable secrets: %s", got)
	}
}

func TestClassify(t *testing.T) {
	internal := &engine.StepError{StepID: "implement", StepType: "agent", Err: errors.New("agent output is not valid JSON")}
	if fi := classify(model.StatusFailed, internal); fi != (failureInfo{protocol.FailureInternal, "implement", "agent"}) {
		t.Errorf("internal = %+v", fi)
	}
	if fi := classify(model.StatusFailed, errors.New("panic: boom")); fi.kind != protocol.FailureInternal || fi.step != "" {
		t.Errorf("panic = %+v", fi)
	}
	timeout := runTimedOutAgent(t)
	if fi := classify(model.StatusFailed, timeout); fi != (failureInfo{protocol.FailureTask, "implement", "agent"}) {
		t.Errorf("agent timeout = %+v (%v)", fi, timeout)
	}
	if fi := classify(model.StatusCancelled, engine.ErrCancelled); fi.kind != "" {
		t.Errorf("cancelled = %+v", fi)
	}
	if fi := classify(model.StatusSucceeded, nil); fi.kind != "" {
		t.Errorf("succeeded = %+v", fi)
	}
}

func TestErrTrackerNetworkBlip(t *testing.T) {
	start := time.Now()
	now := start
	tr := newErrTracker(quietLog(), nil)
	tr.now = func() time.Time { return now }
	dnsErr := &url.Error{Op: "Post", URL: "https://agents.example/api/worker/heartbeat",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "agents.example", IsNotFound: true}}}

	for i := 0; i < 6; i++ {
		tr.failErr("heartbeat", "", "heartbeat failed: ", dnsErr)
		now = now.Add(10 * time.Second)
	}
	if q := tr.take(); len(q) != 0 {
		t.Fatalf("network blip reported: %+v", q)
	}
	tr.ok("heartbeat", "")
	start = now
	n := 0
	for now.Sub(start) < netRepeatFor {
		tr.failErr("heartbeat", "", "heartbeat failed: ", dnsErr)
		n++
		now = now.Add(10 * time.Second)
	}
	if q := tr.take(); len(q) != 0 {
		t.Fatalf("reported before netRepeatFor: %+v", q)
	}
	tr.failErr("heartbeat", "", "heartbeat failed: ", dnsErr)
	n++
	tr.failErr("heartbeat", "", "heartbeat failed: ", dnsErr)
	q := tr.take()
	if len(q) != 1 || q[0].Op != "heartbeat" || q[0].Count != n || !q[0].FirstAt.Equal(start.UTC()) ||
		!strings.Contains(q[0].Message, "no such host") {
		t.Fatalf("long outage: n=%d queue=%+v", n, q)
	}

	httpErr := fmt.Errorf("POST /api/worker/heartbeat: 500 boom")
	for i := 0; i < repeatCount; i++ {
		tr.failErr("lease", "", "lease failed: ", httpErr)
	}
	if q := tr.take(); len(q) != 1 || q[0].Op != "lease" || q[0].Count != repeatCount {
		t.Fatalf("http 500: %+v", q)
	}
	for i := 0; i < repeatCount-1; i++ {
		tr.failErr("intake", "acme", "intake poll failed: ", dnsErr)
	}
	if q := tr.take(); len(q) != 0 {
		t.Fatalf("intake net: %+v", q)
	}
	tr.failErr("intake", "acme", "intake poll failed: ", httpErr)
	if q := tr.take(); len(q) != 1 || q[0].Count != repeatCount {
		t.Fatalf("mixed streak: %+v", q)
	}
}

type timedOutAgent struct{}

func (timedOutAgent) Run(context.Context, agent.Request, func(agent.Event)) (*agent.Result, error) {
	return &agent.Result{Output: "partial"}, fmt.Errorf("%w after 1h30m0s", agent.ErrTimeout)
}

type nopReporter struct{}

func (nopReporter) Event(string, string, string)    {}
func (nopReporter) Update(protocol.RunUpdate) error { return nil }
func (nopReporter) Control(context.Context) (protocol.Control, error) {
	return protocol.Control{}, nil
}
func (nopReporter) ProposeQueue(context.Context, protocol.QueueSnapshot) (string, error) {
	return "", nil
}

func runTimedOutAgent(t *testing.T) error {
	t.Helper()
	b, err := config.BundleFromFiles(map[string]string{
		"project.yaml":  "id: demo\ntracker: {type: none}\nrepos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]\n",
		"workflow.yaml": "steps:\n  - {id: implement, type: agent, timeout: 90m, retries: 2, with: {prompt: hi}}\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	st := engine.NewState(model.Task{Key: "DEMO-1"}, "")
	st.Dir = t.TempDir()
	e := &engine.Engine{RunID: "run1", Bundle: b, Workflow: b.WorkflowFor(""),
		State: st, Layout: workspace.NewLayout(t.TempDir(), "demo"),
		Agent: timedOutAgent{}, Reporter: nopReporter{}}
	status, err := e.Execute(context.Background())
	if status != model.StatusFailed || !engine.IsStepFailure(err) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("status=%s err=%v", status, err)
	}
	return err
}
