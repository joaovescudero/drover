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

// External skills (Dir) are copied as whole trees, replaced when their
// source changes, and removed when they leave the list; a user's skill of
// the same name is never touched.
func TestInstallSkillTrees(t *testing.T) {
	dir := t.TempDir()
	src := t.TempDir()
	tree := func(name, body string) string {
		d := filepath.Join(src, body, name)
		os.MkdirAll(filepath.Join(d, "scripts", "sub"), 0o755)
		os.WriteFile(filepath.Join(d, "SKILL.md"), []byte("---\nname: "+name+"\ndescription: d\n---\n"+body), 0o644)
		os.WriteFile(filepath.Join(d, "scripts", "sub", "x.sh"), []byte("echo"), 0o755)
		os.Symlink("/etc/passwd", filepath.Join(d, "leak"))
		return d
	}
	mine := filepath.Join(dir, "skills", "mine", "SKILL.md")
	os.MkdirAll(filepath.Dir(mine), 0o700)
	os.WriteFile(mine, []byte("user skill"), 0o600)

	v1 := tree("ext", "v1")
	if err := installSkills(dir, []Skill{{Name: "ext", Dir: v1}, {Name: "mine", Dir: tree("mine", "v1")}, {Name: "bad.name", Dir: v1}}); err != nil {
		t.Fatal(err)
	}
	ext := filepath.Join(dir, "skills", "ext")
	if fi, err := os.Stat(filepath.Join(ext, "scripts", "sub", "x.sh")); err != nil || fi.Mode().Perm()&0o100 == 0 {
		t.Fatalf("script not copied executable: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(ext, "leak")); !os.IsNotExist(err) {
		t.Fatal("symlink copied")
	}
	if b, _ := os.ReadFile(mine); string(b) != "user skill" {
		t.Fatalf("user's skill overwritten: %q", b)
	}
	if _, err := os.Stat(filepath.Join(dir, "skills", "bad.name")); !os.IsNotExist(err) {
		t.Fatal("invalid name installed")
	}
	// Same source: not copied again (a marker file left there survives).
	os.WriteFile(filepath.Join(ext, "touched"), nil, 0o600)
	installSkills(dir, []Skill{{Name: "ext", Dir: v1}})
	if _, err := os.Stat(filepath.Join(ext, "touched")); err != nil {
		t.Fatal("unchanged skill copied again")
	}
	// New source: replaced as a whole.
	installSkills(dir, []Skill{{Name: "ext", Dir: tree("ext", "v2")}})
	if b, _ := os.ReadFile(filepath.Join(ext, "SKILL.md")); !strings.HasSuffix(string(b), "v2") {
		t.Fatalf("SKILL.md = %q", b)
	}
	if _, err := os.Stat(filepath.Join(ext, "touched")); !os.IsNotExist(err) {
		t.Fatal("old files left")
	}
	installSkills(dir, nil)
	if _, err := os.Stat(ext); !os.IsNotExist(err) {
		t.Fatal("removed skill still there")
	}
	if _, err := os.Stat(mine); err != nil {
		t.Fatal("user skill removed")
	}
}
