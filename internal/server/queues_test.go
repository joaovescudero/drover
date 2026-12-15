package server

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
)

// newQueueEnv: project gh (GitHub Issues, intake on, hold label needs-info)
// served by worker w1.
func newQueueEnv(t *testing.T) *closeEnv {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "projects", "gh")
	writeFile(t, filepath.Join(dir, "project.yaml"), `id: gh
tracker: {type: github_issues, owner: o, repo: r, token: secret:T}
repos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]
intake: {enabled: true, auto_start: true}
queues: {hold_labels: [needs-info]}
`)
	writeFile(t, filepath.Join(dir, "workflow.yaml"), "steps:\n  - {id: build, type: log, with: {message: hi}}\n")
	e := &closeEnv{t: t, toks: map[string]string{"admin": strings.Repeat("a", 20), "w1": strings.Repeat("b", 20), "w2": strings.Repeat("c", 20)}}
	t.Setenv("T_ADMIN", e.toks["admin"])
	t.Setenv("T_W1", e.toks["w1"])
	t.Setenv("T_W2", e.toks["w2"])
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"), AdminToken: "osenv:T_ADMIN",
		Workers: map[string]string{"w1": "osenv:T_W1", "w2": "osenv:T_W2"}}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	e.s = s
	e.ts = httptest.NewServer(s.routes())
	t.Cleanup(e.ts.Close)
	return e
}

func TestQueueAPI(t *testing.T) {
	e := newQueueEnv(t)
	// The worker heartbeats so it owns the tracker (intake + queue reads).
	if code, out := e.do("w1", "POST", "/api/worker/heartbeat", protocol.HeartbeatRequest{Projects: []string{"gh"}}); code != 200 {
		t.Fatalf("heartbeat %d %s", code, out)
	}
	code, out := e.do("admin", "POST", "/api/queues", protocol.QueueCreate{Project: "gh", ParentKey: "100"})
	var q protocol.Queue
	if json.Unmarshal([]byte(out), &q); code != 200 || q.State != "proposed" {
		t.Fatalf("adopt %d %s", code, out)
	}
	// The next heartbeat tells the tracker owner to read the parent.
	var hb protocol.HeartbeatResponse
	_, out = e.do("w1", "POST", "/api/worker/heartbeat", protocol.HeartbeatRequest{Projects: []string{"gh"}})
	json.Unmarshal([]byte(out), &hb)
	if len(hb.Queues["gh"]) != 1 || hb.Queues["gh"][0].ParentKey != "100" {
		t.Fatalf("heartbeat queues = %+v", hb.Queues)
	}
	if code, out := e.do("admin", "POST", "/api/queues/"+q.ID+"/approve", nil); code != 409 {
		t.Fatalf("approve before the read: %d %s", code, out)
	}
	held := model.Child{Task: model.Task{Key: "103", Title: "C", Labels: []string{"needs-info"}}}
	snap := protocol.QueueSnapshot{Parent: model.Task{Key: "100", Title: "Umbrella"}, Children: []model.Child{
		{Task: model.Task{Key: "101", Title: "A1"}},
		{Task: model.Task{Key: "102", Title: "A2"}, BlockedBy: []model.Blocker{{Key: "101"}}},
		held,
	}}
	if code, out := e.do("w1", "POST", "/api/worker/queues/"+q.ID+"/snapshot", snap); code != 204 {
		t.Fatalf("snapshot %d %s", code, out)
	}
	// Intake leaves queue tasks alone: 101 is not started by intake.
	e.do("w1", "POST", "/api/worker/intake", protocol.IntakeRequest{Project: "gh", Tasks: []model.Task{{Key: "101"}, {Key: "200"}}})
	runs, _ := e.s.store.ListRuns("gh", "", 0)
	if len(runs) != 1 || runs[0].TaskKey != "200" {
		t.Fatalf("intake runs = %+v", runs)
	}
	code, out = e.do("admin", "POST", "/api/queues/"+q.ID+"/approve", protocol.QueueAction{Reason: "go"})
	json.Unmarshal([]byte(out), &q)
	if code != 200 || q.State != "active" || q.ParentTitle != "Umbrella" {
		t.Fatalf("approve %d %s", code, out)
	}
	states := map[string]string{}
	for _, it := range q.Items {
		states[it.Key] = it.State
	}
	if states["101"] != "running" || states["102"] != "waiting" || states["103"] != "held" {
		t.Fatalf("items = %v", states)
	}
	// The item run carries its queue reference.
	_, out = e.do("admin", "GET", "/api/runs?project=gh", nil)
	var listed []protocol.Run
	json.Unmarshal([]byte(out), &listed)
	found := false
	for _, r := range listed {
		if r.TaskKey == "101" {
			found = r.Queue != nil && r.Queue.ID == q.ID && r.Queue.Position == 1 && r.Queue.Total == 3
		}
	}
	if !found {
		t.Fatalf("run 101 without queue ref: %s", out)
	}
	if code, out := e.do("admin", "POST", "/api/queues/"+q.ID+"/items/101/skip", nil); code != 409 {
		t.Fatalf("skip a running item: %d %s", code, out)
	}
	if code, out := e.do("admin", "POST", "/api/queues/"+q.ID+"/bogus", nil); code != 409 {
		t.Fatalf("bogus action: %d %s", code, out)
	}
	if code, _ := e.do("admin", "POST", "/api/queues", protocol.QueueCreate{Project: "nope", ParentKey: "1"}); code != 404 {
		t.Fatalf("unknown project: %d", code)
	}
	_, out = e.do("admin", "GET", "/api/queues/"+q.ID, nil)
	if !strings.Contains(out, `"reason":"approved: go"`) {
		t.Fatalf("history misses the approval: %s", out)
	}
}

