package engine

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/joaovescudero/drover/internal/protocol"
)

func TestAskStateSurvivesLoadState(t *testing.T) {
	s := State{Ask: &protocol.Ask{Key: "k", Message: "m", Items: []protocol.AskQuestion{{Question: "Q", Options: []string{"a", "b"}}}}}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := loadState(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(loaded.Ask, s.Ask) {
		t.Fatalf("ask = %+v", loaded.Ask)
	}
	var wire struct {
		Ask struct{ Questions []string }
	}
	json.Unmarshal(raw, &wire)
	if !reflect.DeepEqual(wire.Ask.Questions, []string{"Q (options: a | b)"}) {
		t.Errorf("questions = %q", wire.Ask.Questions)
	}
	noAsk, _ := json.Marshal(State{})
	var m map[string]any
	json.Unmarshal(noAsk, &m)
	if _, ok := m["ask"]; ok {
		t.Errorf("nil ask was encoded: %s", noAsk)
	}
}
