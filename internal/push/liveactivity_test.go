package push

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// The golden files are shared with the app: drover-ui keeps a copy in
// apple/Packages/ControlPanelKit/Tests/LiveActivitySupportTests/Fixtures, which
// RunActivityContent must decode (`make check-fixtures` there compares them).
func golden(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := json.Compact(&out, b); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestLiveActivityPayloadGolden(t *testing.T) {
	created := time.Unix(1_700_000_000, 0)
	for _, c := range []struct {
		file string
		ev   LAEvent
	}{
		{"liveactivity_update.json", LAEvent{Event: LAEventUpdate, Timestamp: time.Unix(1_700_000_100, 500_000_000),
			Step: "implement", Status: "running", WaitingFor: "approval", StartedAt: created, Message: "Aguardando aprovação do plano",
			Dismissal: time.Unix(1_800_000_000, 0)}}, // ignored on update
		{"liveactivity_end.json", LAEvent{Event: LAEventEnd, Timestamp: time.Unix(1_700_003_600, 0),
			Step: "pr", Status: "succeeded", StartedAt: created.Add(999 * time.Millisecond), Message: "PR aberto: ação concluída",
			Dismissal: time.Unix(1_700_005_400, 0)}},
	} {
		b, err := LiveActivityPayload(c.ev)
		if err != nil {
			t.Fatal(err)
		}
		if want := golden(t, c.file); !bytes.Equal(b, want) {
			t.Errorf("%s:\n got %s\nwant %s", c.file, b, want)
		}
	}
	if _, err := LiveActivityPayload(LAEvent{Event: "start"}); err == nil {
		t.Error("event start accepted")
	}
}

func TestLiveActivityPayloadTruncated(t *testing.T) {
	type cs struct {
		Step, Message string
	}
	decode := func(b []byte) cs {
		var p struct {
			APS struct {
				CS cs `json:"content-state"`
			} `json:"aps"`
		}
		if err := json.Unmarshal(b, &p); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		return p.APS.CS
	}
	// The message alone is capped.
	b, err := LiveActivityPayload(LAEvent{Event: LAEventUpdate, Step: "s", Message: strings.Repeat("ação ", 100)})
	if err != nil {
		t.Fatal(err)
	}
	if m := decode(b).Message; len(m) > MaxLAMessage || !utf8.ValidString(m) || !strings.HasSuffix(m, "…") {
		t.Fatalf("message %d bytes: %q", len(m), m)
	}
	// A huge step is cut once the message is gone.
	for name, step := range map[string]string{
		"ascii": strings.Repeat("x", 10_000),
		"runes": strings.Repeat("ação 🚀 ", 2_000),
		"esc":   strings.Repeat("<\"\n>", 3_000),
	} {
		b, err := LiveActivityPayload(LAEvent{Event: LAEventEnd, Step: step, Message: strings.Repeat("m", 500),
			Dismissal: time.Unix(1, 0)})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(b) > MaxPayload || len(b) < MaxPayload-16 {
			t.Fatalf("%s: %d bytes", name, len(b))
		}
		c := decode(b)
		if c.Message != "" || !utf8.ValidString(c.Step) || !strings.HasSuffix(c.Step, "…") {
			t.Fatalf("%s: step %.40q message %q", name, c.Step, c.Message)
		}
	}
}

func TestSendLiveActivityHeaders(t *testing.T) {
	f := newFake(t)
	a, _, _ := newTestAPNs(t, f)
	for _, prio := range []int{PriorityLow, PriorityHigh} {
		n := Notification{Token: "abcdef0123", Environment: EnvSandbox, PushType: PushTypeLiveActivity, Priority: prio,
			Expiration: time.Unix(1_700_003_600, 0), Payload: []byte(`{"aps":{}}`)}
		if res, err := a.Send(context.Background(), n); err != nil || res.Status != 200 {
			t.Fatalf("send: %+v %v", res, err)
		}
	}
	// An alert keeps its headers.
	if _, err := a.Send(context.Background(), note(EnvSandbox)); err != nil {
		t.Fatal(err)
	}
	reqs := f.requests()
	for i, want := range []map[string]string{
		{"apns-push-type": "liveactivity", "apns-topic": "com.example.app.push-type.liveactivity", "apns-priority": "5", "apns-expiration": "1700003600"},
		{"apns-push-type": "liveactivity", "apns-topic": "com.example.app.push-type.liveactivity", "apns-priority": "10", "apns-expiration": "1700003600"},
		{"apns-push-type": "alert", "apns-topic": "com.example.app", "apns-priority": "10", "apns-expiration": "1700086400"},
	} {
		for h, v := range want {
			if got := reqs[i].header.Get(h); got != v {
				t.Errorf("request %d: %s = %q, want %q", i, h, got, v)
			}
		}
	}
	if reqs[0].header.Get("apns-collapse-id") != "" {
		t.Errorf("live activity collapse id: %q", reqs[0].header.Get("apns-collapse-id"))
	}
}
