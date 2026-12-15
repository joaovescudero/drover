package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
)

// GET /api/stream: one authenticated SSE stream with the deltas of runs,
// queues and workers (and, with ?run=<id>, that run's events). Every message
// is persisted in SQLite before the hub wakes the streams; the hub carries no
// data. The cursor (`id:`) is "<change_seq>.<event_seq>": the last changes.seq
// and events.id sent. A client resumes with Last-Event-ID (or ?after=) and
// gets exactly what was written after it.

// Tunables (variables so tests can shrink them).
var (
	streamHeartbeat    = 25 * time.Second // ": ping" comment, below proxies' idle timeouts
	streamQueueSize    = 256              // messages buffered per stream before it is dropped as slow
	streamWriteTimeout = 30 * time.Second // per write
	streamMaxReplay    = 5000             // a longer replay is a reset instead
	streamBatch        = 1000             // rows read per query
	changesMaxAge      = 24 * time.Hour   // retention of the changes table
	changesMaxRows     = 10000
)

// streamPrelude is the first block: a comment over 512 bytes (URLSession and
// some proxies buffer the first bytes of a response) and the reconnect delay.
var streamPrelude = []byte(": " + strings.Repeat(" ", 2048) + "\n\nretry: 3000\n\n")

// ---------------------------------------------------------------- hub

// hub wakes the open streams after the store commits a change. Each
// subscriber has a one-slot channel and Notify never blocks: a pending
// signal already means "query again".
type hub struct {
	mu   sync.Mutex
	subs map[chan struct{}]struct{}
}

func newHub() *hub { return &hub{subs: map[chan struct{}]struct{}{}} }

// Subscribe returns the signal channel and the function that unsubscribes
// (idempotent).
func (h *hub) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.subs, ch)
			h.mu.Unlock()
		})
	}
}

// Notify wakes every subscriber without blocking.
func (h *hub) Notify() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// Len is the number of subscribers.
func (h *hub) Len() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// ---------------------------------------------------------------- cursor

type streamCursor struct{ change, event int64 }

func (c streamCursor) String() string { return fmt.Sprintf("%d.%d", c.change, c.event) }

// parseCursor parses "<change_seq>.<event_seq>" (both >= 0).
func parseCursor(s string) (streamCursor, bool) {
	a, b, ok := strings.Cut(strings.TrimSpace(s), ".")
	if !ok {
		return streamCursor{}, false
	}
	c, err1 := strconv.ParseInt(a, 10, 64)
	e, err2 := strconv.ParseInt(b, 10, 64)
	if err1 != nil || err2 != nil || c < 0 || e < 0 {
		return streamCursor{}, false
	}
	return streamCursor{c, e}, true
}

func sseMessage(event string, cur *streamCursor, data []byte) []byte {
	var b strings.Builder
	b.WriteString("event: ")
	b.WriteString(event)
	b.WriteByte('\n')
	if cur != nil {
		b.WriteString("id: ")
		b.WriteString(cur.String())
		b.WriteByte('\n')
	}
	b.WriteString("data: ")
	b.Write(data)
	b.WriteString("\n\n")
	return []byte(b.String())
}

var (
	streamPing  = []byte(": ping\n\n")
	streamReset = sseMessage("reset", nil, []byte("{}"))
)

// ---------------------------------------------------------------- output

// streamOut owns the ResponseWriter once the headers are sent: a goroutine
// writes the queued messages (deadline renewed per write, then flush). The
// queue is bounded: send reports false when it is full (slow client) or the
// writer stopped, and the handler drops the stream.
type streamOut struct {
	w    http.ResponseWriter
	rc   *http.ResponseController
	q    chan []byte
	done chan struct{} // closed when the writer exits

	mu      sync.Mutex // serializes deadline changes with abort
	aborted bool
}

func newStreamOut(w http.ResponseWriter) *streamOut {
	o := &streamOut{w: w, rc: http.NewResponseController(w), q: make(chan []byte, streamQueueSize), done: make(chan struct{})}
	go o.run()
	return o
}

