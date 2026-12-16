package server

import (
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/quota"
)

var lim = config.AutopilotLimits{MaxActiveTasks: 3, MaxTasksPerCycle: 3, MaxTasksPerDay: 10, MaxUsagePct: 80, IdleInterval: config.Duration(time.Hour)}

func TestCheckQuota(t *testing.T) {
	now := time.Now()
	later := now.Add(time.Hour)
	budget := lim
	budget.BudgetUSDPerDay = 5
	reading := func(u *model.Usage) quota.State { return quota.Evaluate(quota.Input{Usage: u, Now: now}) }
	cases := []struct {
		name   string
		lim    config.AutopilotLimits
		u      *model.Usage
		cost   float64
		reason string
		source string
	}{
		{"under limit", lim, &model.Usage{Pct: 34, HasPct: true, Window: "five_hour", Status: "allowed", ResetsAt: later, At: now}, 0, "", "subscription"},
		{"over limit", lim, &model.Usage{Pct: 85, HasPct: true, Window: "five_hour", Status: "allowed", ResetsAt: later, At: now}, 0, protocol.ReasonQuota, "subscription"},
		{"exactly at limit", lim, &model.Usage{Pct: 80, HasPct: true, Window: "five_hour", ResetsAt: later, At: now}, 0, protocol.ReasonQuota, "subscription"},
		{"rejected status", lim, &model.Usage{Pct: 10, HasPct: true, Window: "five_hour", Status: "rejected", ResetsAt: later, At: now}, 0, protocol.ReasonQuota, "subscription"},
		{"warning status", lim, &model.Usage{Pct: 10, HasPct: true, Window: "five_hour", Status: "allowed_warning", ResetsAt: later, At: now}, 0, protocol.ReasonQuota, "subscription"},
		{"expired reading counts as 0", lim, &model.Usage{Pct: 99, HasPct: true, Window: "five_hour", ResetsAt: now.Add(-time.Minute), At: now.Add(-6 * time.Hour)}, 0, "", "subscription"},
		{"no reading, no budget", lim, nil, 0, protocol.ReasonQuotaUnknown, "unknown"},
		{"no pct, no budget", lim, &model.Usage{Status: "allowed", ResetsAt: later, At: now}, 0, protocol.ReasonQuotaUnknown, "unknown"},
		{"no pct but rejected", lim, &model.Usage{Status: "rejected", ResetsAt: later, At: now}, 0, protocol.ReasonQuota, "subscription"},
		{"budget fallback ok", budget, nil, 4.99, "", "budget"},
		{"budget fallback exceeded", budget, &model.Usage{Status: "allowed", At: now}, 5, protocol.ReasonQuota, "budget"},
		{"budget also applies with pct", budget, &model.Usage{Pct: 10, HasPct: true, Window: "five_hour", ResetsAt: later, At: now}, 6, protocol.ReasonQuota, "subscription"},
	}
	for _, c := range cases {
		q := checkQuota(c.lim, reading(c.u), c.cost, now)
		if q.reason != c.reason || q.source != c.source || q.ok != (c.reason == "") {
			t.Errorf("%s: got ok=%v reason=%q source=%q detail=%q", c.name, q.ok, q.reason, q.source, q.detail)
		}
	}
	if q := checkQuota(lim, reading(&model.Usage{Pct: 85, HasPct: true, Window: "five_hour", ResetsAt: later, At: now}), 0, now); !q.resetsAt.Equal(later) || q.pct != 85 {
		t.Errorf("quota block must carry resetsAt and pct: %+v", q)
	}
}

func TestGuardsTaskLimit(t *testing.T) {
	ok := quotaState{ok: true}
	if r, _, _ := guards(lim, ok, 2, 9); r != "" {
		t.Fatalf("unexpected block %q", r)
	}
	if r, _, _ := guards(lim, ok, 3, 0); r != protocol.ReasonTaskLimit {
		t.Fatalf("active limit: %q", r)
	}
	if r, _, _ := guards(lim, ok, 0, 10); r != protocol.ReasonTaskLimit {
		t.Fatalf("daily limit: %q", r)
	}
	if r, _, _ := guards(lim, quotaState{reason: protocol.ReasonQuota}, 0, 0); r != protocol.ReasonQuota {
		t.Fatalf("quota first: %q", r)
	}
}

func TestNormTitleAndFingerprint(t *testing.T) {
	if a, b := normTitle("Fix  flaky test: Lease!"), normTitle("fix flaky test — lease"); a != b {
		t.Fatalf("%q != %q", a, b)
	}
	if normTitle("Add authentication") != "add authentication" {
		t.Fatal(normTitle("Add authentication"))
	}
	if normTitle("Ação de autenticação") != "acao de autenticacao" {
		t.Fatal(normTitle("Ação de autenticação"))
	}
	if normFingerprint("  Flaky-Lease ", "x") != "flaky-lease" || normFingerprint("", "abc") != "title:abc" {
		t.Fatal("fingerprint normalization")
	}
}

func TestQuotaStatusBlockWaitsForItsWindow(t *testing.T) {
	now := time.Now()
	soon, days := now.Add(2*time.Hour), now.Add(5*24*time.Hour)
	sq := quota.State{
		FiveHour: quota.Window{Known: true, Pct: 30, Status: model.UsageRejected, ResetsAt: soon},
		SevenDay: quota.Window{Known: true, Pct: 60, ResetsAt: days},
	}
	q := checkQuota(config.AutopilotLimits{MaxUsagePct: 95}, sq, 0, now)
	if q.ok || !q.resetsAt.Equal(soon) {
		t.Fatalf("ok=%v resetsAt=%v, want blocked until %v", q.ok, q.resetsAt, soon)
	}
}
