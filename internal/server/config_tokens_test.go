package server

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNewRejectsSharedTokens: two workers sharing a token, or a worker
// sharing admin_token, fail startup with a deterministic error that names
// the ids and never contains the token.
func TestNewRejectsSharedTokens(t *testing.T) {
	adminTok := strings.Repeat("a", 20)
	sharedTok := strings.Repeat("s", 20)
	t.Setenv("T_CT_ADMIN", adminTok)
	t.Setenv("T_CT_SHARED", sharedTok)
	t.Setenv("T_CT_OTHER", strings.Repeat("o", 20))
	t.Setenv("T_CT_ADMIN_COPY", adminTok)
	tokFile := filepath.Join(t.TempDir(), "w.token")
	if err := os.WriteFile(tokFile, []byte(sharedTok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	cases := []struct {
		name    string
		workers map[string]string
		want    []string // substrings the error must contain; nil = no error
	}{
		{"same ref", map[string]string{"alpha": "osenv:T_CT_SHARED", "beta": "osenv:T_CT_SHARED"}, []string{"alpha", "beta"}},
		{"different refs same value", map[string]string{"beta": "osenv:T_CT_SHARED", "alpha": "file:" + tokFile, "gamma": "osenv:T_CT_OTHER"}, []string{"alpha", "beta"}},
		{"admin via env", map[string]string{"alpha": "osenv:T_CT_OTHER", "beta": "osenv:T_CT_ADMIN_COPY"}, []string{"beta", "admin_token"}},
		{"admin literal", map[string]string{"gamma": adminTok}, []string{"gamma", "admin_token"}},
		{"distinct", map[string]string{"alpha": "osenv:T_CT_SHARED", "beta": "osenv:T_CT_OTHER"}, nil},
		{"none", nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var msgs []string
			for i := 0; i < 5; i++ {
				root := t.TempDir()
				cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
					AdminToken: "osenv:T_CT_ADMIN", Workers: c.workers}
				s, err := New(cfg, log)
				if c.want == nil {
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					s.store.Close()
					return
				}
				if err == nil {
					t.Fatal("expected error")
				}
				msg := err.Error()
				for _, w := range c.want {
					if !strings.Contains(msg, w) {
						t.Errorf("error %q does not mention %q", msg, w)
					}
				}
				for _, tok := range []string{adminTok, sharedTok} {
					if strings.Contains(msg, tok) {
						t.Fatalf("error leaks a token: %q", msg)
					}
				}
				if _, statErr := os.Stat(cfg.DataDir); !os.IsNotExist(statErr) {
					t.Errorf("data dir created before token validation failed")
				}
				msgs = append(msgs, msg)
			}
			for _, m := range msgs[1:] {
				if m != msgs[0] {
					t.Fatalf("non-deterministic error: %q vs %q", msgs[0], m)
				}
			}
		})
	}
}
