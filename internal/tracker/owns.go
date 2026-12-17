package tracker

import (
	"net/url"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
)

func OwnsTaskURL(cfg config.TrackerConfig, taskURL string) bool {
	u, err := url.Parse(strings.TrimSpace(taskURL))
	if err != nil || u.Host == "" {
		return true
	}
	switch cfg.Type {
	case config.TrackerGitHubIssues:
		return ownsGitHubIssueURL(cfg, u)
	case config.TrackerJira:
		return ownsJiraURL(cfg, u)
	}
	return true
}

func ownsGitHubIssueURL(cfg config.TrackerConfig, u *url.URL) bool {
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 4 || (parts[2] != "issues" && parts[2] != "pull") {
		return true
	}
	return strings.EqualFold(parts[0], cfg.Owner) && strings.EqualFold(parts[1], cfg.Repo)
}

func ownsJiraURL(cfg config.TrackerConfig, u *url.URL) bool {
	base, err := url.Parse(strings.TrimSpace(cfg.BaseURL))
	if err != nil || base.Host == "" {
		return true
	}
	return strings.EqualFold(base.Host, u.Host)
}
