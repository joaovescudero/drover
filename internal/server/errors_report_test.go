package server

import (
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

func TestNormalizeErrorFingerprint(t *testing.T) {
	same := [][2]struct{ msg, step, project string }{
		{{"step implement: agent output is not valid JSON: invalid character 'x' at offset 12", "implement", "acme"},
			{"step code: agent output is not valid JSON: invalid character 'x' at offset 873", "code", "initech"}},
		{{`GET https://api.github.com/repos/o/r/issues/12: 502 Bad Gateway`, "", "a"},
			{`GET https://api.github.com/repos/x/y/issues/9999: 502 Bad Gateway`, "", "b"}},
		{{"open /Users/a/.drover/projects/acme/workspaces/261204-5f947c8ee712/x: permission denied", "", "acme"},
			{"open /home/b/data/projects/initech/workspaces/261205-aaaaaaaaaaaa/y: permission denied", "", "initech"}},
		{{"run 261204-5f947c8ee712 failed at 2026-12-04T10:11:12Z", "", ""},
			{"run 261130-0123456789ab failed at 2026-11-30 01:02:03", "", ""}},
		{{"git push: commit 3ea5704 rejected", "", ""}, {"git push: commit 6855de7f00 rejected", "", ""}},
		{{"project acme: secret \"T\" not set in secrets file", "", "acme"},
			{"project globex: secret \"T\" not set in secrets file", "", "globex"}},
	}
	for _, p := range same {
		a, b := normalizeError(p[0].msg, p[0].step, p[0].project), normalizeError(p[1].msg, p[1].step, p[1].project)
		if fingerprint("run", "agent", a) != fingerprint("run", "agent", b) {
			t.Errorf("expected same fingerprint:\n %q\n %q", a, b)
		}
	}
	different := [][2]string{
		{"agent output is not valid JSON", "claude exited: signal killed"},
		{"template: step.with.message: map has no entry for key \"Nope\"", "corrupt run state: unexpected end of JSON input"},
		{"GET https://x/y: 401 Unauthorized", "GET https://x/y: connection refused"},
	}
	for _, p := range different {
		if fingerprint("run", "agent", normalizeError(p[0], "", "")) == fingerprint("run", "agent", normalizeError(p[1], "", "")) {
			t.Errorf("expected different fingerprints: %q / %q", p[0], p[1])
		}
	}
	n := normalizeError("boom", "", "")
	if fingerprint("run", "agent", n) == fingerprint("run", "shell", n) || fingerprint("run", "x", n) == fingerprint("process", "x", n) {
		t.Error("kind/op must change the fingerprint")
	}
	if got := normalizeError("deadbeef facade accede", "", ""); got != "deadbeef facade accede" {
		t.Errorf("normalized words = %q", got)
	}
}

func TestReportBriefing(t *testing.T) {
	s := newTestServer(t, nil)
	tok := strings.Repeat("a", 20)
	long := strings.Repeat("x", 3000)
	b := s.reportBriefing(errorReport{Kind: reportRun, Project: "acme", RunID: "261204-5f947c8ee712", Worker: "mac",
		Workflow: "default", Step: "implement", StepType: "agent", Message: long, Count: 2, FirstAt: time.Now(),
		Events: []protocol.Event{{Kind: "warn", Step: "ci", Message: strings.Repeat("y", 900) + " Authorization: Bearer " + tok}}})
	for _, want := range []string{"**Project:** acme", "**Run:** 261204-5f947c8ee712", "**Worker:** mac", "**Workflow:** default",
		"implement (`agent`)", "**Occurrences:** 2", "[ci] warn", "`blocked`"} {
		if !strings.Contains(b, want) {
			t.Errorf("briefing missing %q:\n%s", want, b)
		}
	}
	if strings.Contains(b, long) || strings.Contains(b, strings.Repeat("y", 600)) {
		t.Error("message/events not truncated")
	}
	if strings.Contains(b, tok) {
		t.Error("admin token leaked into briefing")
	}
	title := reportTitle("agent", normalizeError(long, "", ""))
	if !strings.HasPrefix(title, "Error: agent — ") || len([]rune(title)) > 100 {
		t.Errorf("title = %q", title)
	}
}
