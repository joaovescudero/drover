package engine

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestAskStateJSONDerivesQuestionsFromItems(t *testing.T) {
	a := AskState{Key: "ask#1", Message: "m", Items: []AskQuestion{
		{Question: "Which DB?", Why: "schema", Options: []string{"pg", "mysql"}},
		{Question: "Deadline?"},
	}}
	got, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"key":"ask#1","message":"m","questions":["Which DB? — _schema_ (options: pg | mysql)","Deadline?"],` +
		`"items":[{"question":"Which DB?","why":"schema","options":["pg","mysql"]},{"question":"Deadline?"}]}`
	if string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	ptr, _ := json.Marshal(&a)
	if string(ptr) != want {
		t.Errorf("pointer encoding = %s", ptr)
	}
}

func TestAskStateJSONEmptyQuestionsIsArray(t *testing.T) {
	got, _ := json.Marshal(AskState{Key: "k", Message: "m"})
	if string(got) != `{"key":"k","message":"m","questions":[]}` {
		t.Errorf("got %s", got)
	}
}

func TestAskStateJSONLegacyQuestionsOnly(t *testing.T) {
	var a AskState
	if err := json.Unmarshal([]byte(`{"key":"k","message":"m","questions":["q1","q2"]}`), &a); err != nil {
		t.Fatal(err)
	}
	want := AskState{Key: "k", Message: "m", Items: []AskQuestion{{Question: "q1"}, {Question: "q2"}}}
	if !reflect.DeepEqual(a, want) {
		t.Fatalf("decoded = %+v", a)
	}
	got, _ := json.Marshal(a)
	if string(got) != `{"key":"k","message":"m","questions":["q1","q2"],"items":[{"question":"q1"},{"question":"q2"}]}` {
		t.Errorf("re-encoded = %s", got)
	}
}

func TestAskStateJSONItemsWinOverQuestions(t *testing.T) {
	var a AskState
	in := `{"key":"k","message":"m","questions":["stale","extra"],"items":[{"question":"fresh","why":"w"}]}`
	if err := json.Unmarshal([]byte(in), &a); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a.Items, []AskQuestion{{Question: "fresh", Why: "w"}}) {
		t.Fatalf("items = %+v", a.Items)
	}
	got, _ := json.Marshal(a)
	if string(got) != `{"key":"k","message":"m","questions":["fresh — _w_"],"items":[{"question":"fresh","why":"w"}]}` {
		t.Errorf("re-encoded = %s", got)
	}
}

func TestAskStateSurvivesLoadState(t *testing.T) {
	s := State{Ask: &AskState{Key: "k", Message: "m", Items: []AskQuestion{{Question: "Q", Options: []string{"a", "b"}}}}}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadState(raw)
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
