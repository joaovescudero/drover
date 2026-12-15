package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallSkills(t *testing.T) {
	dir := t.TempDir()
	mine := filepath.Join(dir, "skills", "mine", "SKILL.md")
	os.MkdirAll(filepath.Dir(mine), 0o700)
	os.WriteFile(mine, []byte("user skill"), 0o600)

	if err := installSkills(dir, []Skill{{Name: "style", Description: `Use "house": style`, Body: "Do it.\n"}, {Name: "mine", Description: "x", Body: "y"}}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "skills", "style", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "---\nname: style\ndescription: \"Use \\\"house\\\": style\"\n---\n\nDo it.\n"; string(b) != want {
		t.Fatalf("SKILL.md = %q, want %q", b, want)
	}
	if b, _ := os.ReadFile(mine); string(b) != "user skill" {
		t.Fatalf("user's own skill overwritten: %q", b)
	}
	// Dropping a managed skill removes it; the user's stays.
	if err := installSkills(dir, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "skills", "style")); !os.IsNotExist(err) {
		t.Fatalf("removed skill still there: %v", err)
	}
	if _, err := os.Stat(mine); err != nil {
		t.Fatalf("user skill removed: %v", err)
	}
	// Nothing to do: no dirs created.
	empty := t.TempDir()
	if err := installSkills(empty, nil); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(empty); len(ents) != 0 || strings.Contains(empty, "skills") {
		t.Fatalf("created %v", ents)
	}
}
