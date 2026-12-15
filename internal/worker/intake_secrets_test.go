package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/tracker"
)

// listTracker is a fakeTracker whose ListReady returns fixed tasks.
type listTracker struct {
	fakeTracker
	tasks []model.Task
}

func (l *listTracker) ListReady(context.Context) ([]model.Task, error) { return l.tasks, nil }

// writeSecrets writes <dataDir>/secrets/<project>.env with the given mode.
func writeSecrets(t *testing.T, dataDir, project, body string, mode os.FileMode) {
	t.Helper()
	dir := filepath.Join(dataDir, "secrets")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, project+".env")
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// missingSecretBundle declares a secret_env key the secrets file lacks.
func missingSecretBundle() *config.Bundle {
	return &config.Bundle{Project: config.Project{ID: "acme", SecretEnv: []string{"MISSING_KEY"},
		Tracker: config.TrackerConfig{Type: "github_issues"}}}
}

// Intake only needs the tracker's secrets: a secret_env entry (exported to
// shell/agent steps only) missing from the secrets file must not break it.
func TestPollTrackerIgnoresMissingSecretEnv(t *testing.T) {
	var mu sync.Mutex
	var got protocol.IntakeRequest
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/worker/intake" {
			http.NotFound(rw, r)
			return
		}
		mu.Lock()
		json.NewDecoder(r.Body).Decode(&got)
		mu.Unlock()
		rw.Header().Set("Content-Type", "application/json")
		rw.Write([]byte(`{"created":1}`))
	}))
	defer srv.Close()

	w, _ := newResultWorker(t, srv.URL)
	writeSecrets(t, w.cfg.DataDir, "acme", "TRACKER_TOKEN=x\n", 0o600)
	b := missingSecretBundle()
	var gotSec *secrets.Resolver
	w.NewTracker = func(_ config.TrackerConfig, sec *secrets.Resolver) (tracker.Tracker, error) {
		gotSec = sec
		return &listTracker{tasks: []model.Task{{Key: "7", Title: "Do it"}}}, nil
	}

	if err := w.pollTracker(context.Background(), b); err != nil {
		t.Fatalf("pollTracker: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got.Project != "acme" || len(got.Tasks) != 1 || got.Tasks[0].Key != "7" {
		t.Fatalf("intake request = %+v", got)
	}
	if v, ok := gotSec.Get("TRACKER_TOKEN"); !ok || v != "x" {
		t.Fatalf("tracker secrets: %q %v", v, ok)
	}

	// Paths that build the subprocess env still refuse the missing key.
	if _, _, _, err := w.projectDeps(b); err == nil || !strings.Contains(err.Error(), `secret_env "MISSING_KEY" not in project secrets file`) {
		t.Fatalf("projectDeps err = %v", err)
	}
}

// Real secrets file errors still fail the intake.
func TestPollTrackerSecretsLoadError(t *testing.T) {
	w, _ := newResultWorker(t, "http://unused.invalid")
	writeSecrets(t, w.cfg.DataDir, "acme", "TRACKER_TOKEN=x\n", 0o644)
	w.NewTracker = func(config.TrackerConfig, *secrets.Resolver) (tracker.Tracker, error) {
		t.Fatal("tracker built despite unreadable secrets")
		return nil, nil
	}
	if err := w.pollTracker(context.Background(), missingSecretBundle()); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("pollTracker err = %v", err)
	}
}

func TestCreateTaskIgnoresMissingSecretEnv(t *testing.T) {
	w, _ := newResultWorker(t, "http://unused.invalid")
	writeSecrets(t, w.cfg.DataDir, "acme", "TRACKER_TOKEN=x\n", 0o600)
	tr := &fakeTracker{}
	w.NewTracker = func(config.TrackerConfig, *secrets.Resolver) (tracker.Tracker, error) { return tr, nil }
	task, err := w.createTask(context.Background(), missingSecretBundle(), protocol.Ingest{ID: "in1", Project: "acme", Title: "Do it", Briefing: "why"})
	if err != nil || task.Key != "T-1" || tr.createN != 1 {
		t.Fatalf("createTask = %+v, %v (creates=%d)", task, err, tr.createN)
	}
}

func TestCloseIgnoresMissingSecretEnv(t *testing.T) {
	rs := newResultServer(t, "/closes/r1/result")
	w, _, cc, job := closeWorker(t, rs)
	w.bundles["p"].Project.SecretEnv = []string{"MISSING_KEY"}
	writeSecrets(t, w.cfg.DataDir, "p", "TRACKER_TOKEN=x\n", 0o600)
	w.processCloseJob(context.Background(), job)
	if len(rs.bodies) != 1 {
		t.Fatalf("close results delivered = %d", len(rs.bodies))
	}
	var res protocol.CloseResult
	json.Unmarshal(rs.bodies[0], &res)
	if !res.OK || res.Error != "" || cc.pr.closeN != 1 || cc.tr.commentN != 1 {
		t.Fatalf("close result = %+v (pr closes=%d comments=%d)", res, cc.pr.closeN, cc.tr.commentN)
	}
}
