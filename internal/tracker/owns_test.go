package tracker

import (
	"testing"

	"github.com/joaovescudero/drover/internal/config"
)

func TestOwnsTaskURL(t *testing.T) {
	gh := config.TrackerConfig{Type: config.TrackerGitHubIssues, Owner: "acme", Repo: "api"}
	jira := config.TrackerConfig{Type: config.TrackerJira, BaseURL: "https://acme.atlassian.net/"}
	cases := []struct {
		name string
		cfg  config.TrackerConfig
		url  string
		want bool
	}{
		{"github same repo", gh, "https://github.com/acme/api/issues/42", true},
		{"github same repo other case", gh, "https://github.com/Acme/API/issues/42", true},
		{"github pull as task", gh, "https://github.com/acme/api/pull/7", true},
		{"github enterprise host", gh, "https://git.acme.test/acme/api/issues/42", true},
		{"github repo moved", gh, "https://github.com/acme/api-old/issues/42", false},
		{"github owner moved", gh, "https://github.com/globex/api/issues/42", false},
		{"github unknown path", gh, "https://github.com/acme/api/discussions/1/x", true},
		{"no url", gh, "", true},
		{"not a url", gh, "ACME-42", true},
		{"jira same site", jira, "https://acme.atlassian.net/browse/ACME-42", true},
		{"jira other site", jira, "https://globex.atlassian.net/browse/GLX-42", false},
		{"jira without base url", config.TrackerConfig{Type: config.TrackerJira}, "https://globex.atlassian.net/browse/GLX-42", true},
		{"tracker none", config.TrackerConfig{Type: config.TrackerNone}, "https://github.com/globex/api/issues/42", true},
	}
	for _, c := range cases {
		if got := OwnsTaskURL(c.cfg, c.url); got != c.want {
			t.Errorf("%s: OwnsTaskURL(%q) = %v, want %v", c.name, c.url, got, c.want)
		}
	}
}
