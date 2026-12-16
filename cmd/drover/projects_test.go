package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"text/tabwriter"
	"time"

	"github.com/joaovescudero/drover/internal/client"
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

func TestProjectsListSourceErrors(t *testing.T) {
	cases := []struct {
		name    string
		source  func(w http.ResponseWriter)
		warning string
		block   string
	}{
		{"not found", func(w http.ResponseWriter) { http.Error(w, "404 page not found", http.StatusNotFound) }, "", ""},
		{"server error", func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"error":"boom"}`))
		},
			"source unavailable: GET /api/projects/source: 500 boom", ""},
		{"unauthorized", func(w http.ResponseWriter) { http.Error(w, "bad token", http.StatusUnauthorized) }, "source unavailable: GET /api/projects/source: 401 bad token", ""},
		{"bad json", func(w http.ResponseWriter) { w.Write([]byte("not json")) }, "source unavailable:", ""},
		{"transport", func(w http.ResponseWriter) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
		}, "source unavailable:", ""},
		{"not configured", func(w http.ResponseWriter) { w.Write([]byte(`{"configured":false}`)) }, "", ""},
		{"configured", func(w http.ResponseWriter) {
			w.Write([]byte(`{"configured":true,"type":"git","url":"https://example.com/p.git","interval":"5m"}`))
		}, "", "source git https://example.com/p.git"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/projects/source", func(w http.ResponseWriter, r *http.Request) { tc.source(w) })
			mux.HandleFunc("GET /api/projects", func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(`[{"id":"p1","name":"Proj One"}]`))
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			var buf bytes.Buffer
			tw := tabwriter.NewWriter(&buf, 0, 8, 0, '\t', 0)
			if err := projectsList(context.Background(), client.New(srv.URL, "t"), tw, nil); err != nil {
				t.Fatalf("err = %v", err)
			}
			tw.Flush()
			var lines []string
			for _, l := range strings.Split(buf.String(), "\n") {
				lines = append(lines, strings.Join(strings.Fields(l), " "))
			}
			out := strings.Join(lines, "\n")
			if !strings.Contains(out, "ID NAME") || !strings.Contains(out, "p1 Proj One") {
				t.Fatalf("table missing:\n%s", out)
			}
			hasSource := strings.Contains(out, "source ")
			switch {
			case tc.warning != "":
				if !strings.HasPrefix(out, tc.warning) || !strings.Contains(out, "\n\nID NAME") || strings.Count(out, "source ") != 1 {
					t.Fatalf("want warning %q:\n%s", tc.warning, out)
				}
			case tc.block != "":
				if !strings.HasPrefix(out, tc.block) || strings.Contains(out, "unavailable") {
					t.Fatalf("want block %q:\n%s", tc.block, out)
				}
			case hasSource:
				t.Fatalf("unexpected source line:\n%s", out)
			}
		})
	}
}
