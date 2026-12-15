package vcs

import (
	"context"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
)

// Guard enforces external_writes.pr_comments on a code host. Opening,
// merging and closing the PR are always allowed; comments and review replies that are
// blocked go to rec instead.
func Guard(p Provider, pol config.ExternalWrites, rec func(kind, what, content string)) Provider {
	if pol.Allow(config.WritePRComments) {
		return p
	}
	return &guarded{Provider: p, rec: rec}
}

type guarded struct {
	Provider
	rec func(kind, what, content string)
}

func (g *guarded) Comment(_ context.Context, pr *model.PullRequest, body string) error {
	g.rec(config.WritePRComments, "PR comment on "+pr.URL, body)
	return nil
}

func (g *guarded) Reply(_ context.Context, pr *model.PullRequest, c model.Comment, body string, _ bool) error {
	g.rec(config.WritePRComments, "reply to "+c.Author+" ("+c.ID+") on "+pr.URL, body)
	return nil
}
