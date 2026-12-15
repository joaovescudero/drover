package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/queue"
	"github.com/joaovescudero/drover/internal/store"
)

type streamEnv struct {
	s     *Server
	ts    *httptest.Server
	admin string
}

func newStreamEnv(t *testing.T) *streamEnv {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	admin := strings.Repeat("a", 20)
	t.Setenv("T_STREAM_ADMIN", admin)
	t.Setenv("T_STREAM_W1", strings.Repeat("b", 20))
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_STREAM_ADMIN", Workers: map[string]string{"w1": "osenv:T_STREAM_W1"}}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	t.Cleanup(func() {
		ts.CloseClientConnections()
		ts.Close()
		s.store.Close()
	})
	return &streamEnv{s: s, ts: ts, admin: admin}
}

// sseMsg is one parsed SSE block; comments come as their own entries.
type sseMsg struct {
	comment         string
	event, id, data string
	retry           string
}

type sseClient struct {
	resp   *http.Response
	cancel context.CancelFunc
	msgs   chan sseMsg
	done   chan struct{} // closed at EOF / read error
}

func (e *streamEnv) open(t *testing.T, query, lastID string) *sseClient {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", e.ts.URL+"/api/stream"+query, nil)
	req.Header.Set("Authorization", "Bearer "+e.admin)
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		cancel()
		t.Fatalf("status %d", resp.StatusCode)
	}
	c := &sseClient{resp: resp, cancel: cancel, msgs: make(chan sseMsg, 100000), done: make(chan struct{})}
	go c.read()
	t.Cleanup(c.close)
	return c
}

func (c *sseClient) close() {
	c.cancel()
	c.resp.Body.Close()
}

func (c *sseClient) read() {
	defer close(c.done)
	br := bufio.NewReader(c.resp.Body)
	var m sseMsg
	has := false
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimSuffix(line, "\n")
		switch {
		case line == "":
			if has {
				c.msgs <- m
			}
			m, has = sseMsg{}, false
		case strings.HasPrefix(line, ":"):
			c.msgs <- sseMsg{comment: line}
		default:
			k, v, _ := strings.Cut(line, ":")
			v = strings.TrimPrefix(v, " ")
			switch k {
			case "event":
				m.event = v
			case "id":
				m.id = v
			case "data":
				m.data = v
			case "retry":
				m.retry = v
			}
			has = true
		}
	}
}

// next returns the next non-comment message (or fails after d).
func (c *sseClient) next(t *testing.T, d time.Duration) sseMsg {
	t.Helper()
	timer := time.After(d)
	for {
		select {
		case m := <-c.msgs:
			if m.comment != "" || m.retry != "" {
				continue
			}
			return m
		case <-timer:
			t.Fatal("timeout waiting for a stream message")
		}
	}
}

// until returns the first message matching f.
func (c *sseClient) until(t *testing.T, f func(sseMsg) bool) sseMsg {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		m := c.next(t, time.Until(deadline))
		if f(m) {
			return m
		}
	}
}

// quiet fails if a non-comment message arrives within d.
func (c *sseClient) quiet(t *testing.T, d time.Duration) {
	t.Helper()
	timer := time.After(d)
	for {
		select {
		case m := <-c.msgs:
			if m.comment != "" || m.retry != "" {
				continue
			}
			t.Fatalf("unexpected message %+v", m)
		case <-timer:
			return
		}
	}
}

// waitEOF waits for the server to end the stream.
func (c *sseClient) waitEOF(t *testing.T) {
	t.Helper()
	select {
	case <-c.done:
	case <-time.After(5 * time.Second):
		t.Fatal("stream not closed")
	}
}

func cursorOf(t *testing.T, id string) streamCursor {
	t.Helper()
	c, ok := parseCursor(id)
	if !ok {
		t.Fatalf("bad id %q", id)
	}
	return c
}

func decodeRun(t *testing.T, m sseMsg) protocol.Run {
	t.Helper()
	var r protocol.Run
	if err := json.Unmarshal([]byte(m.data), &r); err != nil {
		t.Fatalf("run payload %q: %v", m.data, err)
	}
	return r
}

