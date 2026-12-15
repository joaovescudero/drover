package model

import (
	"fmt"
	"strings"
)

const (
	OSDarwin = "darwin"
	OSLinux  = "linux"
)

type OSLabelError struct{ Msg string }

func (e *OSLabelError) Error() string { return e.Msg }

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
			return "", &OSLabelError{fmt.Sprintf("label %s not supported (use os:macos or os:linux)", strings.TrimSpace(l))}
		}
		if goos != "" && g != goos {
			return "", &OSLabelError{fmt.Sprintf("conflicting os: labels (%s, %s)", first, strings.TrimSpace(l))}
		}
		if goos == "" {
			goos, first = g, strings.TrimSpace(l)
		}
	}
	return goos, nil
}

func ValidGOOS(goos string) bool { return goos == OSDarwin || goos == OSLinux }

func OSName(goos string) string {
	switch goos {
	case OSDarwin:
		return "macOS"
	case OSLinux:
		return "Linux"
	}
	return goos
}
