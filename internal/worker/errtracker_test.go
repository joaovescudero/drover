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

func TestErrTrackerThresholds(t *testing.T) {
	now := time.Now()
	tr := newErrTracker(quietLog(), nil)
	tr.now = func() time.Time { return now }

	// 1-4 failures then a success: nothing reported.
	for i := 0; i < 4; i++ {
		tr.fail("intake", "acme", "poll failed", false)
	}
	tr.ok("intake", "acme")
	tr.fail("intake", "acme", "poll failed", false)
	if q := tr.take(); len(q) != 0 {
		t.Fatalf("reported before threshold: %+v", q)
	}
	// 5 in a row: reported once per streak.
	for i := 0; i < 8; i++ {
		tr.fail("intake", "acme", "poll failed", false)
	}
	q := tr.take()
	if len(q) != 1 || q[0].Op != "intake" || q[0].Project != "acme" || q[0].Count != 5 || q[0].Kind != "process" {
		t.Fatalf("queue = %+v", q)
	}
	// Failing for 10 minutes, even with few attempts.
	tr.fail("lease", "", "lease failed", false)
	now = now.Add(repeatFor)
	tr.fail("lease", "", "lease failed", false)
	if q := tr.take(); len(q) != 1 || q[0].Op != "lease" || q[0].Count != 2 {
		t.Fatalf("time threshold: %+v", q)
	}
	// Config errors: first occurrence; again only after a success.
	tr.fail("bundle", "acme", "invalid bundle", true)
	tr.fail("bundle", "acme", "invalid bundle", true)
	if q := tr.take(); len(q) != 1 {
		t.Fatalf("immediate: %+v", q)
	}
	tr.ok("bundle", "acme")
	tr.fail("bundle", "acme", "invalid bundle", true)
	if q := tr.take(); len(q) != 1 {
		t.Fatalf("after reset: %+v", q)
	}
}

func TestErrTrackerQueueBounded(t *testing.T) {
	tr := newErrTracker(quietLog(), nil)
	for i := 0; i < errQueueMax+7; i++ {
		tr.fail("bundle", fmt.Sprint("p", i), "bad", true)
	}
	q := tr.take()
	if len(q) != errQueueMax || q[0].Project != "p7" || tr.dropped != 7 {
		t.Fatalf("len=%d first=%s dropped=%d", len(q), q[0].Project, tr.dropped)
	}
}

// TestErrTrackerFlushAfterReconnect: heartbeat failures pile up while the
// server is down; once it answers, exactly one report is sent.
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
	w := &Worker{cfg: &Config{DataDir: t.TempDir()}, api: api, log: quietLog()}
	tr := newErrTracker(quietLog(), w.redactFor)
	for i := 0; i < 7; i++ {
		tr.fail("heartbeat", "", "heartbeat failed: Post \"http://x/api/worker/heartbeat\": Authorization: Bearer "+tok+" connection refused", false)
		tr.flush(context.Background(), api) // server still down: stays queued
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

func TestRedaction(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "secrets"), 0o700)
	os.WriteFile(filepath.Join(dir, "secrets", "acme.env"), []byte("JIRA=jira-secret-123\n"), 0o600)
	tok := strings.Repeat("k", 20)
	w := &Worker{cfg: &Config{DataDir: dir}, api: client.New("http://x", tok), log: quietLog()}
	got := w.redactFor("acme", "GET https://jira: jira-secret-123 with "+tok+` headers {"Authorization":"Basic abcdefgh"}`)
	for _, leak := range []string{"jira-secret-123", tok, "abcdefgh"} {
		if strings.Contains(got, leak) {
			t.Errorf("leaked %q: %s", leak, got)
		}
	}
	if got := w.redactFor("other", "jira-secret-123"); got != "jira-secret-123" {
		t.Errorf("other project's secrets applied: %s", got)
	}
}

func TestClassify(t *testing.T) {
	internal := &engine.StepError{StepID: "implement", StepType: "agent", Err: errors.New("agent output is not valid JSON")}
	if fi := classify(protocol.StatusFailed, internal); fi != (failureInfo{protocol.FailureInternal, "implement", "agent"}) {
		t.Errorf("internal = %+v", fi)
	}
	if fi := classify(protocol.StatusFailed, errors.New("panic: boom")); fi.kind != protocol.FailureInternal || fi.step != "" {
		t.Errorf("panic = %+v", fi)
	}
	quota := &engine.StepError{StepID: "refine", StepType: "agent", Err: &agent.QuotaError{Window: "five_hour", Message: "You've hit your 5-hour limit"}}
	if fi := classify(protocol.StatusFailed, quota); fi != (failureInfo{protocol.FailureTask, "refine", "agent"}) {
		t.Errorf("quota = %+v", fi)
	}
	// An agent running past the step timeout is a failure of the work.
	timeout := runTimedOutAgent(t)
	if fi := classify(protocol.StatusFailed, timeout); fi != (failureInfo{protocol.FailureTask, "implement", "agent"}) {
		t.Errorf("agent timeout = %+v (%v)", fi, timeout)
	}
	if fi := classify(protocol.StatusCancelled, engine.ErrCancelled); fi.kind != "" {
		t.Errorf("cancelled = %+v", fi)
	}
	if fi := classify(protocol.StatusSucceeded, nil); fi.kind != "" {
		t.Errorf("succeeded = %+v", fi)
	}
}