func waitHubLen(t *testing.T, s *Server, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for s.hub.Len() != n {
		if time.Now().After(deadline) {
			t.Fatalf("hub subscribers = %d, want %d", s.hub.Len(), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStreamAuth(t *testing.T) {
	e := newStreamEnv(t)
	for _, tok := range []string{"", "wrong-token-wrong-token"} {
		req, _ := http.NewRequest("GET", e.ts.URL+"/api/stream", nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]string
		json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if resp.StatusCode != 401 || resp.Header.Get("Content-Type") != "application/json" || body["error"] != "unauthorized" {
			t.Fatalf("token %q: %d %s %v", tok, resp.StatusCode, resp.Header.Get("Content-Type"), body)
		}
	}
}

func TestStreamHeadersPaddingHello(t *testing.T) {
	e := newStreamEnv(t)
	run, _ := e.s.store.CreateRun("acme", "A-1", "", "", "", protocol.StatusPending, nil)
	c := e.open(t, "", "")
	h := c.resp.Header
	if h.Get("Content-Type") != "text/event-stream" || h.Get("Cache-Control") != "no-cache" || h.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("headers %v", h)
	}
	first := <-c.msgs
	if !strings.HasPrefix(first.comment, ":") || len(first.comment) <= 512 {
		t.Fatalf("first block %d bytes: %q", len(first.comment), first.comment)
	}
	if m := <-c.msgs; m.retry != "3000" {
		t.Fatalf("retry = %+v", m)
	}
	hello := c.next(t, 5*time.Second)
	if hello.event != "hello" {
		t.Fatalf("hello = %+v", hello)
	}
	// no replay: the run created before is not sent, the cursor is "now"
	_, max, _ := e.s.store.ChangeBounds()
	if cur := cursorOf(t, hello.id); cur.change != max || max == 0 {
		t.Fatalf("hello id %s, max %d", hello.id, max)
	}
	c.quiet(t, 200*time.Millisecond)
	_ = run
}

func TestStreamRunChanges(t *testing.T) {
	e := newStreamEnv(t)
	st := e.s.store
	run, err := st.CreateRun("acme", "A-1", "", "", "", protocol.StatusPending, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := e.open(t, "", "")
	hello := c.until(t, func(m sseMsg) bool { return m.event == "hello" })
	last := cursorOf(t, hello.id).change

	expect := func(what string, f func(protocol.Run) bool) {
		t.Helper()
		m := c.until(t, func(m sseMsg) bool { return m.event == "run" })
		r := decodeRun(t, m)
		cur := cursorOf(t, m.id)
		if r.ID != run.ID || !f(r) || cur.change <= last {
			t.Fatalf("%s: run %+v id %s (last %d)", what, r, m.id, last)
		}
		last = cur.change
	}
	if err := st.SetStatus(run.ID, store.AnyStatus, protocol.StatusQueued, "", "go"); err != nil {
		t.Fatal(err)
	}
	expect("queued", func(r protocol.Run) bool { return r.Status == protocol.StatusQueued })
	leased, err := st.Lease("w1", "", []string{"acme"}, time.Minute, time.Minute, nil)
	if err != nil || leased == nil {
		t.Fatalf("lease %v %v", leased, err)
	}
	expect("running", func(r protocol.Run) bool { return r.Status == protocol.StatusRunning && r.WorkerID == "w1" })
	if err := st.UpdateRun(run.ID, "w1", protocol.RunUpdate{Status: protocol.StatusRunning, CurrentStep: "gate", WaitingFor: "approval", Message: "go?"}); err != nil {
		t.Fatal(err)
	}
	expect("waiting", func(r protocol.Run) bool { return r.WaitingFor == "approval" && r.Message == "go?" && r.State == nil })
	if ok, err := st.Decide(protocol.Decision{RunID: run.ID, Key: "gate#1", Approved: true}); !ok || err != nil {
		t.Fatalf("decide %v %v", ok, err)
	}
	expect("decided", func(r protocol.Run) bool { return r.WaitingFor == "approval" })
}

func TestStreamQueueChanges(t *testing.T) {
	e := newStreamEnv(t)
	st := e.s.store
	c := e.open(t, "", "")
	c.until(t, func(m sseMsg) bool { return m.event == "hello" })
	q, _, err := st.CreateQueue("acme", "P-1", "Parent", "", "", "adopted")
	if err != nil {
		t.Fatal(err)
	}
	wantQueue := func(f func(protocol.Queue) bool) {
		t.Helper()
		c.until(t, func(m sseMsg) bool {
			if m.event != "queue" {
				return false
			}
			var got protocol.Queue
			json.Unmarshal([]byte(m.data), &got)
			return got.ID == q.ID && got.Events == nil && f(got)
		})
	}
	wantQueue(func(g protocol.Queue) bool { return g.State == queue.Proposed })
	snap := protocol.QueueSnapshot{Parent: model.Task{Key: "P-1", Title: "Parent"},
		Children: []model.Child{{Task: model.Task{Key: "C-1", Title: "child"}}}}
	if err := st.SyncQueue(q.ID, snap, store.QueueConfig{}); err != nil {
		t.Fatal(err)
	}
	wantQueue(func(g protocol.Queue) bool { return len(g.Items) == 1 })
	if err := st.ActQueue(q.ID, queue.ActionCancel, "", "stop", store.QueueConfig{}); err != nil {
		t.Fatal(err)
	}
	wantQueue(func(g protocol.Queue) bool { return g.State == queue.Cancelled })
}

func TestStreamWorkerChanges(t *testing.T) {
	e := newStreamEnv(t)
	st := e.s.store
	hb := protocol.HeartbeatRequest{Hostname: "h", Projects: []string{"acme"}, ActiveRuns: []string{}, Capacity: 2, Version: "v1",
		Stats: &protocol.HostStats{}}
	if err := st.Heartbeat("w1", hb); err != nil {
		t.Fatal(err)
	}
	c := e.open(t, "", "")
	c.until(t, func(m sseMsg) bool { return m.event == "hello" })
	wantWorker := func(f func(protocol.Worker) bool) {
		t.Helper()
		m := c.until(t, func(m sseMsg) bool { return m.event == "worker" })
		var w protocol.Worker
		json.Unmarshal([]byte(m.data), &w)
		if w.ID != "w1" || !f(w) {
			t.Fatalf("worker %+v", w)
		}
	}
	// same relevant fields, only stats moved: nothing
	hb.Stats = &protocol.HostStats{Cores: 8, Load1: 3}
	if err := st.Heartbeat("w1", hb); err != nil {
		t.Fatal(err)
	}
	c.quiet(t, 200*time.Millisecond)
	hb.ActiveRuns = []string{"r1"}
	if err := st.Heartbeat("w1", hb); err != nil {
		t.Fatal(err)
	}
	wantWorker(func(w protocol.Worker) bool { return w.Online && len(w.ActiveRuns) == 1 })
	// the loop tick after the online window: offline
	e.s.markWorkersOffline(time.Now().Add(onlineWithin + time.Second))
	m := c.until(t, func(m sseMsg) bool { return m.event == "worker" })
	if !strings.Contains(m.data, `"id":"w1"`) {
		t.Fatalf("offline message %s", m.data)
	}
	// a later tick does not report it again
	e.s.markWorkersOffline(time.Now().Add(onlineWithin + 20*time.Second))
	c.quiet(t, 200*time.Millisecond)
	// settings and "update now" also reach the stream
	cap1 := 1
	if _, err := st.SetWorkerSettings("w1", protocol.WorkerSettings{Capacity: &cap1}); err != nil {
		t.Fatal(err)
	}
	wantWorker(func(w protocol.Worker) bool { return w.Settings.Capacity != nil && *w.Settings.Capacity == 1 })
}

func TestStreamRunEvents(t *testing.T) {
	e := newStreamEnv(t)
	st := e.s.store
	a, _ := st.CreateRun("acme", "A-1", "", "", "", protocol.StatusPending, nil)
	b, _ := st.CreateRun("acme", "B-1", "", "", "", protocol.StatusPending, nil)
	c := e.open(t, "?run="+a.ID, "")
	c.until(t, func(m sseMsg) bool { return m.event == "hello" })
	st.AddEvents(a.ID, []protocol.Event{{Kind: "info", Message: "a1"}, {Kind: "info", Message: "a2"}})
	st.AddEvents(b.ID, []protocol.Event{{Kind: "info", Message: "b1"}})
	st.AddEvents(a.ID, []protocol.Event{{Kind: "info", Message: "a3"}})
	var got []string
	var lastEv int64
	for len(got) < 3 {
		m := c.next(t, 5*time.Second)
		if m.event != "event" {
			t.Fatalf("unexpected %+v", m)
		}
		var ev protocol.Event
		json.Unmarshal([]byte(m.data), &ev)
		if ev.RunID != a.ID || cursorOf(t, m.id).event != ev.ID || ev.ID <= lastEv {
			t.Fatalf("event %+v id %s", ev, m.id)
		}
		lastEv = ev.ID
		got = append(got, ev.Message)
	}
	if strings.Join(got, ",") != "a1,a2,a3" {
		t.Fatalf("events %v", got)
	}
	c.quiet(t, 200*time.Millisecond)
}

// Resume with Last-Event-ID while another goroutine keeps writing: the union
// of both connections has every change seq and event id exactly once.
func TestStreamResume(t *testing.T) {
	e := newStreamEnv(t)
	st := e.s.store
	run, _ := st.CreateRun("acme", "A-1", "", "", "", protocol.StatusPending, nil)
	var runs []string
	const writes = 60
	for i := 0; i < writes; i++ {
		r, _ := st.CreateRun("acme", fmt.Sprintf("R-%d", i), "", "", "", protocol.StatusPending, nil)
		runs = append(runs, r.ID)
	}
	c1 := e.open(t, "?run="+run.ID, "")
	c1.until(t, func(m sseMsg) bool { return m.event == "hello" })

	// every write: one change (a distinct run, so nothing coalesces) + one event
	write := func(i int) {
		id := runs[i]
		if err := st.SetStatus(id, store.AnyStatus, protocol.StatusPending, "", fmt.Sprintf("m%d", i)); err != nil {
			t.Error(err)
		}
		st.AddEvents(run.ID, []protocol.Event{{Kind: "info", Message: fmt.Sprintf("e%d", i)}})
	}
	seenChanges := map[int64]int{}
	seenEvents := map[int64]int{}
	record := func(m sseMsg) {
		switch m.event {
		case "run":
			seenChanges[cursorOf(t, m.id).change]++
		case "event":
			var ev protocol.Event
			json.Unmarshal([]byte(m.data), &ev)
			seenEvents[ev.ID]++
		}
	}
	for i := 0; i < 10; i++ {
		write(i)
	}
	var lastID string
	for n := 0; n < 20; n++ { // 10 runs + 10 events
		m := c1.next(t, 5*time.Second)
		record(m)
		lastID = m.id
	}
	c1.close()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 10; i < writes; i++ {
			write(i)
		}
	}()
	time.Sleep(5 * time.Millisecond)
	c2 := e.open(t, "?run="+run.ID, lastID)
	wg.Wait()
	_, maxChange, _ := st.ChangeBounds()
	maxEvent, _ := st.LastEventID()
	for {
		m := c2.next(t, 5*time.Second)
		record(m)
		cur := cursorOf(t, m.id)
		if cur.change == maxChange && cur.event == maxEvent {
			break
		}
	}
	c2.quiet(t, 200*time.Millisecond)

	// expected: every change after the first hello and every event of run
	all, _ := st.Changes(0, 0)
	evs, _ := st.Events(run.ID, 0, 0)
	for _, ch := range all {
		if ch.Seq <= int64(len(runs)+1) {
			continue // creations before the stream opened
		}
		if seenChanges[ch.Seq] != 1 {
			t.Errorf("change %d seen %d times", ch.Seq, seenChanges[ch.Seq])
		}
	}
	for _, ev := range evs {
		if seenEvents[ev.ID] != 1 {
			t.Errorf("event %d seen %d times", ev.ID, seenEvents[ev.ID])
		}
	}
	if len(evs) != writes {
		t.Fatalf("events = %d", len(evs))
	}
}

func TestStreamReset(t *testing.T) {
	e := newStreamEnv(t)
	st := e.s.store
	for i := 0; i < 5; i++ {
		st.CreateRun("acme", fmt.Sprintf("R-%d", i), "", "", "", protocol.StatusPending, nil)
	}
	expectReset := func(name, query, id string) {
		t.Helper()
		c := e.open(t, query, id)
		m := c.next(t, 5*time.Second)
		if m.event != "reset" || m.data != "{}" {
			t.Fatalf("%s: got %+v", name, m)
		}
		c.waitEOF(t)
	}
	expectReset("malformed", "", "garbage")
	expectReset("malformed after=", "?after=1", "")
	expectReset("ahead of the database", "", "999.0")
	ev, _ := st.LastEventID()
	expectReset("event ahead", "?run=x", fmt.Sprintf("1.%d", ev+10))
	if _, err := st.PruneChanges(0, 2); err != nil {
		t.Fatal(err)
	}
	expectReset("older than retention", "", "1.0")

	// a still valid cursor right at the edge replays
	min, _, _ := st.ChangeBounds()
	c := e.open(t, "", fmt.Sprintf("%d.0", min-1))
	if m := c.next(t, 5*time.Second); m.event != "run" || cursorOf(t, m.id).change != min {
		t.Fatalf("edge replay %+v", m)
	}

	// too long a replay is a reset too
	old := streamMaxReplay
	streamMaxReplay = 1
	defer func() { streamMaxReplay = old }()
	expectReset("replay too long", "", fmt.Sprintf("%d.0", min-1))
}

func TestStreamHeartbeat(t *testing.T) {
	old := streamHeartbeat
	streamHeartbeat = 50 * time.Millisecond
	defer func() { streamHeartbeat = old }()
	e := newStreamEnv(t)
	c := e.open(t, "", "")
	timer := time.After(5 * time.Second)
	pings := 0
	for pings < 2 {
		select {
		case m := <-c.msgs:
			if m.comment == ": ping" {
				pings++
			}
		case <-timer:
			t.Fatal("no heartbeat")
		}
	}
}

// A client that stops reading is dropped (its queue fills) without blocking
// the hub or the other streams.
func TestStreamSlowClient(t *testing.T) {
	oldQ, oldW := streamQueueSize, streamWriteTimeout
	streamQueueSize, streamWriteTimeout = 4, 2*time.Second
	defer func() { streamQueueSize, streamWriteTimeout = oldQ, oldW }()
	e := newStreamEnv(t)
	st := e.s.store

	// slow: raw request whose body is never read
	req, _ := http.NewRequest("GET", e.ts.URL+"/api/stream", nil)
	req.Header.Set("Authorization", "Bearer "+e.admin)
	slow, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Body.Close()
	fast := e.open(t, "", "")
	fast.until(t, func(m sseMsg) bool { return m.event == "hello" })
	waitHubLen(t, e.s, 2)

	big := strings.Repeat("x", 128<<10)
	var ids []string
	for i := 0; i < 400; i++ {
		r, err := st.CreateRun("acme", fmt.Sprintf("S-%d", i), "", "", "", protocol.StatusPending, nil)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.ID)
		if err := st.SetStatus(r.ID, store.AnyStatus, protocol.StatusPending, "", big); err != nil {
			t.Fatal(err)
		}
		// the fast client keeps up
		fast.until(t, func(m sseMsg) bool {
			return m.event == "run" && strings.Contains(m.data, r.ID) && strings.Contains(m.data, big[:100])
		})
		if e.s.hub.Len() == 1 && i > 10 {
			break
		}
	}
	waitHubLen(t, e.s, 1)
	// still live
	st.SetStatus(ids[0], store.AnyStatus, protocol.StatusQueued, "", "after")
	fast.until(t, func(m sseMsg) bool { return m.event == "run" && strings.Contains(m.data, `"message":"after"`) })
}

func TestStreamClientDisconnect(t *testing.T) {
	e := newStreamEnv(t)
	c := e.open(t, "?run=x", "")
	c.until(t, func(m sseMsg) bool { return m.event == "hello" })
	waitHubLen(t, e.s, 1)
	c.close()
	waitHubLen(t, e.s, 0)
}

func TestStreamShutdown(t *testing.T) {
	e := newStreamEnv(t)
	c := e.open(t, "", "")
	c.until(t, func(m sseMsg) bool { return m.event == "hello" })
	e.s.stopStreams()
	c.waitEOF(t)
	waitHubLen(t, e.s, 0)
}

func TestParseCursor(t *testing.T) {
	for in, want := range map[string]bool{"1.2": true, "0.0": true, " 3.4 ": true, "1": false, "a.b": false, "-1.0": false, "1.2.3": false, "": false} {
		if _, ok := parseCursor(in); ok != want {
			t.Errorf("parseCursor(%q) ok=%v", in, ok)
		}
	}
	if c, _ := parseCursor("1532.88210"); c.String() != "1532.88210" {
		t.Fatal(c)
	}
}

func TestHubNotifyNeverBlocks(t *testing.T) {
	h := newHub()
	ch, cancel := h.Subscribe()
	for i := 0; i < 10; i++ {
		h.Notify() // nobody reads: must not block
	}
	if len(ch) != 1 {
		t.Fatalf("pending signals = %d", len(ch))
	}
	cancel()
	cancel()
	if h.Len() != 0 {
		t.Fatal("still subscribed")
	}
}
