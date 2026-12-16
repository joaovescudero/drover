package secrets

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRedactOverlapping(t *testing.T) {
	cases := []struct {
		name   string
		values map[string]string
		in     string
		want   string
	}{
		{
			name:   "prefix shorter first name",
			values: map[string]string{"A": "abcdef12", "B": "abcdef1234567890"},
			in:     "x abcdef1234567890 y",
			want:   "x *** y",
		},
		{
			name:   "prefix names swapped",
			values: map[string]string{"A": "abcdef1234567890", "B": "abcdef12"},
			in:     "x abcdef1234567890 y",
			want:   "x *** y",
		},
		{
			name:   "suffix overlap",
			values: map[string]string{"A": "xxabcdef", "B": "abcdef12345"},
			in:     "xxabcdef12345",
			want:   "***",
		},
		{
			name:   "partial overlap equal length",
			values: map[string]string{"A": "abcdefgh", "B": "cdefghij"},
			in:     "abcdefghij",
			want:   "***",
		},
		{
			name:   "partial overlap with surrounding text",
			values: map[string]string{"A": "abcdefgh", "B": "cdefghij"},
			in:     "x abcdefghij y",
			want:   "x *** y",
		},
		{
			name:   "overlapping occurrences of one secret",
			values: map[string]string{"A": "aaaaaa"},
			in:     "aaaaaaa",
			want:   "***",
		},
		{
			name:   "chain of three overlapping secrets",
			values: map[string]string{"A": "abcdefgh", "B": "efghijkl", "C": "ijklmnop"},
			in:     "-abcdefghijklmnop-",
			want:   "-***-",
		},
		{
			name:   "adjacent secrets stay separate",
			values: map[string]string{"A": "abcdef", "B": "ghijkl"},
			in:     "abcdefghijkl",
			want:   "******",
		},
		{
			name:   "no match",
			values: map[string]string{"A": "abcdef12"},
			in:     "nothing here",
			want:   "nothing here",
		},
		{
			name:   "standalone shorter secret",
			values: map[string]string{"A": "abcdef12", "B": "abcdef1234567890"},
			in:     "abcdef12 and abcdef1234567890",
			want:   "*** and ***",
		},
		{
			name:   "duplicate values",
			values: map[string]string{"A": "dupsecret", "B": "dupsecret"},
			in:     "a dupsecret b dupsecret",
			want:   "a *** b ***",
		},
		{
			name:   "empty value ignored",
			values: map[string]string{"A": "", "B": "realsecret"},
			in:     "keep this realsecret",
			want:   "keep this ***",
		},
		{
			name:   "nil map",
			values: nil,
			in:     "nothing to hide abcdef12",
			want:   "nothing to hide abcdef12",
		},
		{
			name:   "empty input",
			values: map[string]string{"A": "abcdef12"},
			in:     "",
			want:   "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for i := 0; i < 100; i++ {
				r := NewStatic("p", tc.values)
				if got := r.Redact(tc.in); got != tc.want {
					t.Fatalf("iteration %d: Redact(%q) = %q, want %q", i, tc.in, got, tc.want)
				}
			}
		})
	}
}

