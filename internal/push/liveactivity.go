package push

import (
	"errors"
	"time"
)

// Live Activity events (aps.event).
const (
	LAEventUpdate = "update"
	LAEventEnd    = "end"
)

// MaxLAMessage bounds the message shown by the Live Activity (bytes, cut
// at a rune boundary with "…").
const MaxLAMessage = 200

// LAEvent is one Live Activity push of a run.
type LAEvent struct {
	Event      string    // LAEventUpdate | LAEventEnd
	Timestamp  time.Time // aps.timestamp: the activity drops pushes older than the last one
	Step       string
	Status     string
	WaitingFor string
	StartedAt  time.Time // run.created_at
	Message    string
	Dismissal  time.Time // end only: when the activity leaves the Lock Screen
}

// laContentState is the ContentState of the app's RunActivityAttributes.
// The keys must be exactly the CodingKeys of RunActivityContent (Swift):
// iOS silently drops a push it cannot decode. Dates are Unix seconds.
type laContentState struct {
	Step       string `json:"step"`
	Status     string `json:"status"`
	WaitingFor string `json:"waiting_for"`
	StartedAt  int64  `json:"started_at"`
	Message    string `json:"message"`
}

type laAPS struct {
	Timestamp     int64          `json:"timestamp"`
	Event         string         `json:"event"`
	ContentState  laContentState `json:"content-state"`
	DismissalDate int64          `json:"dismissal-date,omitempty"`
}

type laPayload struct {
	APS laAPS `json:"aps"`
}

// LiveActivityPayload builds the JSON of a liveactivity push. The message
// is cut to MaxLAMessage; if the payload still exceeds MaxPayload, the
// message and then the step are cut further (rune boundary, "…").
func LiveActivityPayload(ev LAEvent) ([]byte, error) {
	switch ev.Event {
	case LAEventUpdate, LAEventEnd:
	default:
		return nil, errors.New("live activity event must be update or end")
	}
	p := laPayload{APS: laAPS{
		Timestamp: ev.Timestamp.Unix(),
		Event:     ev.Event,
		ContentState: laContentState{Step: ev.Step, Status: ev.Status, WaitingFor: ev.WaitingFor,
			StartedAt: ev.StartedAt.Unix(), Message: ev.Message},
	}}
	if len(ev.Message) > MaxLAMessage {
		p.APS.ContentState.Message = cut(ev.Message, MaxLAMessage)
	}
	if ev.Event == LAEventEnd && !ev.Dismissal.IsZero() {
		p.APS.DismissalDate = ev.Dismissal.Unix()
	}
	b, err := encode(p)
	if err != nil || len(b) <= MaxPayload {
		return b, err
	}
	enc := func() ([]byte, error) { return encode(p) }
	cs := &p.APS.ContentState
	if b, err := fitLongest(&cs.Message, cs.Message, enc); err != nil || b != nil {
		return b, err
	}
	cs.Message = ""
	if b, err := fitLongest(&cs.Step, ev.Step, enc); err != nil || b != nil {
		return b, err
	}
	return nil, errors.New("live activity payload too large without step and message")
}
