package protocol

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestAskJSONDerivesQuestionsFromItems(t *testing.T) {
	a := Ask{Key: "ask#1", Message: "m", Items: []AskQuestion{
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

func TestAskJSONEmptyQuestionsIsArray(t *testing.T) {
	got, _ := json.Marshal(Ask{Key: "k", Message: "m"})
	if string(got) != `{"key":"k","message":"m","questions":[]}` {
		t.Errorf("got %s", got)
	}
}

func TestAskJSONLegacyQuestionsOnly(t *testing.T) {
	var a Ask
	if err := json.Unmarshal([]byte(`{"key":"k","message":"m","questions":["q1","q2"]}`), &a); err != nil {
		t.Fatal(err)
	}
	want := Ask{Key: "k", Message: "m", Items: []AskQuestion{{Question: "q1"}, {Question: "q2"}}}
	if !reflect.DeepEqual(a, want) {
		t.Fatalf("decoded = %+v", a)
	}
	got, _ := json.Marshal(a)
	if string(got) != `{"key":"k","message":"m","questions":["q1","q2"],"items":[{"question":"q1"},{"question":"q2"}]}` {
		t.Errorf("re-encoded = %s", got)
	}
}

func TestAskJSONItemsWinOverQuestions(t *testing.T) {
	var a Ask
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
