package model

import (
	"testing"
	"time"
)

func TestFoldUsageOrder(t *testing.T) {
	now := time.Now()
	old := &Usage{At: now.Add(-time.Minute), SevenDayPct: 72, SevenDayHasPct: true, SevenDayResetsAt: now.Add(48 * time.Hour)}
	newest := &Usage{At: now, Pct: 20, HasPct: true, Window: "five_hour"}
	for _, in := range [][]*Usage{{old, nil, newest}, {newest, old}} {
		got := FoldUsage(in)
		if got.Pct != 20 || !got.SevenDayHasPct || got.SevenDayPct != 72 {
			t.Fatalf("folded = %+v", got)
		}
	}
	if FoldUsage([]*Usage{nil}) != nil {
		t.Fatal("all nil")
	}
}

func TestMergeUsageKeepsValidWindows(t *testing.T) {
	now := time.Now()
	prev := &Usage{At: now.Add(-time.Minute), SevenDayPct: 72, SevenDayHasPct: true, SevenDayResetsAt: now.Add(48 * time.Hour),
		FiveHourPct: 10, FiveHourHasPct: true, FiveHourResetsAt: now.Add(-time.Second)}
	next := &Usage{At: now, Pct: 20, HasPct: true, Window: "five_hour"}
	got := MergeUsage(prev, next)
	if !got.SevenDayHasPct || got.SevenDayPct != 72 || got.FiveHourHasPct || got.Pct != 20 || got.Window != "five_hour" {
		t.Fatalf("merged = %+v", got)
	}
	if next.SevenDayHasPct {
		t.Fatal("next modified")
	}
	next = &Usage{At: now, SevenDayPct: 5, SevenDayHasPct: true, FiveHourPct: 1, FiveHourHasPct: true}
	if got := MergeUsage(prev, next); got != next {
		t.Fatalf("merged = %+v", got)
	}
	if MergeUsage(nil, next) != next || MergeUsage(prev, nil) != nil {
		t.Fatal("nil handling")
	}
}

func TestMergeUsageTreatsBothWindowsAlike(t *testing.T) {
	now := time.Now()
	later := now.Add(72 * time.Hour)
	prev := &Usage{At: now.Add(-time.Minute),
		FiveHourPct: 10, FiveHourHasPct: true, FiveHourResetsAt: now.Add(time.Hour), FiveHourStatus: "allowed",
		SevenDayPct: 72, SevenDayHasPct: true, SevenDayResetsAt: now.Add(48 * time.Hour), SevenDayStatus: "allowed"}
	next := &Usage{At: now, FiveHourResetsAt: later, FiveHourStatus: "rejected", SevenDayResetsAt: later, SevenDayStatus: "rejected"}
	got := MergeUsage(prev, next)
	if got.FiveHourPct != 10 || !got.FiveHourResetsAt.Equal(later) || got.FiveHourStatus != "rejected" {
		t.Errorf("five-hour = %v %v %q", got.FiveHourPct, got.FiveHourResetsAt, got.FiveHourStatus)
	}
	if got.SevenDayPct != 72 || !got.SevenDayResetsAt.Equal(later) || got.SevenDayStatus != "rejected" {
		t.Errorf("seven-day = %v %v %q", got.SevenDayPct, got.SevenDayResetsAt, got.SevenDayStatus)
	}
}