func TestRedactMinLength(t *testing.T) {
	cases := []struct {
		name  string
		value string
		in    string
		want  string
	}{
		{"five chars not redacted", "abc12", "token abc12 here", "token abc12 here"},
		{"six chars redacted", "abc123", "token abc123 here", "token *** here"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := NewStatic("p", map[string]string{"K": tc.value})
			if got := r.Redact(tc.in); got != tc.want {
				t.Fatalf("Redact(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func writeSecrets(t *testing.T, dir, project, content string, mode os.FileMode) string {
	t.Helper()
	path := File(dir, project)
	if err := os.MkdirAll(Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	writeSecrets(t, dir, "proj", strings.Join([]string{
		"",
		"# a comment",
		"   ",
		"PLAIN=plainvalue",
		"export FOO=bar",
		"  KEY = value  ",
		`DQ="double quoted"`,
		`SQ='single quoted'`,
		"NOEQUALS",
		"CMD=!echo from-cmd",
		"",
	}, "\n"), 0o600)

	r, err := Load(dir, "proj")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := map[string]string{
		"PLAIN": "plainvalue",
		"FOO":   "bar",
		"KEY":   "value",
		"DQ":    "double quoted",
		"SQ":    "single quoted",
		"CMD":   "from-cmd",
	}
	for k, v := range want {
		got, ok := r.Get(k)
		if !ok || got != v {
			t.Errorf("Get(%q) = %q, %v; want %q, true", k, got, ok, v)
		}
		res, err := r.Resolve("secret:" + k)
		if err != nil || res != v {
			t.Errorf("Resolve(secret:%s) = %q, %v; want %q", k, res, err, v)
		}
	}
	for _, k := range []string{"NOEQUALS", "# a comment", "export FOO"} {
		if _, ok := r.Get(k); ok {
			t.Errorf("Get(%q) unexpectedly set", k)
		}
	}
}

func TestLoadCommandFailure(t *testing.T) {
	dir := t.TempDir()
	writeSecrets(t, dir, "proj", "GOOD=ok\nBAD=!exit 3\n", 0o600)
	_, err := Load(dir, "proj")
	if err == nil {
		t.Fatal("Load: expected error for failing command")
	}
	if !strings.Contains(err.Error(), "BAD") {
		t.Fatalf("error %q does not name BAD", err)
	}
}

func TestLoadMissingFile(t *testing.T) {
	r, err := Load(t.TempDir(), "nope")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if r == nil {
		t.Fatal("Load returned nil resolver")
	}
	if _, err := r.Resolve("secret:X"); err == nil {
		t.Fatal("Resolve(secret:X) on empty resolver: expected error")
	}
}

func TestLoadRejectsGroupReadable(t *testing.T) {
	for _, mode := range []os.FileMode{0o644, 0o640} {
		t.Run(mode.String(), func(t *testing.T) {
			dir := t.TempDir()
			writeSecrets(t, dir, "proj", "A=abcdefgh\n", mode)
			_, err := Load(dir, "proj")
			if err == nil {
				t.Fatalf("Load with mode %v: expected error", mode)
			}
			if !strings.Contains(err.Error(), "chmod 600") {
				t.Fatalf("error %q does not mention chmod 600", err)
			}
		})
	}
}

func TestResolve(t *testing.T) {
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "tok"), []byte("  file-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", tmp)
	t.Setenv("SECRETS_TEST_DIR", tmp)
	const envName = "DROVER_SECRETS_TEST_OSENV"
	t.Setenv(envName, "env-value")
	const unsetEnv = "DROVER_SECRETS_TEST_UNSET_9f3a"
	os.Unsetenv(unsetEnv)

	r := NewStatic("p", map[string]string{"NAME": "secret-value"})
	cases := []struct {
		name    string
		ref     string
		want    string
		wantErr bool
	}{
		{"empty", "", "", false},
		{"secret set", "secret:NAME", "secret-value", false},
		{"secret unset", "secret:MISSING", "", true},
		{"file absolute", "file:" + filepath.Join(tmp, "tok"), "file-value", false},
		{"file missing", "file:" + filepath.Join(tmp, "missing"), "", true},
		{"file home", "file:~/tok", "file-value", false},
		{"file env var", "file:$SECRETS_TEST_DIR/tok", "file-value", false},
		{"osenv set", "osenv:" + envName, "env-value", false},
		{"osenv unset", "osenv:" + unsetEnv, "", true},
		{"literal", "just-a-literal", "just-a-literal", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := r.Resolve(tc.ref)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Resolve(%q) err = %v, wantErr %v", tc.ref, err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("Resolve(%q) = %q, want %q", tc.ref, got, tc.want)
			}
			got, err = ResolveRef(tc.ref)
			if strings.HasPrefix(tc.ref, "secret:") {
				if err == nil || !strings.Contains(err.Error(), "only work in project config") {
					t.Fatalf("ResolveRef(%q) err = %v, want a project-only error", tc.ref, err)
				}
			} else if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("ResolveRef(%q) = %q, %v", tc.ref, got, err)
			}
		})
	}
	if got := r.Redact("file-value env-value secret-value just-a-literal"); got != "*** *** *** just-a-literal" {
		t.Errorf("Redact after Resolve = %q", got)
	}
}

func TestRedactAuthorization(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"header bearer", "Authorization: Bearer abc.def-123", "Authorization: Bearer ***"},
		{"json basic", `{"authorization":"Basic dXNlcjpwYXNz"}`, `{"authorization":"Basic ***"}`},
		{"standalone bearer", "token is bearer abcdefgh12 ok", "token is bearer *** ok"},
		{"short bearer unchanged", "bearer short", "bearer short"},
		{"no tokens", "nothing sensitive here", "nothing sensitive here"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RedactAuthorization(tc.in); got != tc.want {
				t.Fatalf("RedactAuthorization(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func FuzzRedactNoSecretLeaks(f *testing.F) {
	f.Add("abcdefgh", "cdefghij", "x abcdefghij y")
	f.Add("aaaaaa", "aaaaab", "aaaaaaaaab")
	f.Add("xxabcdef", "abcdef12345", "xxabcdef12345")
	f.Fuzz(func(t *testing.T, a, b, in string) {
		r := NewStatic("p", map[string]string{"A": a, "B": b})
		got := r.Redact(in)
		for _, v := range []string{a, b} {
			if len(v) < 6 || strings.Contains(v, "*") {
				continue
			}
			if strings.Contains(got, v) {
				t.Fatalf("Redact(%q) = %q still contains %q", in, got, v)
			}
		}
	})
}
