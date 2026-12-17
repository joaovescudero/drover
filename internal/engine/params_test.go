package engine

import (
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/config"
)

func TestEveryStepTypeHasAKind(t *testing.T) {
	for typ := range config.KnownStepTypes {
		if _, ok := stepKinds[typ]; !ok {
			t.Errorf("step type %s has no handler", typ)
		}
	}
	for typ := range stepKinds {
		if !config.KnownStepTypes[typ] {
			t.Errorf("handler for %s, which config rejects", typ)
		}
	}
}

func TestParamsRejectBadValues(t *testing.T) {
	w := &params{m: map[string]any{"force": "True", "draft": "", "timeout": "90s"}}
	if !bl(w, "force", false) || bl(w, "draft", false) || dur(w, "timeout", 0) != 90*time.Second || w.err != nil {
		t.Fatalf("valid values: err=%v", w.err)
	}
	w = &params{m: map[string]any{"force": "yes please"}}
	if bl(w, "force", false) || w.err == nil || !strings.Contains(w.err.Error(), "with.force") {
		t.Errorf("bad flag: err=%v", w.err)
	}
	w = &params{m: map[string]any{"timeout": 60}}
	if dur(w, "timeout", time.Minute) != time.Minute || w.err == nil || !strings.Contains(w.err.Error(), "with.timeout") {
		t.Errorf("bad duration: err=%v", w.err)
	}
}
