package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mkfile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o444); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestDiscardRun(t *testing.T) {
	l := NewLayout(t.TempDir(), "p")
	mkfile(t, filepath.Join(l.Run("r1"), "app", "a.txt"))
	mkfile(t, filepath.Join(l.Run("r1"), "extra", "b.txt"))
	// a Go module cache: read-only directories
	ro := filepath.Join(l.Run("r1"), "app", "pkg", "mod", "x@v1")
	mkfile(t, filepath.Join(ro, "c.go"))
	os.Chmod(ro, 0o555)
	os.Chmod(filepath.Dir(ro), 0o555)
	mkfile(t, filepath.Join(l.Run("r2"), "app", "a.txt"))
	mkfile(t, filepath.Join(l.Workspaces(), "autopilot-app", "a.txt"))

	trash, err := l.DiscardRun("r1")
	if err != nil {
		t.Fatal(err)
	}
	if exists(l.Run("r1")) || !exists(trash) || filepath.Dir(trash) != l.Workspaces() ||
		!strings.HasPrefix(filepath.Base(trash), ".trash-r1-") {
		t.Fatalf("trash = %q, run dir exists = %v", trash, exists(l.Run("r1")))
	}
	if err := RemoveTree(trash); err != nil || exists(trash) {
		t.Fatalf("RemoveTree: %v (exists %v)", err, exists(trash))
	}
	if !exists(l.Run("r2")) || !exists(filepath.Join(l.Workspaces(), "autopilot-app", "a.txt")) {
		t.Fatal("other runs or the autopilot checkout were touched")
	}
	// nothing to discard
	if trash, err := l.DiscardRun("r9"); err != nil || trash != "" {
		t.Fatalf("missing run: %q %v", trash, err)
	}
}

func TestDiscardRunInvalidID(t *testing.T) {
	l := NewLayout(t.TempDir(), "p")
	mkfile(t, filepath.Join(l.Root, "claude", "x"))
	mkfile(t, filepath.Join(l.Workspaces(), ".trash-old", "x"))
	for _, id := range []string{"", ".", "..", "../claude", "a/b", `a\b`, "x/../../claude", ".trash-old"} {
		if trash, err := l.DiscardRun(id); err == nil {
			t.Errorf("DiscardRun(%q) = %q, want error", id, trash)
		}
		if err := l.DiscardAttachments(id); err == nil {
			t.Errorf("DiscardAttachments(%q): want error", id)
		}
	}
	if !exists(filepath.Join(l.Root, "claude", "x")) || !exists(l.Workspaces()) {
		t.Fatal("invalid id removed something")
	}
}

func TestDiscardAttachments(t *testing.T) {
	l := NewLayout(t.TempDir(), "p")
	mkfile(t, filepath.Join(l.Attachments("r1"), "img.png"))
	mkfile(t, filepath.Join(l.Attachments("r2"), "img.png"))
	if err := l.DiscardAttachments("r1"); err != nil || exists(l.Attachments("r1")) {
		t.Fatalf("err=%v exists=%v", err, exists(l.Attachments("r1")))
	}
	if !exists(l.Attachments("r2")) {
		t.Fatal("other run's attachments removed")
	}
	if err := l.DiscardAttachments("r1"); err != nil {
		t.Fatalf("missing dir: %v", err)
	}
}

func TestPurgeTrash(t *testing.T) {
	l := NewLayout(t.TempDir(), "p")
	if err := l.PurgeTrash(); err != nil {
		t.Fatalf("no workspaces dir: %v", err)
	}
	ro := filepath.Join(l.Workspaces(), ".trash-r1-1", "app", "ro")
	mkfile(t, filepath.Join(ro, "f"))
	os.Chmod(ro, 0o555)
	mkfile(t, filepath.Join(l.Workspaces(), ".trash-r2-2", "f"))
	mkfile(t, filepath.Join(l.Workspaces(), "r3", "app", "f"))
	mkfile(t, filepath.Join(l.Workspaces(), "autopilot-app", "f"))
	if err := l.PurgeTrash(); err != nil {
		t.Fatal(err)
	}
	ents, _ := os.ReadDir(l.Workspaces())
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	if strings.Join(names, ",") != "autopilot-app,r3" {
		t.Fatalf("left = %v", names)
	}
}