func TestQueuePropose(t *testing.T) {
	e := newQueueEnv(t)
	// running creates a run for key and leases it to w1.
	running := func(key string) string {
		t.Helper()
		id := e.run("gh", key, protocol.StatusQueued, "")
		run, err := e.s.store.Lease("w1", "", []string{"gh"}, leaseFor, 0, nil)
		if err != nil || run == nil || run.ID != id || run.Status != protocol.StatusRunning {
			t.Fatal(run, err)
		}
		return id
	}
	path := func(id string) string { return "/api/worker/runs/" + id + "/queue" }
	snapFor := func(key string) protocol.QueueSnapshot {
		return protocol.QueueSnapshot{Parent: model.Task{Key: key, Title: "Umbrella"}, Children: []model.Child{
			{Task: model.Task{Key: key + "1", Title: "A1"}},
			{Task: model.Task{Key: key + "2", Title: "A2"}, BlockedBy: []model.Blocker{{Key: key + "1"}}},
		}}
	}
	openQueues := func() int {
		t.Helper()
		qs, err := e.s.store.ListQueues("gh", true)
		if err != nil {
			t.Fatal(err)
		}
		return len(qs)
	}

	// Happy path: a running run leased by the caller proposes a queue.
	id := running("200")
	code, out := e.do("w1", "POST", path(id), snapFor("200"))
	var resp struct{ ID string }
	if json.Unmarshal([]byte(out), &resp); code != 200 || !strings.HasPrefix(resp.ID, "q") {
		t.Fatalf("propose %d %s", code, out)
	}
	q, err := e.s.store.GetQueue(resp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if q.State != "proposed" || q.ParentRun != id || q.ParentKey != e.get(id).TaskKey {
		t.Fatalf("queue = %+v", q)
	}
	if len(q.Items) != 2 || q.Items[0].Key != "2001" || q.Items[1].Key != "2002" {
		t.Fatalf("items = %+v", q.Items)
	}
	evs, _ := e.s.store.Events(id, 0, 0)
	found := false
	for _, ev := range evs {
		found = found || (ev.Kind == "info" && strings.Contains(ev.Message, "queue "+q.ID+" proposed"))
	}
	if !found {
		t.Fatalf("no proposed event: %+v", evs)
	}

	// Idempotent: a second POST returns the same open queue.
	code, out = e.do("w1", "POST", path(id), snapFor("200"))
	var again struct{ ID string }
	if json.Unmarshal([]byte(out), &again); code != 200 || again.ID != resp.ID {
		t.Fatalf("second propose %d %s", code, out)
	}
	if n := openQueues(); n != 1 {
		t.Fatalf("queues after repeat = %d", n)
	}

	// A run held by another worker: 403.
	if code, out := e.do("w2", "POST", path(id), snapFor("200")); code != 403 {
		t.Fatalf("other worker: %d %s", code, out)
	}
	// Unknown run: 404.
	if code, out := e.do("w1", "POST", path("nope"), snapFor("200")); code != 404 {
		t.Fatalf("unknown run: %d %s", code, out)
	}

	// Runs leased by w1 that are no longer running: 409 and no queue.
	for i, st := range []string{protocol.StatusCancelled, protocol.StatusFailed, protocol.StatusSucceeded, protocol.StatusQueued, protocol.StatusPending} {
		key := fmt.Sprintf("3%02d", i)
		rid := running(key)
		if err := e.s.store.SetStatus(rid, store.AnyStatus, st, "", ""); err != nil {
			t.Fatal(err)
		}
		if r := e.get(rid); r.WorkerID != "w1" || r.Status != st {
			t.Fatalf("%s setup: %+v", st, r)
		}
		if code, out := e.do("w1", "POST", path(rid), snapFor(key)); code != 409 {
			t.Fatalf("%s run: %d %s", st, code, out)
		}
		if n := openQueues(); n != 1 {
			t.Fatalf("%s run opened a queue: %d", st, n)
		}
		// Leave no queued/pending run behind for the next Lease.
		if st == protocol.StatusQueued || st == protocol.StatusPending {
			e.s.store.SetStatus(rid, store.AnyStatus, protocol.StatusCancelled, "", "")
		}
	}

	// A running run with a pending cancel: 409 and no queue.
	rid := running("400")
	if err := e.s.store.Cancel(rid); err != nil {
		t.Fatal(err)
	}
	if code, out := e.do("w1", "POST", path(rid), snapFor("400")); code != 409 || !strings.Contains(out, "cancel") {
		t.Fatalf("pending cancel: %d %s", code, out)
	}
	if n := openQueues(); n != 1 {
		t.Fatalf("cancelled run opened a queue: %d", n)
	}

	// A store failure is a 500, not a lease refusal.
	e.s.store.Close()
	if code, out := e.do("w1", "POST", path(id), snapFor("200")); code != 500 {
		t.Fatalf("closed store: %d %s", code, out)
	}
}
