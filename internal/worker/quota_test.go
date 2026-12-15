package worker

import (
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/quota"
)

// TestQuotaGateUsesNewestReading: the gate re-evaluates the server's state
// with a newer local reading of any project on the same subscription.
func TestQuotaGateUsesNewestReading(t *testing.T) {
	now := time.Now()
	sub := func(id string) *config.Bundle {
		b := &config.Bundle{}
		b.Project.ID, b.Project.AI.Subscription = id, &config.Subscription{ID: "shared"}
		return b
	}
	w := &Worker{bundles: map[string]*config.Bundle{"a": sub("a"), "b": sub("b")}, usage: map[string]*model.Usage{}}
	gate := w.quotaGate("a")
	if b, _ := gate(); b {
		t.Fatal("blocked without a server state")
	}
	w.quotaSubs = map[string]string{"a": "shared", "b": "shared"}
	w.quota = map[string]*quota.State{"shared": {Subscription: "shared", Caps: quota.Caps{Max7dPct: 70},
		Usage: &model.Usage{At: now.Add(-time.Minute), SevenDayPct: 50, SevenDayHasPct: true, SevenDayResetsAt: now.Add(time.Hour)}}}
	if b, _ := gate(); b {
		t.Fatal("blocked below the cap")
	}
	w.noteUsage("b")(&model.Usage{At: now, SevenDayPct: 72, SevenDayHasPct: true, SevenDayResetsAt: now.Add(time.Hour)})
	if b, msg := gate(); !b || !strings.Contains(msg, "cota de 7 dias configurada (70%) atingida: 72% usado, retoma em") {
		t.Fatalf("blocked=%v msg=%q", b, msg)
	}
}

// TestQuotaGateResumesAfterBudgetWindow: a budget block lifts on its own
// once the oldest cost leaves the rolling 24h window.
func TestQuotaGateResumesAfterBudgetWindow(t *testing.T) {
	now := time.Now()
	b := &config.Bundle{}
	b.Project.ID = "a"
	w := &Worker{bundles: map[string]*config.Bundle{"a": b}, usage: map[string]*model.Usage{}, quotaSubs: map[string]string{"a": "a"}}
	w.quota = map[string]*quota.State{"a": {Subscription: "a", Caps: quota.Caps{BudgetUSDPerDay: 10},
		Spent: []quota.Spend{{At: now.Add(-quota.BudgetWindow + 150*time.Millisecond), USD: 12}}}}
	gate := w.quotaGate("a")
	if blocked, msg := gate(); !blocked || !strings.Contains(msg, "orçamento diário") {
		t.Fatalf("blocked=%v msg=%q", blocked, msg)
	}
	time.Sleep(250 * time.Millisecond)
	if blocked, msg := gate(); blocked {
		t.Fatalf("still blocked: %q", msg)
	}
}