func (o *streamOut) run() {
	defer close(o.done)
	for b := range o.q {
		o.mu.Lock()
		if o.aborted {
			o.mu.Unlock()
			return
		}
		o.rc.SetWriteDeadline(time.Now().Add(streamWriteTimeout))
		o.mu.Unlock()
		if _, err := o.w.Write(b); err != nil {
			return
		}
		if err := o.rc.Flush(); err != nil {
			return
		}
	}
}

// send queues b without blocking.
func (o *streamOut) send(b []byte) bool {
	select {
	case <-o.done:
		return false
	default:
	}
	select {
	case o.q <- b:
		return true
	default:
		return false
	}
}

// close stops the writer and waits for it. With abort the queued messages
// are dropped and a blocked write is cut (deadline now); otherwise they are
// written first (e.g. a final reset).
func (o *streamOut) close(abort bool) {
	if abort {
		o.mu.Lock()
		o.aborted = true
		o.rc.SetWriteDeadline(time.Now())
		o.mu.Unlock()
	}
	close(o.q)
	<-o.done
}

// ---------------------------------------------------------------- handler

func (s *Server) hStream(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	runID := q.Get("run")
	raw := r.Header.Get("Last-Event-ID")
	if raw == "" {
		raw = q.Get("after")
	}
	// Subscribe before reading the cursor bounds and replaying: a change
	// committed meanwhile leaves a signal, which only costs one more query.
	sig, unsub := s.hub.Subscribe()
	defer unsub()
	projGen := s.projGen.Load()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	out := newStreamOut(w)
	abort := false
	defer func() { out.close(abort) }()
	out.send(streamPrelude)

	cur, ok, err := s.streamStart(raw, runID)
	if err != nil {
		s.log.Error("stream start", "err", err)
		return
	}
	if !ok {
		out.send(streamReset)
		return
	}
	if raw == "" {
		out.send(sseMessage("hello", &cur, []byte("{}")))
	}
	ctx := r.Context()
	tick := time.NewTicker(streamHeartbeat)
	defer tick.Stop()
	catchUp := func() bool {
		if err := s.streamCatchUp(&cur, runID, out); err != nil {
			if !errors.Is(err, errStreamSlow) {
				s.log.Error("stream", "err", err)
			}
			abort = true
			return false
		}
		return true
	}
	if raw != "" && !catchUp() {
		return
	}
	for {
		select {
		case <-ctx.Done():
			abort = true
			return
		case <-s.stopping:
			return
		case <-out.done:
			abort = true
			return
		case <-tick.C:
			if !out.send(streamPing) {
				abort = true
				return
			}
		case <-sig:
			// Project configs live in memory, not in the change log: a
			// reload that changed them is a bare "projects" message.
			if g := s.projGen.Load(); g != projGen {
				projGen = g
				if !out.send(sseMessage("projects", nil, []byte("{}"))) {
					abort = true
					return
				}
			}
			if !catchUp() {
				return
			}
		}
	}
}

// errStreamSlow: the stream's queue is full or its writer stopped.
var errStreamSlow = errors.New("stream client too slow or gone")

// streamStart resolves the starting cursor. No cursor starts "now" (no
// replay). ok is false when the client must reset: an unparseable cursor, one
// ahead of the database (recreated), one older than the retained changes, or
// a replay longer than streamMaxReplay.
func (s *Server) streamStart(raw, runID string) (streamCursor, bool, error) {
	min, max, err := s.store.ChangeBounds()
	if err != nil {
		return streamCursor{}, false, err
	}
	lastEv := int64(0)
	if runID != "" {
		if lastEv, err = s.store.LastEventID(); err != nil {
			return streamCursor{}, false, err
		}
	}
	if raw == "" {
		return streamCursor{max, lastEv}, true, nil
	}
	cur, ok := parseCursor(raw)
	if !ok || cur.change > max || cur.change < min-1 || (runID != "" && cur.event > lastEv) {
		return cur, false, nil
	}
	n, err := s.store.CountChanges(cur.change)
	if err != nil {
		return cur, false, err
	}
	if runID != "" {
		m, err := s.store.CountEvents(runID, cur.event)
		if err != nil {
			return cur, false, err
		}
		n += m
	}
	return cur, n <= streamMaxReplay, nil
}

