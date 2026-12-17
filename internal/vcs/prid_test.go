package vcs

import (
	"testing"

	"github.com/joaovescudero/drover/internal/model"
)

func TestPRID(t *testing.T) {
	for url, want := range map[string]string{
		"https://github.com/o/r/pull/12":                        "12",
		"https://bitbucket.org/ws/app/pull-requests/7":          "7",
		"https://bitbucket.org/ws/app/pull-requests/7/overview": "7",
		"https://example.com/nothing":                           "",
	} {
		if got := PRID(nil, url); got != want {
			t.Errorf("%s: %q", url, got)
		}
	}
	if got := PRID(&model.PullRequest{Number: 3}, "https://github.com/o/r/pull/12"); got != "3" {
		t.Errorf("state PR number ignored: %q", got)
	}
}
