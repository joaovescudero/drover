package buildinfo

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"sync"

	"github.com/joaovescudero/drover/internal/textutil"
)

var version = "dev"

var Version = sync.OnceValue(func() string {
	bi, ok := debug.ReadBuildInfo()
	return resolve(version, bi, ok)
})

func String() string {
	return fmt.Sprintf("drover %s (%s/%s, %s)", Version(), runtime.GOOS, runtime.GOARCH, runtime.Version())
}

func resolve(ldflagsVersion string, bi *debug.BuildInfo, ok bool) string {
	if ldflagsVersion != "" && ldflagsVersion != "dev" {
		return ldflagsVersion
	}
	if !ok || bi == nil {
		return "dev"
	}
	if v := bi.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	var rev string
	var dirty bool
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev == "" {
		return "dev"
	}
	rev = textutil.ShortSHA(rev)
	if dirty {
		rev += "-dirty"
	}
	return rev
}
