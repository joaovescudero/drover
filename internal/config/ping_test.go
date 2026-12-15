package config

import (
	"strings"
	"testing"
)

func pingProject(ai string) map[string]string {
	return map[string]string{"project.yaml": `id: demo
tracker: {type: github_issues, owner: o, repo: r, token: secret:T}
ai: ` + ai + `
repos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]
`, "workflow.yaml": "steps:\n  - {id: implement, type: log}\n"}
}

func TestPingConfigValidation(t *testing.T) {
	b, err := BundleFromFiles(pingProject(`{ping: {enabled: true, times: ["06:00", "11:05"], tz: America/Sao_Paulo}}`))
	if err != nil {
		t.Fatal(err)
	}
	c := b.Project.AI.Ping
	if c == nil || !c.Enabled || len(c.Times) != 2 || !c.SkipActive() {
		t.Fatalf("ping = %+v", c)
	}
	if loc, err := c.Location(); err != nil || loc.String() != "America/Sao_Paulo" {
		t.Fatalf("location = %v %v", loc, err)
	}
	if b.Project.SubscriptionID() != "demo" {
		t.Fatalf("default subscription id = %q", b.Project.SubscriptionID())
	}
	cases := map[string]string{
		`{ping: {enabled: true, times: ["06:00", "6:00"]}}`:                          "ai.ping.times[1]: want HH:MM",
		`{ping: {enabled: true, times: ["24:00"]}}`:                                  "ai.ping.times[0]: want HH:MM",
		`{ping: {enabled: true, times: ["06:60"]}}`:                                  "ai.ping.times[0]: want HH:MM",
		`{ping: {times: ["06:00", "06:00"]}}`:                                        "ai.ping.times[1]: duplicate",
		`{ping: {enabled: true, times: ["06:00"], tz: Mars/Olympus}}`:                "ai.ping.tz: unknown time zone",
		`{ping: {enabled: true, times: ["06:00"], tz: Local}}`:                       "ai.ping.tz: unknown time zone",
		`{provider: command, command: [x], ping: {enabled: true, times: ["06:00"]}}`: "requires ai.provider: claude-code",
		`{api_key: secret:K, ping: {enabled: true, times: ["06:00"]}}`:               "remove ai.api_key",
		`{ping: {enabled: true}}`:                                                    "at least one time",
	}
	for ai, want := range cases {
		_, err := BundleFromFiles(pingProject(ai))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", ai, err, want)
		}
	}
	// disabled with an api key is fine (nothing to ping)
	if _, err := BundleFromFiles(pingProject(`{api_key: secret:K, ping: {enabled: false, times: ["06:00"]}}`)); err != nil {
		t.Fatal(err)
	}
}

func TestParseClock(t *testing.T) {
	for s, ok := range map[string]bool{"00:00": true, "23:59": true, "06:05": true, "24:00": false, "6:05": false, "06-05": false, "ab:cd": false, "": false} {
		if _, _, got := ParseClock(s); got != ok {
			t.Errorf("%q: ok = %v", s, got)
		}
	}
}

func TestPingSettingsOverride(t *testing.T) {
	files := pingProject(`{subscription: {id: max}, ping: {enabled: false, times: ["06:00"], tz: UTC}}`)
	ps := ProjectSettings{AI: &AISettings{Ping: &PingSettings{Enabled: ptr(true), TZ: ptr("America/Sao_Paulo"), SkipIfActive: ptr(false)}}}
	files[SettingsFile] = ps.Canonical()
	b, err := BundleFromFiles(files)
	if err != nil {
		t.Fatal(err)
	}
	c := b.Project.AI.Ping
	if !c.Enabled || c.TZ != "America/Sao_Paulo" || c.SkipActive() || len(c.Times) != 1 || c.Times[0] != "06:00" {
		t.Fatalf("merged = %+v", c)
	}
	if b.Project.SubscriptionID() != "max" {
		t.Fatal(b.Project.SubscriptionID())
	}
	// times override, and an invalid one is rejected like project.yaml
	ps.AI.Ping.Times = &[]string{"07:00", "7"}
	files[SettingsFile] = ps.Canonical()
	if _, err := BundleFromFiles(files); err == nil || !strings.Contains(err.Error(), "ai.ping.times[1]: want HH:MM") {
		t.Fatalf("err = %v", err)
	}
	// clearing: an empty ping block is dropped
	empty := ProjectSettings{AI: &AISettings{Ping: &PingSettings{}}}
	if empty.Canonical() != "" || !empty.Empty() {
		t.Fatalf("empty ping settings = %q", empty.Canonical())
	}
	// ping on a project without ai.ping in the yaml
	files = pingProject(`{model: opus}`)
	files[SettingsFile] = ProjectSettings{AI: &AISettings{Ping: &PingSettings{Enabled: ptr(true), Times: &[]string{"06:00"}}}}.Canonical()
	if b, err := BundleFromFiles(files); err != nil || !b.Project.AI.Ping.Enabled || b.Project.AI.Model != "opus" {
		t.Fatalf("%v %+v", err, b)
	}
}
