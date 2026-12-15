package knowledge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/secrets"
)

func TestConfluenceSearch(t *testing.T) {
	var gotCQL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); u != "me@x" || p != "tok" {
			w.WriteHeader(401)
			return
		}
		gotCQL = r.URL.Query().Get("cql")
		w.Write([]byte(`{"results":[{"title":"Auth design","space":{"key":"ENG"},
		  "body":{"storage":{"value":"<h1>Auth</h1><p>We use <strong>JWT</strong> &amp; refresh tokens.</p><ul><li>one</li><li>two</li></ul>"}},
		  "_links":{"webui":"/spaces/ENG/pages/1"}}],"_links":{"base":"https://x.atlassian.net/wiki"}}`))
	}))
	defer srv.Close()
	c, err := NewConfluence(&config.ConfluenceConfig{BaseURL: srv.URL, Email: "me@x", Token: "secret:T", Spaces: []string{"ENG"}},
		secrets.NewStatic("p", map[string]string{"T": "tok"}))
	if err != nil {
		t.Fatal(err)
	}
	docs, err := c.Search(context.Background(), c.BuildCQL(`login "sso"`), 5, 1000)
	if err != nil || len(docs) != 1 {
		t.Fatalf("docs=%v err=%v", docs, err)
	}
	if gotCQL != `type=page AND siteSearch ~ "login \"sso\"" AND space in ("ENG")` {
		t.Errorf("cql = %s", gotCQL)
	}
	d := docs[0]
	if d.URL != "https://x.atlassian.net/wiki/spaces/ENG/pages/1" || !strings.Contains(d.Body, "We use JWT & refresh tokens.") || !strings.Contains(d.Body, "- one\n- two") {
		t.Errorf("doc = %+v", d)
	}
	if !strings.Contains(Markdown(docs), "Auth design (ENG)") {
		t.Error("markdown missing title")
	}
}
