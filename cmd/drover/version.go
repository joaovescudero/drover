package main

import (
	"fmt"
	"runtime"
	"runtime/debug"

	"github.com/joaovescudero/drover/internal/worker"
)

func versionString() string {
	return fmt.Sprintf("drover %s (%s/%s, %s)", binaryVersion(), runtime.GOOS, runtime.GOARCH, runtime.Version())
}

func binaryVersion() string {
	bi, ok := debug.ReadBuildInfo()
	return resolveVersion(worker.Version, bi, ok)
}

func resolveVersion(ldflagsVersion string, bi *debug.BuildInfo, ok bool) string {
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
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if dirty {
		rev += "-dirty"
	}
	return rev
}
