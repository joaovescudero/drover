package worker

import (
	"context"
	"testing"
	"time"
)

func TestSlotSemResize(t *testing.T) {
	s := newSlotSem(1)
	if !s.tryAcquire() || s.tryAcquire() {
		t.Fatal("limit 1: want exactly one slot")
	}
	got := make(chan error, 1)
	go func() { got <- s.acquire(context.Background()) }()
	select {
	case <-got:
		t.Fatal("acquired past the limit")
	case <-time.After(50 * time.Millisecond):
	}
	s.setLimit(2) // raising the limit wakes the waiter
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter not woken by a higher limit")
	}
	if s.busy() != 2 {
		t.Fatalf("busy = %d", s.busy())
	}
	s.setLimit(1) // lowering keeps running agents, blocks new ones
	s.release()
	if s.tryAcquire() {
		t.Fatal("1 busy at limit 1: no free slot")
	}
	s.release()
	if !s.tryAcquire() {
		t.Fatal("slot free again")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.acquire(ctx); err == nil {
		t.Fatal("cancelled acquire must fail")
	}
}
