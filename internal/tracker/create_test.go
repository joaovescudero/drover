package tracker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/secrets"
)

func TestJiraCreateAndUpdate(t *testing.T) {
	var fields map[string]any
	var updated map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && r.URL.Path == "/rest/api/3/myself":
			w.Write([]byte(`{"accountId":"acc-1"}`))
		case r.Method == "POST" && r.URL.Path == "/rest/api/3/issue":
			var body struct{ Fields map[string]any }
			json.NewDecoder(r.Body).Decode(&body)
			fields = body.Fields
			w.Write([]byte(`{"key":"ACME-9"}`))
		case r.Method == "PUT" && r.URL.Path == "/rest/api/3/issue/ACME-9":
			var body struct{ Fields map[string]any }
			json.NewDecoder(r.Body).Decode(&body)
			updated = body.Fields
			w.WriteHeader(204)
		case r.Method == "GET" && r.URL.Path == "/rest/api/3/issue/ACME-9":
			w.Write([]byte(`{"key":"ACME-9","fields":{"summary":"Title","status":{"name":"To Do"}}}`))
		default:
			w.Write([]byte(`{"comments":[]}`))
		}
	}))
	defer srv.Close()
	cfg := config.TrackerConfig{Type: "jira", BaseURL: srv.URL, Email: "e", Token: "t",
		Create: config.CreateConfig{ProjectKey: "ACME", Labels: []string{"ai-agent"}, Assignee: "@me"}}
	j, err := NewJira(cfg, secrets.NewStatic("p", nil))
	if err != nil {
		t.Fatal(err)
	}
	task, err := j.Create(context.Background(), model.TaskDraft{Title: "Title", Description: "line 1\n\n- a\n- b", Labels: []string{"extra", "ai-agent"}})
	if err != nil || task.Key != "ACME-9" {
		t.Fatalf("create = %+v %v", task, err)
	}
	if fields["summary"] != "Title" || fields["project"].(map[string]any)["key"] != "ACME" ||
		fields["issuetype"].(map[string]any)["name"] != "Task" || fields["assignee"].(map[string]any)["accountId"] != "acc-1" {
		t.Fatalf("fields = %v", fields)
	}
	if l := fields["labels"].([]any); len(l) != 2 || l[0] != "ai-agent" || l[1] != "extra" {
		t.Fatalf("labels = %v", l)
	}
	if fields["description"].(map[string]any)["type"] != "doc" {
		t.Fatalf("description not ADF: %v", fields["description"])
	}
	title := "New"
	if err := j.Update(context.Background(), "ACME-9", model.TaskUpdate{Title: &title}); err != nil {
		t.Fatal(err)
	}
	if updated["summary"] != "New" || updated["description"] != nil {
		t.Fatalf("update fields = %v", updated)
	}
}
