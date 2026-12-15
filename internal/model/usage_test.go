package model

import (
	"testing"
	"time"
)

func TestMergeUsageKeepsValidWindows(t *testing.T) {
	now := time.Now()
	prev := &Usage{At: now.Add(-time.Minute), SevenDayPct: 72, SevenDayHasPct: true, SevenDayResetsAt: now.Add(48 * time.Hour),
		FiveHourPct: 10, FiveHourHasPct: true, FiveHourResetsAt: now.Add(-time.Second)}
	next := &Usage{At: now, Pct: 20, HasPct: true, Window: "five_hour"}
	got := MergeUsage(prev, next, now)
	if !got.SevenDayHasPct || got.SevenDayPct != 72 || got.FiveHourHasPct || got.Pct != 20 || got.Window != "five_hour" {
		t.Fatalf("merged = %+v", got)
	}
	if next.SevenDayHasPct {
		t.Fatal("next modified")
	}
	// a window present in next wins; nothing to keep returns next itself
	next = &Usage{At: now, SevenDayPct: 5, SevenDayHasPct: true, FiveHourPct: 1, FiveHourHasPct: true}
	if got := MergeUsage(prev, next, now); got != next {
		t.Fatalf("merged = %+v", got)
	}
	if MergeUsage(nil, next, now) != next || MergeUsage(prev, nil, now) != nil {
		t.Fatal("nil handling")
	}
}
