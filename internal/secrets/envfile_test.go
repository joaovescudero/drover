package secrets

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const sampleEnv = "# comment\r\nexport A=1\r\nB = \"two\"\r\nnot a pair\r\nPWNED=!touch PWNED_FILE\r\nA=3\r\n\r\nC='x=y'\r\n"

func TestParseNeverExecutes(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	es := Parse([]byte(sampleEnv))
	if got := strings.Join(Keys(es), ","); got != "B,PWNED,A,C" {
		t.Fatalf("keys %q", got)
	}
	if es[1].Line != "PWNED=!touch PWNED_FILE\r" || es[2].Line != "A=3\r" {
		t.Fatalf("raw lines: %q", es)
	}
	if _, err := os.Stat(filepath.Join(dir, "PWNED_FILE")); err == nil {
		t.Fatal("!cmd executed")
	}
}

func TestFilter(t *testing.T) {
	es := Parse([]byte(sampleEnv))
	data, missing := Filter(es, []string{"C", "PWNED", "A"})
	if missing != nil || string(data) != "PWNED=!touch PWNED_FILE\r\nA=3\r\nC='x=y'\r\n" {
		t.Fatalf("filter: %q %v", data, missing)
	}
	if data, missing := Filter(es, []string{"A", "K2", "K3"}); data != nil || !slices.Equal(missing, []string{"K2", "K3"}) {
		t.Fatalf("missing: %q %v", data, missing)
	}
}

func TestMerge(t *testing.T) {
	existing := "# keep me\nA=old\nexport B=old\nKEEP=1"
	got := string(Merge([]byte(existing), []byte("B=new\nNEW=n\nA=new\n")))
	want := "# keep me\nA=new\nB=new\nKEEP=1\nNEW=n\n"
	if got != want {
		t.Fatalf("merge:\n%q\nwant\n%q", got, want)
	}
	if got := string(Merge(nil, []byte("A=1\n"))); got != "A=1\n" {
		t.Fatalf("merge into empty: %q", got)
	}
}

func TestWriteFile(t *testing.T) {
	dir := t.TempDir()
	data := []byte(sampleEnv)
	if err := WriteFile(dir, "acme", data); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(File(dir, "acme"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", st, err)
	}
	if ds, _ := os.Stat(Dir(dir)); ds.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %o", ds.Mode().Perm())
	}
	if b, _ := os.ReadFile(File(dir, "acme")); string(b) != sampleEnv {
		t.Fatalf("content %q", b)
	}
	if err := os.Chmod(File(dir, "acme"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(dir, "acme", []byte("X=1\n")); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(File(dir, "acme")); st.Mode().Perm() != 0o600 {
		t.Fatalf("overwrite mode %o", st.Mode().Perm())
	}
	if err := WriteFile(dir, "missing/sub", []byte("X=1\n")); err == nil {
		t.Fatal("write into a missing dir succeeded")
	}
	ents, _ := os.ReadDir(Dir(dir))
	if len(ents) != 1 {
		t.Fatalf("leftover files: %v", ents)
	}
}
