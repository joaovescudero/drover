package push

import (
	"bytes"
	"encoding/json"
	"errors"
	"unicode/utf8"
)

// MaxPayload is the APNs limit for an alert payload.
const MaxPayload = 4096

// Events of a run that notify the app.
const (
	EventApproval  = "approval"  // waiting for an approval
	EventInput     = "input"     // waiting for answers (ask step)
	EventFailed    = "failed"    // run finished failed
	EventSucceeded = "succeeded" // run finished succeeded
)

// Notification categories the app registers actions for.
const (
	CategoryApproval  = "APPROVAL"   // Aprovar / Pedir mudanças / Rejeitar
	CategoryInput     = "INPUT"      // answers are typed in the app: open the run
	CategoryRunStatus = "RUN_STATUS" // open the run
)

// Message is what a run notification says.
type Message struct {
	Event       string
	RunID       string
	ApprovalKey string // Decision.Key to send back (approval/input only)
	Title, Body string
}

// Category is the aps.category of an event. An ask (input) has its own
// category: approving it from the notification would skip the questions.
func Category(event string) string {
	switch event {
	case EventApproval:
		return CategoryApproval
	case EventInput:
		return CategoryInput
	}
	return CategoryRunStatus
}

// WaitsForPerson reports whether the event is a run waiting for a decision
// (approval or answers): it carries approval_key and notifies once per key.
func WaitsForPerson(event string) bool {
	return event == EventApproval || event == EventInput
}

type alert struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

type aps struct {
	Alert    alert  `json:"alert"`
	Sound    string `json:"sound"`
	Category string `json:"category"`
}

type payload struct {
	APS         aps    `json:"aps"`
	RunID       string `json:"run_id"`
	ApprovalKey string `json:"approval_key,omitempty"` // approval and input only
	Event       string `json:"event"`
}

// Payload builds the JSON of m, cutting the body (then the title) at a rune
// boundary, with "…", to the longest prefix that fits in MaxPayload.
func Payload(m Message) ([]byte, error) {
	p := payload{
		APS:   aps{Alert: alert{Title: m.Title, Body: m.Body}, Sound: "default", Category: Category(m.Event)},
		RunID: m.RunID, Event: m.Event,
	}
	if WaitsForPerson(m.Event) {
		p.ApprovalKey = m.ApprovalKey
	}
	b, err := encode(p)
	if err != nil || len(b) <= MaxPayload {
		return b, err
	}
	enc := func() ([]byte, error) { return encode(p) }
	if b, err := fitLongest(&p.APS.Alert.Body, m.Body, enc); err != nil || b != nil {
		return b, err
	}
	p.APS.Alert.Body = ""
	if b, err := fitLongest(&p.APS.Alert.Title, m.Title, enc); err != nil || b != nil {
		return b, err
	}
	return nil, errors.New("payload too large without title and body")
}

// fitLongest sets *field to the longest cut of full whose encoding fits in
// MaxPayload and returns that encoding (nil when even "" does not fit). The
// JSON size grows with the kept prefix: binary search it.
func fitLongest(field *string, full string, encode func() ([]byte, error)) ([]byte, error) {
	var best []byte
	lo, hi := 0, len(full)
	for lo <= hi {
		mid := (lo + hi) / 2
		*field = cut(full, mid)
		b, err := encode()
		if err != nil {
			return nil, err
		}
		if len(b) <= MaxPayload {
			best, lo = b, mid+1
		} else {
			hi = mid - 1
		}
	}
	return best, nil
}

func encode(p any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(p); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// cut keeps at most n bytes of s, ending at a rune boundary, plus "…" (which
// counts in n). n <= len("…") gives "".
func cut(s string, n int) string {
	const ellipsis = "…"
	n -= len(ellipsis)
	if n <= 0 {
		return ""
	}
	if n >= len(s) {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + ellipsis
}