// TestErrTrackerNetworkBlip is a regression test: the worker loses DNS for ~50s and
// every heartbeat fails with "no such host". That is not a bug report; only
// a network outage lasting netRepeatFor is.
func TestErrTrackerNetworkBlip(t *testing.T) {
	start := time.Now()
	now := start
	tr := newErrTracker(quietLog(), nil)
	tr.now = func() time.Time { return now }
	dnsErr := &url.Error{Op: "Post", URL: "https://agents.example/api/worker/heartbeat",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "agents.example", IsNotFound: true}}}

	for i := 0; i < 6; i++ { // ~50s at the default 10s heartbeat interval
		tr.failErr("heartbeat", "", "heartbeat failed: ", dnsErr, false)
		now = now.Add(10 * time.Second)
	}
	if q := tr.take(); len(q) != 0 {
		t.Fatalf("network blip reported: %+v", q)
	}
	// A success in the middle restarts the streak.
	tr.ok("heartbeat", "")
	start = now
	n := 0
	for now.Sub(start) < netRepeatFor {
		tr.failErr("heartbeat", "", "heartbeat failed: ", dnsErr, false)
		n++
		now = now.Add(10 * time.Second)
	}
	if q := tr.take(); len(q) != 0 {
		t.Fatalf("reported before netRepeatFor: %+v", q)
	}
	tr.failErr("heartbeat", "", "heartbeat failed: ", dnsErr, false)
	n++
	tr.failErr("heartbeat", "", "heartbeat failed: ", dnsErr, false)
	q := tr.take()
	if len(q) != 1 || q[0].Op != "heartbeat" || q[0].Count != n || !q[0].FirstAt.Equal(start.UTC()) ||
		!strings.Contains(q[0].Message, "no such host") {
		t.Fatalf("long outage: n=%d queue=%+v", n, q)
	}

	// Non-network errors keep the 5-in-a-row rule.
	httpErr := fmt.Errorf("POST /api/worker/heartbeat: 500 boom")
	for i := 0; i < repeatCount; i++ {
		tr.failErr("lease", "", "lease failed: ", httpErr, false)
	}
	if q := tr.take(); len(q) != 1 || q[0].Op != "lease" || q[0].Count != repeatCount {
		t.Fatalf("http 500: %+v", q)
	}
	// The latest error decides: a 5xx after network failures counts.
	for i := 0; i < repeatCount-1; i++ {
		tr.failErr("intake", "acme", "intake poll failed: ", dnsErr, false)
	}
	if q := tr.take(); len(q) != 0 {
		t.Fatalf("intake net: %+v", q)
	}
	tr.failErr("intake", "acme", "intake poll failed: ", httpErr, false)
	if q := tr.take(); len(q) != 1 || q[0].Count != repeatCount {
		t.Fatalf("mixed streak: %+v", q)
	}
	// immediate is unchanged, even for network errors.
	tr.failErr("bundle", "acme", "fetch bundle: ", dnsErr, true)
	if q := tr.take(); len(q) != 1 {
		t.Fatalf("immediate: %+v", q)
	}
}

// TestIsNetErrRealClient checks the classification against the errors
// client.Do really returns, i.e. that their type survives the wrapping.
func TestIsNetErrRealClient(t *testing.T) {
	ctx := context.Background()
	tok := strings.Repeat("t", 20)

	if _, err := client.New("http://nonexistent.invalid", tok).Do(ctx, "POST", "/api/worker/heartbeat", map[string]int{}, nil); err == nil || !isNetErr(err) {
		t.Errorf("DNS: isNetErr(%v) = false", err)
	}

	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()
	if _, err := client.New(closedURL, tok).Do(ctx, "GET", "/x", nil, nil); err == nil || !isNetErr(err) {
		t.Errorf("refused: isNetErr(%v) = false", err)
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
	c := client.New(slow.URL, tok)
	c.HTTP.Timeout = 50 * time.Millisecond
	if _, err := c.Do(ctx, "GET", "/x", nil, nil); err == nil || !isNetErr(err) {
		t.Errorf("timeout: isNetErr(%v) = false", err)
	}

	fail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"boom"}`, 500)
	}))
	defer fail.Close()
	if _, err := client.New(fail.URL, tok).Do(ctx, "GET", "/x", nil, nil); err == nil || isNetErr(err) {
		t.Errorf("500: isNetErr(%v) = true", err)
	}
	var out map[string]int
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("not json")) }))
	defer bad.Close()
	if _, err := client.New(bad.URL, tok).Do(ctx, "GET", "/x", nil, &out); err == nil || isNetErr(err) {
		t.Errorf("invalid body: isNetErr(%v) = true", err)
	}
}

// timedOutAgent is an agent that ran past the step timeout.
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

// runTimedOutAgent runs a real engine whose `implement` agent step times out
// and returns the error Execute gives the worker.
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
	st.Dir = t.TempDir() // as left by workspace.prepare
	e := &engine.Engine{RunID: "run1", Bundle: b, Project: &b.Project, Workflow: b.WorkflowFor(""),
		State: st, Layout: workspace.NewLayout(t.TempDir(), "demo"),
		Agent: timedOutAgent{}, Reporter: nopReporter{}}
	status, err := e.Execute(context.Background())
	if status != protocol.StatusFailed || err == nil || err.Error() != "step implement: agent timed out after 1h30m0s" {
		t.Fatalf("status=%s err=%v", status, err)
	}
	return err
}
