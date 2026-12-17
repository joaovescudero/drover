package protocol

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
)

const (
	WaitingApproval = "approval"
	WaitingInput    = "input"
	WaitingChecks   = "checks"
	WaitingReview   = "review"
	WaitingQuota    = "quota"
	WaitingSlot     = "slot"
)

func WaitsForPerson(w string) bool { return w == WaitingApproval || w == WaitingInput }

var HoldingAgent = []string{"", WaitingSlot}

const (
	EventInfo     = "info"
	EventWarn     = "warn"
	EventError    = "error"
	EventStep     = "step"
	EventTool     = "tool"
	EventAgent    = "agent"
	EventInternal = "internal"
)

const StepStart = "@start"

const StepAutopilot = "autopilot"

func RetryFrom(from string) string {
	if from == "" || from == config.StepEnd {
		return StepStart
	}
	return from
}

type RunState struct {
	Task   model.Task         `json:"task"`
	PR     *model.PullRequest `json:"pr,omitempty"`
	Visits map[string]int     `json:"visits"`
	Ask    *Ask               `json:"ask,omitempty"`
	Review *Review            `json:"review,omitempty"`
	Notes  []Note             `json:"notes,omitempty"`
}

type Ask struct {
	Key     string
	Message string
	Items   []AskQuestion
}

type askWire struct {
	Key       string        `json:"key"`
	Message   string        `json:"message"`
	Questions []string      `json:"questions"`
	Items     []AskQuestion `json:"items,omitempty"`
}

func (a Ask) Questions() []string {
	out := make([]string, len(a.Items))
	for i, it := range a.Items {
		out[i] = it.Flat()
	}
	return out
}

func (a Ask) MarshalJSON() ([]byte, error) {
	return json.Marshal(askWire{Key: a.Key, Message: a.Message, Questions: a.Questions(), Items: a.Items})
}

func (a *Ask) UnmarshalJSON(data []byte) error {
	var w askWire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	*a = Ask{Key: w.Key, Message: w.Message, Items: w.Items}
	if len(a.Items) == 0 {
		for _, q := range w.Questions {
			a.Items = append(a.Items, AskQuestion{Question: q})
		}
	}
	return nil
}

type AskQuestion struct {
	Question string   `json:"question"`
	Why      string   `json:"why,omitempty"`
	Options  []string `json:"options,omitempty"`
}

func (q AskQuestion) Flat() string {
	s := q.Question
	if q.Why != "" {
		s += " — _" + q.Why + "_"
	}
	if len(q.Options) > 0 {
		s += " (options: " + strings.Join(q.Options, " | ") + ")"
	}
	return s
}

type Review struct {
	Key     string `json:"key"`
	Message string `json:"message"`
	Changes bool   `json:"changes"`
}

type Note struct {
	At      time.Time `json:"at"`
	Step    string    `json:"step"`
	Kind    string    `json:"kind"`
	What    string    `json:"what"`
	Content string    `json:"content"`
}

func GateKey(step string, visit int) string { return fmt.Sprintf("%s#%d", step, visit) }

func DecodeRunState(raw json.RawMessage) (RunState, error) {
	var st RunState
	if len(raw) == 0 {
		return st, nil
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return st, fmt.Errorf("run state: %w", err)
	}
	return st, nil
}

func (r *Run) PendingKey() string {
	if !WaitsForPerson(r.WaitingFor) {
		return ""
	}
	st, err := DecodeRunState(r.State)
	if err != nil {
		return ""
	}
	if st.Ask != nil && st.Ask.Key != "" {
		return st.Ask.Key
	}
	return GateKey(r.CurrentStep, st.Visits[r.CurrentStep])
}

func (r *Run) AcceptsChanges() bool {
	if r.WaitingFor != WaitingApproval {
		return false
	}
	st, err := DecodeRunState(r.State)
	return err == nil && st.Review != nil && st.Review.Changes
}

func AppendRunNotes(raw []byte, notes []Note) ([]byte, error) {
	st := map[string]json.RawMessage{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &st); err != nil {
			return nil, fmt.Errorf("run state: %w", err)
		}
	}
	var cur RunState
	if n, ok := st["notes"]; ok {
		if err := json.Unmarshal(n, &cur.Notes); err != nil {
			return nil, fmt.Errorf("run state notes: %w", err)
		}
	}
	b, err := json.Marshal(append(cur.Notes, notes...))
	if err != nil {
		return nil, err
	}
	st["notes"] = b
	return json.Marshal(st)
}
