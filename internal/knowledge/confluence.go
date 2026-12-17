package knowledge

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/httpapi"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/textutil"
)

type Doc struct {
	Title string `json:"title"`
	URL   string `json:"url"`
	Space string `json:"space"`
	Body  string `json:"body"`
}

type Confluence struct {
	base   string
	spaces []string
	api    *httpapi.Client
}

func NewConfluence(c *config.ConfluenceConfig, sec *secrets.Resolver) (*Confluence, error) {
	if c == nil {
		return nil, fmt.Errorf("knowledge.confluence is not configured for this project")
	}
	email, err := sec.Resolve(c.Email)
	if err != nil {
		return nil, err
	}
	token, err := sec.Resolve(c.Token)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(c.BaseURL, "/")
	api := httpapi.New(base, httpapi.Options{
		Auth:    func(r *http.Request) { r.SetBasicAuth(email, token) },
		Timeout: 30 * time.Second,
	})
	return &Confluence{base: base, spaces: c.Spaces, api: api}, nil
}

var cqlEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

func (c *Confluence) BuildCQL(text string) string {
	cql := fmt.Sprintf(`type=page AND siteSearch ~ "%s"`, cqlEscaper.Replace(text))
	if len(c.spaces) > 0 {
		q := make([]string, len(c.spaces))
		for i, s := range c.spaces {
			q[i] = `"` + cqlEscaper.Replace(s) + `"`
		}
		cql += " AND space in (" + strings.Join(q, ",") + ")"
	}
	return cql
}

const (
	DefaultLimit    = 5
	DefaultMaxChars = 4000
)

func (c *Confluence) Search(ctx context.Context, cql string, limit, maxChars int) ([]Doc, error) {
	if limit <= 0 {
		limit = DefaultLimit
	}
	if maxChars <= 0 {
		maxChars = DefaultMaxChars
	}
	q := url.Values{"cql": {cql}, "limit": {fmt.Sprint(limit)}, "expand": {"body.storage,space"}}
	var out struct {
		Results []struct {
			Title string `json:"title"`
			Space struct {
				Key string `json:"key"`
			} `json:"space"`
			Body struct {
				Storage struct {
					Value string `json:"value"`
				} `json:"storage"`
			} `json:"body"`
			Links struct {
				WebUI string `json:"webui"`
			} `json:"_links"`
		} `json:"results"`
		Links struct {
			Base string `json:"base"`
		} `json:"_links"`
	}
	if _, err := c.api.Do(ctx, http.MethodGet, "/wiki/rest/api/content/search?"+q.Encode(), nil, &out); err != nil {
		return nil, fmt.Errorf("confluence search: %w", err)
	}
	base := out.Links.Base
	if base == "" {
		base = c.base + "/wiki"
	}
	docs := make([]Doc, 0, len(out.Results))
	for _, r := range out.Results {
		text := htmlToText(r.Body.Storage.Value)
		docs = append(docs, Doc{Title: r.Title, URL: base + r.Links.WebUI, Space: r.Space.Key, Body: textutil.Truncate(text, maxChars)})
	}
	return docs, nil
}

var (
	reBlock = regexp.MustCompile(`(?i)</(p|div|h[1-6]|li|tr|table|ul|ol|pre|blockquote)>|<br\s*/?>`)
	reLi    = regexp.MustCompile(`(?i)<li[^>]*>`)
	reTag   = regexp.MustCompile(`<[^>]+>`)
	reSpace = regexp.MustCompile(`[ \t]+`)
	reLines = regexp.MustCompile(`\n{3,}`)
)

func htmlToText(s string) string {
	s = reLi.ReplaceAllString(s, "- ")
	s = reBlock.ReplaceAllString(s, "\n")
	s = reTag.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	s = reSpace.ReplaceAllString(s, " ")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(l)
	}
	return strings.TrimSpace(reLines.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}

func Markdown(docs []Doc) string {
	if len(docs) == 0 {
		return "_No Confluence pages found._"
	}
	var b strings.Builder
	for i, d := range docs {
		fmt.Fprintf(&b, "### %d. %s (%s)\n%s\n\n%s\n\n", i+1, d.Title, d.Space, d.URL, d.Body)
	}
	return b.String()
}
