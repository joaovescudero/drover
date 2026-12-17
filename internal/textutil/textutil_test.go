package textutil

import (
	"testing"
	"unicode/utf8"
)

func TestCutsKeepRunesWhole(t *testing.T) {
	s := "ação-ação-ação"
	for n := 0; n <= len(s)+1; n++ {
		for name, got := range map[string]string{
			"Truncate": Truncate(s, n), "Fit": Fit(s, n), "Clip": Clip(s, n), "Tail": Tail(s, n),
		} {
			if !utf8.ValidString(got) {
				t.Errorf("%s(%d) = %q splits a rune", name, n, got)
			}
		}
		if n > 0 && len(Fit(s, n)) > n {
			t.Errorf("Fit(%d) = %q exceeds the budget", n, Fit(s, n))
		}
		if len(Clip(s, n)) > n {
			t.Errorf("Clip(%d) = %q exceeds the budget", n, Clip(s, n))
		}
	}
	if Fit("short", 10) != "short" || Clip("short", 10) != "short" {
		t.Error("strings within budget must be kept")
	}
}

func TestTruncateRunes(t *testing.T) {
	if got := TruncateRunes("abcdef", 4); got != "abc…" {
		t.Errorf("got %q", got)
	}
	if got := TruncateRunes("ab cdef", 4); got != "ab…" {
		t.Errorf("trailing space before the ellipsis: got %q", got)
	}
	if got := TruncateRunes("abcd", 4); got != "abcd" {
		t.Errorf("got %q", got)
	}
}

func TestFirstLine(t *testing.T) {
	if got := FirstLine("\n  \n  first \nsecond"); got != "first" {
		t.Errorf("got %q", got)
	}
}

func TestGroupCode(t *testing.T) {
	for in, want := range map[string]string{
		"ABCD2345":     "ABCD-2345",
		"ABCD2345WXYZ": "ABCD-2345-WXYZ",
		"ABC":          "ABC",
		"":             "",
		"ABCDE":        "ABCDE",
	} {
		if got := GroupCode(in); got != want {
			t.Errorf("GroupCode(%q) = %q, want %q", in, got, want)
		}
	}
}
