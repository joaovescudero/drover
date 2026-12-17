package buildinfo

import (
	"runtime/debug"
	"strings"
	"testing"
)

func TestResolve(t *testing.T) {
	vcs := func(rev, modified string) *debug.BuildInfo {
		return &debug.BuildInfo{
			Main: debug.Module{Version: "(devel)"},
			Settings: []debug.BuildSetting{
				{Key: "vcs.revision", Value: rev},
				{Key: "vcs.modified", Value: modified},
			},
		}
	}
	const rev = "0123456789abcdef0123456789abcdef01234567"
	cases := []struct {
		name    string
		ldflags string
		bi      *debug.BuildInfo
		ok      bool
		want    string
	}{
		{"ldflags wins", "v0.3.1-2-gabc123", vcs(rev, "true"), true, "v0.3.1-2-gabc123"},
		{"module version", "dev", &debug.BuildInfo{Main: debug.Module{Version: "v1.2.3"}}, true, "v1.2.3"},
		{"vcs dirty", "dev", vcs(rev, "true"), true, "0123456789ab-dirty"},
		{"vcs clean", "dev", vcs(rev, "false"), true, "0123456789ab"},
		{"short revision", "dev", vcs("abc", "false"), true, "abc"},
		{"devel without vcs", "dev", &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}, true, "dev"},
		{"no build info", "dev", nil, false, "dev"},
		{"empty ldflags", "", nil, false, "dev"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := resolve(c.ldflags, c.bi, c.ok); got != c.want {
				t.Fatalf("resolve() = %q, want %q", got, c.want)
			}
		})
	}
}

func TestString(t *testing.T) {
	s := String()
	if !strings.HasPrefix(s, "drover ") || !strings.Contains(s, "/") || strings.Contains(s, "\n") {
		t.Fatalf("unexpected version string %q", s)
	}
}
