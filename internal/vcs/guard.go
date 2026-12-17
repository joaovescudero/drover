package vcs

import (
	"context"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
)

func Guard(p Provider, pol config.ExternalWrites, rec config.Recorder) Provider {
	if pol.Allow(config.WritePRComments) {
		return p
	}
	return &guarded{Provider: p, pol: pol, rec: rec}
}

type guarded struct {
	Provider
	pol config.ExternalWrites
	rec config.Recorder
}

func (g *guarded) Comment(ctx context.Context, pr *model.PullRequest, body string) error {
	if !g.pol.Permit(config.WritePRComments, "PR comment on "+pr.URL, body, g.rec) {
		return nil
	}
	return g.Provider.Comment(ctx, pr, body)
}

func (g *guarded) Reply(ctx context.Context, pr *model.PullRequest, c model.Comment, body string, resolve bool) error {
	if !g.pol.Permit(config.WritePRComments, "reply to "+c.Author+" ("+c.ID+") on "+pr.URL, body, g.rec) {
		return nil
	}
	return g.Provider.Reply(ctx, pr, c, body, resolve)
}