// streamCatchUp sends everything after cur (changes, then the run's events),
// advancing cur, until both are drained. The store is read and its rows
// closed before anything is queued for the network.
func (s *Server) streamCatchUp(cur *streamCursor, runID string, out *streamOut) error {
	for {
		chs, err := s.store.Changes(cur.change, streamBatch)
		if err != nil {
			return err
		}
		msgs, err := s.changeMessages(chs)
		if err != nil {
			return err
		}
		for _, m := range msgs {
			cur.change = m.seq
			if !out.send(sseMessage(m.kind, cur, m.data)) {
				return errStreamSlow
			}
		}
		if len(chs) > 0 {
			cur.change = chs[len(chs)-1].Seq
		}
		var evs []protocol.Event
		if runID != "" {
			if evs, err = s.store.Events(runID, cur.event, streamBatch); err != nil {
				return err
			}
			for _, e := range evs {
				b, err := json.Marshal(e)
				if err != nil {
					return err
				}
				cur.event = e.ID
				if !out.send(sseMessage("event", cur, b)) {
					return errStreamSlow
				}
			}
		}
		if len(chs) < streamBatch && len(evs) < streamBatch {
			return nil
		}
	}
}

type streamMsg struct {
	seq  int64
	kind string
	data []byte
}

// changeMessages turns a batch of changes into messages with each entity's
// current state, coalescing repeated entities into their highest seq, in seq
// order. Entities that no longer exist are skipped.
func (s *Server) changeMessages(chs []store.Change) ([]streamMsg, error) {
	type key struct{ kind, id string }
	last := map[key]int64{}
	for _, c := range chs {
		last[key{c.Kind, c.RefID}] = c.Seq
	}
	keys := make([]key, 0, len(last))
	for k := range last {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return last[keys[i]] < last[keys[j]] })

	payload := map[key]any{}
	var runs []*protocol.Run
	var workers map[string]protocol.Worker
	for _, k := range keys {
		switch k.kind {
		case store.ChangeRun:
			r, err := s.store.GetRun(k.id)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			r.State = nil // as in GET /api/runs
			runs = append(runs, r)
			payload[k] = r
		case store.ChangeQueue:
			q, err := s.store.GetQueue(k.id)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			q.Events = nil // as in GET /api/queues
			payload[k] = q
		case store.ChangeWorker:
			if workers == nil {
				ws, err := s.workerList()
				if err != nil {
					return nil, err
				}
				workers = map[string]protocol.Worker{}
				for _, w := range ws {
					workers[w.ID] = w
				}
			}
			if w, ok := workers[k.id]; ok {
				payload[k] = w
			}
		}
	}
	if len(runs) > 0 {
		s.withQueueRefs(runs...)
		s.withOSAvailability(runs...)
	}
	out := make([]streamMsg, 0, len(payload))
	for _, k := range keys {
		p, ok := payload[k]
		if !ok {
			continue
		}
		b, err := json.Marshal(p)
		if err != nil {
			return nil, err
		}
		out = append(out, streamMsg{seq: last[k], kind: k.kind, data: b})
	}
	return out, nil
}

// ---------------------------------------------------------------- loop

// pruneChanges applies the changes table retention (server loop).
func (s *Server) pruneChanges() {
	if _, err := s.store.PruneChanges(changesMaxAge, changesMaxRows); err != nil {
		s.log.Error("prune changes", "err", err)
	}
}

// markWorkersOffline records a worker change for the workers that left the
// online window since the previous check (nothing is written when a worker
// goes offline, so the stream would not see it otherwise).
func (s *Server) markWorkersOffline(now time.Time) {
	s.offlineMu.Lock()
	defer s.offlineMu.Unlock()
	from, to := s.offlineChecked.Add(-onlineWithin), now.Add(-onlineWithin)
	if _, err := s.store.MarkWorkersOffline(from, to); err != nil {
		s.log.Error("mark workers offline", "err", err)
		return
	}
	s.offlineChecked = now
}

// stopStreams ends every open stream (server shutdown), so Shutdown does not
// wait for them.
func (s *Server) stopStreams() { s.stopOnce.Do(func() { close(s.stopping) }) }
