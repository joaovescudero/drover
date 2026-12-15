package main

import (
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
)

func TestSetProjectKey(t *testing.T) {
	var ps protocol.ProjectSettings
	base := &protocol.ProjectConfigFields{ExternalWrites: config.ExternalWrites{Mode: "internal"}}
	for _, kv := range [][2]string{
		{"intake.max_concurrent", "1"}, {"ai.model", "sonnet"}, {"hosts", "mac,linux"}, {"autopilot.enabled", "false"},
		{"ai.timeout", "1h"}, {"autopilot.max_usage_pct", "70.5"}, {"external_writes.task_status", "true"},
	} {
		if err := setProjectKey(&ps, base, kv[0], kv[1]); err != nil {
			t.Fatalf("%s: %v", kv[0], err)
		}
	}
	if *ps.Intake.MaxConcurrent != 1 || *ps.AI.Model != "sonnet" || len(*ps.Hosts) != 2 || *ps.Autopilot.Enabled ||
		ps.AI.Timeout.D() != time.Hour || *ps.Autopilot.MaxUsagePct != 70.5 ||
		ps.ExternalWrites.Mode != "internal" || !*ps.ExternalWrites.TaskStatus {
		t.Fatalf("settings = %+v", ps)
	}
	if got := overrideKeys(ps); got == "-" {
		t.Fatal("overrides not listed")
	}
	for _, k := range []string{"intake.max_concurrent", "ai.model", "hosts", "autopilot.enabled", "ai.timeout", "autopilot.max_usage_pct", "external_writes"} {
		if err := setProjectKey(&ps, base, k, "yaml"); err != nil {
			t.Fatal(err)
		}
	}
	if !ps.Empty() {
		t.Fatalf("not cleared: %+v", ps)
	}
	if err := setProjectKey(&ps, base, "tracker.token", "x"); err == nil {
		t.Fatal("unknown key accepted")
	}
	if err := setProjectKey(&ps, base, "intake.max_concurrent", "x"); err == nil {
		t.Fatal("bad int accepted")
	}
	if err := setProjectKey(&ps, base, "hosts", "any"); err != nil || ps.Hosts == nil || len(*ps.Hosts) != 0 {
		t.Fatalf("hosts=any: %+v %v", ps.Hosts, err)
	}
}

func TestSetProjectKeyPing(t *testing.T) {
	var ps protocol.ProjectSettings
	for _, kv := range [][2]string{{"ai.ping.enabled", "true"}, {"ai.ping.times", "06:00, 11:05"}, {"ai.ping.tz", "America/Sao_Paulo"}, {"ai.ping.skip_if_active", "false"}} {
		if err := setProjectKey(&ps, nil, kv[0], kv[1]); err != nil {
			t.Fatalf("%s: %v", kv[0], err)
		}
	}
	p := ps.AI.Ping
	if !*p.Enabled || len(*p.Times) != 2 || (*p.Times)[1] != "11:05" || *p.TZ != "America/Sao_Paulo" || *p.SkipIfActive {
		t.Fatalf("ping = %+v", p)
	}
	for _, k := range []string{"ai.ping.enabled", "ai.ping.times", "ai.ping.tz", "ai.ping.skip_if_active"} {
		if err := setProjectKey(&ps, nil, k, "yaml"); err != nil {
			t.Fatal(err)
		}
	}
	if !ps.Empty() {
		t.Fatalf("not cleared: %+v", ps.AI)
	}
}
