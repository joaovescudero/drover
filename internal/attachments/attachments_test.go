package attachments

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIDs(t *testing.T) {
	text := "see ![a](attachment:att_A1) and ![b](attachment:att_b-2_x)\n" +
		Marker("att_C3") + " again (attachment:att_A1)"
	got := strings.Join(IDs(text), ",")
	if got != "att_A1,att_b-2_x,att_C3" {
		t.Fatalf("IDs = %s", got)
	}
	if len(IDs("no refs here, attachment: none")) != 0 {
		t.Fatal("expected no ids")
	}
}

func TestRewriteLinks(t *testing.T) {
	in := "x ![imagem-1.png](attachment:att_1) y ![z](attachment:att_2)"
	got := RewriteLinks(in, map[string]string{"att_1": "/tmp/a/att_1.png"})
	want := "x ![imagem-1.png](/tmp/a/att_1.png)<!-- drover:attachment:att_1 --> y ![z](attachment:att_2)"
	if got != want {
		t.Fatalf("got %q", got)
	}
	if ids := IDs(got); len(ids) != 2 || ids[0] != "att_1" {
		t.Fatalf("ids lost after rewrite: %v", ids)
	}
}

type fakeFetcher struct{ calls int }

func (f *fakeFetcher) Fetch(_ context.Context, id string) (string, string, []byte, error) {
	f.calls++
	if id == "att_bad" {
		return "", "", nil, errors.New("boom")
	}
	return "imagem-1.png", "image/png", []byte("PNG" + id), nil
}

func TestMaterialize(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sub")
	f := &fakeFetcher{}
	files, errs := Materialize(context.Background(), f, dir, []string{"att_ok", "att_bad"})
	if len(files) != 1 || len(errs) != 1 || errs["att_bad"] == nil {
		t.Fatalf("files=%v errs=%v", files, errs)
	}
	if files[0].Path != filepath.Join(dir, "att_ok.png") || files[0].Name != "imagem-1.png" {
		t.Fatalf("file = %+v", files[0])
	}
	st, err := os.Stat(files[0].Path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("stat %v %v", st, err)
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", st.Mode())
	}
	// second time: already on disk, not fetched again
	files, _ = Materialize(context.Background(), f, dir, []string{"att_ok"})
	if f.calls != 2 || len(files) != 1 || files[0].Mime != "image/png" {
		t.Fatalf("calls=%d files=%v", f.calls, files)
	}
}
