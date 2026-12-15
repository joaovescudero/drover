package model

import (
	"fmt"
	"strings"
)

// OS label values (GOOS names, like the health checks' `os:`).
const (
	OSDarwin = "darwin"
	OSLinux  = "linux"
)

// OSLabelError is an invalid or conflicting `os:` label on a task. It is a
// problem of the task (fix its labels and retry), not of drover.
type OSLabelError struct{ Msg string }

func (e *OSLabelError) Error() string { return e.Msg }

// RequiredOS returns the operating system (GOOS) a task's `os:` label asks
// for: `os:macos` / `os:darwin` give "darwin", `os:linux` gives "linux",
// no `os:` label gives "" (any worker). Labels are compared case-insensitively
// after trimming. An unknown value or two labels naming different systems
// return an *OSLabelError.
func RequiredOS(labels []string) (string, error) {
	goos, first := "", ""
	for _, l := range labels {
		n := strings.ToLower(strings.TrimSpace(l))
		v, ok := strings.CutPrefix(n, "os:")
		if !ok {
			continue
		}
		var g string
		switch strings.TrimSpace(v) {
		case "macos", "darwin":
			g = OSDarwin
		case "linux":
			g = OSLinux
		default:
			return "", &OSLabelError{fmt.Sprintf("label %s não suportada (use os:macos ou os:linux)", strings.TrimSpace(l))}
		}
		if goos != "" && g != goos {
			return "", &OSLabelError{fmt.Sprintf("labels os: conflitantes (%s, %s)", first, strings.TrimSpace(l))}
		}
		if goos == "" {
			goos, first = g, strings.TrimSpace(l)
		}
	}
	return goos, nil
}

// ValidGOOS reports whether goos is a value RequiredOS can return (other
// than "").
func ValidGOOS(goos string) bool { return goos == OSDarwin || goos == OSLinux }

// OSName is the display name of a GOOS value (macOS, Linux).
func OSName(goos string) string {
	switch goos {
	case OSDarwin:
		return "macOS"
	case OSLinux:
		return "Linux"
	}
	return goos
}
