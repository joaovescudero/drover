package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/joaovescudero/drover/internal/textutil"
)

const gitHubAPI = "https://api.github.com"

const GitTokenUser = "x-access-token"

type GitHub struct {
	*Client
	graphqlURL string
	webHost    string
}

func NewGitHub(apiURL, token string) (*GitHub, error) {
	base := strings.TrimRight(strings.TrimSpace(apiURL), "/")
	if base == "" {
		base = gitHubAPI
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return nil, errors.New("invalid api_url")
	}
	gql := base + "/graphql"
	if strings.HasSuffix(u.Path, "/api/v3") {
		gql = strings.TrimSuffix(base, "/v3") + "/graphql"
	}
	web, _ := strings.CutPrefix(u.Host, "api.")
	c := New(base, Options{
		Auth: func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) },
		Header: map[string]string{
			"Accept":               "application/vnd.github+json",
			"X-GitHub-Api-Version": "2022-11-28",
		},
		ETagCache: true,
	})
	return &GitHub{Client: c, graphqlURL: gql, webHost: web}, nil
}

func (g *GitHub) WebHost() string { return g.webHost }

func (g *GitHub) GraphQL(ctx context.Context, query string, vars map[string]any, out any) error {
	var resp struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if _, err := g.Do(ctx, http.MethodPost, g.graphqlURL, map[string]any{"query": query, "variables": vars}, &resp); err != nil {
		return err
	}
	if len(resp.Errors) > 0 {
		msgs := make([]string, 0, len(resp.Errors))
		for _, e := range resp.Errors {
			if e.Type != "" {
				msgs = append(msgs, e.Type+": "+e.Message)
			} else {
				msgs = append(msgs, e.Message)
			}
		}
		return fmt.Errorf("github graphql: %s", textutil.Truncate(strings.Join(msgs, "; "), maxErrBody))
	}
	if out != nil && len(resp.Data) > 0 {
		return json.Unmarshal(resp.Data, out)
	}
	return nil
}

func (g *GitHub) Login(ctx context.Context, who string) (string, error) {
	if !strings.EqualFold(who, "@me") {
		return strings.TrimPrefix(who, "@"), nil
	}
	var u struct {
		Login string `json:"login"`
	}
	if _, err := g.Do(ctx, http.MethodGet, "/user", nil, &u); err != nil {
		return "", fmt.Errorf("resolve @me: %w", err)
	}
	return u.Login, nil
}

func RepoPath(owner, repo string) string {
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
}

var linkNextRe = regexp.MustCompile(`<([^>]+)>\s*;\s*rel="next"`)

func nextLink(h http.Header) string {
	for _, l := range h.Values("Link") {
		if m := linkNextRe.FindStringSubmatch(l); m != nil {
			return m[1]
		}
	}
	return ""
}

func GetAll[T any](ctx context.Context, g *GitHub, first string, maxPages int, each func(T)) error {
	next := first
	for page := 0; next != "" && page < maxPages; page++ {
		var v T
		h, err := g.Do(ctx, http.MethodGet, next, nil, &v)
		if err != nil {
			return err
		}
		each(v)
		next = nextLink(h)
	}
	return nil
}

type PageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

func GraphQLPages[T any](ctx context.Context, g *GitHub, query string, vars map[string]any, maxPages int, each func(*T) (PageInfo, error)) error {
	var after any
	for page := 0; page < maxPages; page++ {
		var data T
		vars["after"] = after
		if err := g.GraphQL(ctx, query, vars, &data); err != nil {
			return err
		}
		pi, err := each(&data)
		if err != nil {
			return err
		}
		if !pi.HasNextPage || pi.EndCursor == "" {
			return nil
		}
		after = pi.EndCursor
	}
	return nil
}
