package model

import (
	"errors"
	"strings"
	"testing"
)

func TestRequiredOS(t *testing.T) {
	for _, c := range []struct {
		labels []string
		want   string
		err    string
	}{
		{nil, "", ""},
		{[]string{"bug", "hosts:x"}, "", ""},
		{[]string{"os:macos"}, "darwin", ""},
		{[]string{"os:darwin"}, "darwin", ""},
		{[]string{"OS:MacOS"}, "darwin", ""},
		{[]string{"  os:Linux "}, "linux", ""},
		{[]string{"os:macos", "OS:Darwin"}, "darwin", ""},
		{[]string{"os:linux", "os:linux"}, "linux", ""},
		{[]string{"os:windows"}, "", "label os:windows não suportada (use os:macos ou os:linux)"},
		{[]string{"os:foo"}, "", "label os:foo não suportada"},
		{[]string{"os:"}, "", "label os: não suportada"},
		{[]string{"os:macos", "os:linux"}, "", "labels os: conflitantes (os:macos, os:linux)"},
	} {
		got, err := RequiredOS(c.labels)
		if c.err != "" {
			var le *OSLabelError
			if err == nil || !errors.As(err, &le) || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%v: err %v, want %q", c.labels, err, c.err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%v: got %q, %v; want %q", c.labels, got, err, c.want)
		}
	}
}
