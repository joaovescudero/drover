// Package knowledge searches documentation sources (Confluence) used to
// refine tasks before implementation.
package knowledge

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/secrets"
)

// Doc is one search hit.
type Doc struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Space   string `json:"space"`
	Excerpt string `json:"excerpt"`
	Body    string `json:"body"`
}

// Confluence is a Confluence Cloud client (basic auth email + API token).
type Confluence struct {
	base, email, token string
	spaces             []string
	http               *http.Client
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
	return &Confluence{base: strings.TrimRight(c.BaseURL, "/"), email: email, token: token, spaces: c.Spaces,
		http: &http.Client{Timeout: 30 * time.Second}}, nil
}

var cqlEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

// BuildCQL makes a page search restricted to the configured spaces.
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

// Search runs a CQL query and returns pages with plain-text bodies
// truncated to maxChars each.
func (c *Confluence) Search(ctx context.Context, cql string, limit, maxChars int) ([]Doc, error) {
	if limit <= 0 {
		limit = 5
	}
	q := url.Values{"cql": {cql}, "limit": {fmt.Sprint(limit)}, "expand": {"body.storage,space"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/wiki/rest/api/content/search?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(c.email, c.token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("confluence search: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode >= 300 {
		body := string(raw)
		if len(body) > 500 {
			body = body[:500]
		}
		return nil, fmt.Errorf("confluence search: HTTP %d: %s", resp.StatusCode, body)
	}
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
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("confluence search: decode: %w", err)
	}
	base := out.Links.Base
	if base == "" {
		base = c.base + "/wiki"
	}
	docs := make([]Doc, 0, len(out.Results))
	for _, r := range out.Results {
		text := HTMLToText(r.Body.Storage.Value)
		d := Doc{Title: r.Title, URL: base + r.Links.WebUI, Space: r.Space.Key, Body: truncate(text, maxChars)}
		d.Excerpt = truncate(text, 300)
		docs = append(docs, d)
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

// HTMLToText converts Confluence storage format to readable text.
func HTMLToText(s string) string {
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

func truncate(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// Markdown renders docs for prompts.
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
