package push

import (
	"errors"
	"time"

	"github.com/joaovescudero/drover/internal/textutil"
)

const (
	LAEventUpdate = "update"
	LAEventEnd    = "end"
)

const MaxLAMessage = 200

type LAEvent struct {
	Event      string
	Timestamp  time.Time
	Step       string
	Status     string
	WaitingFor string
	StartedAt  time.Time
	Message    string
	Dismissal  time.Time
}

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
		p.APS.ContentState.Message = textutil.Fit(ev.Message, MaxLAMessage)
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
