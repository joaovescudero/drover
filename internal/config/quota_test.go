package config

import (
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/quota"
)

func TestQuotaConfigValidation(t *testing.T) {
	b, err := BundleFromFiles(pingProject(`{quota: {max_5h_pct: 90, max_7d_pct: 70, budget_usd_per_day: 0}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := b.Project.QuotaCaps(); got != (quota.Caps{Max5hPct: 90, Max7dPct: 70}) {
		t.Fatalf("caps = %+v", got)
	}
	b, _ = BundleFromFiles(pingProject(`{model: opus}`))
	if !b.Project.QuotaCaps().Zero() {
		t.Fatal("no ai.quota must mean no caps")
	}
	for ai, want := range map[string]string{
		`{quota: {max_7d_pct: 101}}`:          "ai.quota.max_7d_pct: must be in (0,100]",
		`{quota: {max_5h_pct: -1}}`:           "ai.quota.max_5h_pct: must be in (0,100]",
		`{quota: {budget_usd_per_day: -0.5}}`: "ai.quota.budget_usd_per_day: must be >= 0",
	} {
		if _, err := BundleFromFiles(pingProject(ai)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", ai, err, want)
		}
	}
}

func TestQuotaSettingsOverride(t *testing.T) {
	files := pingProject(`{quota: {max_5h_pct: 90, max_7d_pct: 70}}`)
	files[SettingsFile] = `{"ai":{"quota":{"max_7d_pct":50,"budget_usd_per_day":20}}}`
	b, err := BundleFromFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	if got := b.Project.QuotaCaps(); got != (quota.Caps{Max5hPct: 90, Max7dPct: 50, BudgetUSDPerDay: 20}) {
		t.Fatalf("caps = %+v", got)
	}
	// 0 in the override clears the cap of the yaml
	files[SettingsFile] = `{"ai":{"quota":{"max_5h_pct":0}}}`
	if b, _ = BundleFromFiles(files); b.Project.QuotaCaps() != (quota.Caps{Max7dPct: 70}) {
		t.Fatalf("caps = %+v", b.Project.QuotaCaps())
	}
	// an invalid override fails like the yaml
	files[SettingsFile] = `{"ai":{"quota":{"max_5h_pct":120}}}`
	if _, err := BundleFromFiles(files); err == nil || !strings.Contains(err.Error(), "ai.quota.max_5h_pct") {
		t.Fatalf("err = %v", err)
	}
	// an empty block is dropped
	zero := 0.0
	s := ProjectSettings{AI: &AISettings{Quota: &QuotaSettings{}}}
	s.Normalize()
	if s.AI != nil || !s.Empty() {
		t.Fatalf("settings = %+v", s)
	}
	s = ProjectSettings{AI: &AISettings{Quota: &QuotaSettings{Max5hPct: &zero}}}
	if !strings.HasPrefix(s.Canonical(), `{"ai":{"quota":{"max_5h_pct":0}}`) {
		t.Fatalf("canonical = %s", s.Canonical())
	}
}
