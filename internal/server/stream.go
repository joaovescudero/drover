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

var (
	streamHeartbeat    = 25 * time.Second
	streamQueueSize    = 256
	streamWriteTimeout = 30 * time.Second
	streamMaxReplay    = 5000
	streamBatch        = 1000
	changesMaxAge      = 24 * time.Hour
	changesMaxRows     = 10000
)

var streamPrelude = []byte(": " + strings.Repeat(" ", 2048) + "\n\nretry: 3000\n\n")

type hub struct {
	mu   sync.Mutex
	subs map[chan struct{}]struct{}
}

func newHub() *hub { return &hub{subs: map[chan struct{}]struct{}{}} }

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

type streamCursor struct{ change, event int64 }

func (c streamCursor) String() string { return fmt.Sprintf("%d.%d", c.change, c.event) }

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

var streamEventFor = map[string]string{
	store.ChangeRun:            protocol.StreamRun,
	store.ChangeQueue:          protocol.StreamQueue,
	store.ChangeWorker:         protocol.StreamWorker,
	store.ChangePairing:        protocol.StreamPairing,
	store.ChangeSecretTransfer: protocol.StreamSecretTransfer,
	store.ChangeRemoteLogin:    protocol.StreamRemoteLogin,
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
	streamReset = sseMessage(protocol.StreamReset, nil, []byte("{}"))
)

type streamOut struct {
	w    http.ResponseWriter
	rc   *http.ResponseController
	q    chan []byte
	done chan struct{}

	mu      sync.Mutex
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

func (s *Server) hStream(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	runID := q.Get("run")
	raw := r.Header.Get("Last-Event-ID")
	if raw == "" {
		raw = q.Get("after")
	}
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
		out.send(sseMessage(protocol.StreamHello, &cur, []byte("{}")))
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
			if g := s.projGen.Load(); g != projGen {
				projGen = g
				if !out.send(sseMessage(protocol.StreamProjects, nil, []byte("{}"))) {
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

var errStreamSlow = errors.New("stream client too slow or gone")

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
				if !out.send(sseMessage(protocol.StreamEvent, cur, b)) {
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
			r, err := s.store.RunSummary(k.id)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			runs = append(runs, r)
			payload[k] = r
		case store.ChangeQueue:
			q, err := s.store.QueueSummary(k.id)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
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
		case store.ChangePairing:
			p, err := s.store.Pairing(k.id)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			payload[k] = p
		case store.ChangeSecretTransfer:
			t, err := s.store.SecretTransfer(k.id)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			payload[k] = publicTransfer(t)
		case store.ChangeRemoteLogin:
			l, err := s.store.Login(k.id)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			payload[k] = l
		}
	}
	s.runListView(runs...)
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
		out = append(out, streamMsg{seq: last[k], kind: streamEventFor[k.kind], data: b})
	}
	return out, nil
}

func (s *Server) pruneChanges() {
	if _, err := s.store.PruneChanges(changesMaxAge, changesMaxRows); err != nil {
		s.log.Error("prune changes", "err", err)
	}
}

func (s *Server) markWorkersOffline(now time.Time) {
	s.offlineMu.Lock()
	defer s.offlineMu.Unlock()
	from, to := s.offlineChecked.Add(-protocol.WorkerOnlineWindow), now.Add(-protocol.WorkerOnlineWindow)
	if _, err := s.store.MarkWorkersOffline(from, to); err != nil {
		s.log.Error("mark workers offline", "err", err)
		return
	}
	s.offlineChecked = now
}

func (s *Server) stopStreams() { s.stopOnce.Do(func() { close(s.stopping) }) }
