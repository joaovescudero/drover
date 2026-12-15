package worker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/protocol"
)

// slotSink records SlotWait calls (#251).
type slotSink struct {
	mu    sync.Mutex
	calls []bool
	// if set, SlotWait(true) closes entered and hangs until block is closed
	entered, block chan struct{}
}

func (s *slotSink) Event(step, kind, msg string) {}

func (s *slotSink) SlotWait(on bool) {
	if on && s.block != nil {
		close(s.entered)
		<-s.block
	}
	s.mu.Lock()
	s.calls = append(s.calls, on)
	s.mu.Unlock()
}

func (s *slotSink) got() []bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]bool(nil), s.calls...)
}

// sinkRunner records the SlotWait calls made before the agent started.
type sinkRunner struct {
	sink    *slotSink
	atStart []bool
}

func (r *sinkRunner) Run(ctx context.Context, req agent.Request, on func(agent.Event)) (*agent.Result, error) {
	r.atStart = r.sink.got()
	return &agent.Result{Output: "ok"}, nil
}

func TestSlotRunnerSlotWait(t *testing.T) {
	t.Run("free slot: no wait shown", func(t *testing.T) {
		sink := &slotSink{}
		s := &slotRunner{Runner: &nopRunner{}, slots: newSlotSem(1), rep: sink}
		if _, err := s.Run(context.Background(), agent.Request{}, nil); err != nil {
			t.Fatal(err)
		}
		if got := sink.got(); len(got) != 0 {
			t.Fatalf("SlotWait calls = %v", got)
		}
	})
	t.Run("waits then gets the slot", func(t *testing.T) {
		slots := newSlotSem(1)
		if !slots.tryAcquire() {
			t.Fatal("slot")
		}
		sink := &slotSink{}
		inner := &sinkRunner{sink: sink}
		s := &slotRunner{Runner: inner, slots: slots, rep: sink}
		done := make(chan error, 1)
		go func() {
			_, err := s.Run(context.Background(), agent.Request{}, nil)
			done <- err
		}()
		waitCond(t, "wait shown", func() bool { return len(sink.got()) == 1 })
		if got := sink.got(); !got[0] {
			t.Fatalf("SlotWait calls = %v", got)
		}
		slots.release()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		// the wait is cleared before the agent starts, not after it ends
		if got := inner.atStart; len(got) != 2 || !got[0] || got[1] {
			t.Fatalf("SlotWait calls when the agent started = %v", got)
		}
		if got := sink.got(); len(got) != 2 {
			t.Fatalf("SlotWait calls = %v", got)
		}
	})
	t.Run("slow update does not delay taking the slot", func(t *testing.T) {
		slots := newSlotSem(1)
		if !slots.tryAcquire() {
			t.Fatal("slot")
		}
		sink := &slotSink{entered: make(chan struct{}), block: make(chan struct{})}
		inner := &sinkRunner{sink: sink}
		s := &slotRunner{Runner: inner, slots: slots, rep: sink}
		done := make(chan error, 1)
		go func() {
			_, err := s.Run(context.Background(), agent.Request{}, nil)
			done <- err
		}()
		<-sink.entered
		slots.release()
		// taken while SlotWait(true) is still in flight
		waitCond(t, "slot taken", func() bool { return slots.busy() == 1 })
		close(sink.block)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if got := inner.atStart; len(got) != 2 || !got[0] || got[1] {
			t.Fatalf("SlotWait calls when the agent started = %v", got)
		}
	})
	t.Run("cancelled while waiting", func(t *testing.T) {
		slots := newSlotSem(1)
		if !slots.tryAcquire() {
			t.Fatal("slot")
		}
		sink := &slotSink{}
		s := &slotRunner{Runner: &nopRunner{}, slots: slots, rep: sink}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := s.Run(ctx, agent.Request{}, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		if got := sink.got(); len(got) != 2 || !got[0] || got[1] {
			t.Fatalf("SlotWait calls = %v", got)
		}
	})
}

func TestReporterSlotWait(t *testing.T) {
	decode := func(t *testing.T, rs *resultServer) []protocol.RunUpdate {
		t.Helper()
		rs.mu.Lock()
		defer rs.mu.Unlock()
		var out []protocol.RunUpdate
		for _, b := range rs.bodies {
			var u protocol.RunUpdate
			if err := json.Unmarshal(b, &u); err != nil {
				t.Fatal(err)
			}
			out = append(out, u)
		}
		return out
	}
	t.Run("on then off", func(t *testing.T) {
		rs := newResultServer(t, "/api/worker/runs/r1/update")
		rep := newReporter(client.New(rs.srv.URL, strings.Repeat("t", 20)), "r1")
		defer rep.Close()
		rep.last = protocol.RunUpdate{Status: protocol.StatusRunning, CurrentStep: "implement", Message: "implementando", CostUSD: 1.5}
		w := &Worker{reps: map[string]*reporter{"r1": rep}}

		rep.SlotWait(true)
		if rep.last.WaitingFor != "" || rep.last.Message != "implementando" {
			t.Fatalf("last changed: %+v", rep.last)
		}
		if n := w.busyRuns(); n != 1 {
			t.Fatalf("busyRuns = %d, want 1", n)
		}
		rep.SlotWait(false)

		ups := decode(t, rs)
		if len(ups) != 2 {
			t.Fatalf("updates = %+v", ups)
		}
		on, off := ups[0], ups[1]
		if on.WaitingFor != "slot" || on.Message != slotWaitMessage || on.Status != protocol.StatusRunning || on.CurrentStep != "implement" || on.CostUSD != 1.5 {
			t.Fatalf("on = %+v", on)
		}
		if off.WaitingFor != "" || off.Message != "implementando" || off.Status != protocol.StatusRunning || off.CurrentStep != "implement" {
			t.Fatalf("off = %+v", off)
		}
	})
	for _, tc := range []struct {
		name string
		last protocol.RunUpdate
	}{
		{"not started", protocol.RunUpdate{}},
		{"terminal", protocol.RunUpdate{Status: protocol.StatusCancelled}},
		{"other wait", protocol.RunUpdate{Status: protocol.StatusRunning, WaitingFor: "quota"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rs := newResultServer(t, "/api/worker/runs/r1/update")
			rep := newReporter(client.New(rs.srv.URL, strings.Repeat("t", 20)), "r1")
			defer rep.Close()
			rep.last = tc.last
			rep.SlotWait(true)
			rep.SlotWait(false)
			if n := rs.count(); n != 0 {
				t.Fatalf("calls = %d", n)
			}
		})
	}
	t.Run("send failure is ignored", func(t *testing.T) {
		rs := newResultServer(t, "/api/worker/runs/r1/update", 500, 500)
		rep := newReporter(client.New(rs.srv.URL, strings.Repeat("t", 20)), "r1")
		defer rep.Close()
		rep.last = protocol.RunUpdate{Status: protocol.StatusRunning}
		rep.SlotWait(true)
		rep.SlotWait(false)
		if n := rs.count(); n != 2 {
			t.Fatalf("calls = %d", n)
		}
	})
}
