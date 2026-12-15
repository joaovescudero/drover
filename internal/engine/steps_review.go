package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

// ReviewState is the approval a run is waiting on: the built-in spec review
// of Inbox runs or an explicit `approval` step.
type ReviewState struct {
	Key     string `json:"key"`
	Message string `json:"message"`
	// Changes reports whether "request changes" is accepted (built-in spec
	// review, or an approval step with `changes_to`).
	Changes bool `json:"changes"`
}

// SpecReviewMessage is shown while an Inbox run waits for the spec review.
const SpecReviewMessage = "Spec pronta — revise, peça ajustes ou aprove para executar a implementação"

// ApprovalNotesHeading introduces the approval comment appended to the spec.
const ApprovalNotesHeading = "**Notas do usuário na aprovação:**"

const originalSep = "\n---\n## Original task text\n"

// originalText recovers the tracker's text from a description that may
// already carry a refined spec in front of it (see ApplySpec).
func (s *State) originalText() string {
	original := s.Task.Description
	if s.Spec != "" {
		if i := strings.Index(original, originalSep); i >= 0 {
			original = original[i+len(originalSep):]
		}
	}
	return original
}

// specReviewGate reports whether a task.update step that saved a spec must
// stop for the user's review: Inbox runs only, unless disabled per project
// or the workflow already has its own approval step right after it (before
// the next agent step), so the run never stops twice.
func (e *Engine) specReviewGate(step config.Step) bool {
	if e.State.Task.Origin != model.OriginIngest || !e.Project.Ingest.ReviewSpecEnabled() {
		return false
	}
	idx := e.Workflow.StepIndex(step.ID)
	if idx < 0 {
		return false
	}
	for _, s := range e.Workflow.Steps[idx+1:] {
		if s.Type == "approval" && e.stepWillRun(s) {
			return false
		}
		if s.Type == "agent" {
			break
		}
	}
	return true
}

// stepWillRun evaluates a step's `when` now (empty = runs). An approval whose
// condition excludes this run (e.g. autopilot-only) must not replace the
// built-in review.
func (e *Engine) stepWillRun(s config.Step) bool {
	if s.When == "" {
		return true
	}
	v, err := render(s.ID+".when", s.When, e.data())
	return err == nil && strings.TrimSpace(v) == "true"
}

// followsSpecUpdate reports whether an approval step reviews the spec: a
// task.update precedes it with no agent step in between. Only those
// approvals add their comment to the spec.
func (e *Engine) followsSpecUpdate(stepID string) bool {
	idx := e.Workflow.StepIndex(stepID)
	for i := idx - 1; i >= 0; i-- {
		switch e.Workflow.Steps[i].Type {
		case "task.update":
			return true
		case "agent":
			return false
		}
	}
	return false
}

// reviewSpec waits for the user's decision on the spec just saved by step.
// "Request changes" goes back to ingest.refine_step.
func (e *Engine) reviewSpec(ctx context.Context, step config.Step, key string, out map[string]any) (map[string]any, error) {
	d, err := e.waitDecision(ctx, step.ID, key, SpecReviewMessage, true)
	if err != nil {
		return out, err
	}
	return e.applyDecision(step, d, out, e.Project.Ingest.RefineStep, true)
}

// waitDecision marks the run as waiting for approval on key and polls the
// control plane until a decision for that key arrives.
func (e *Engine) waitDecision(ctx context.Context, stepID, key, msg string, changes bool) (protocol.Decision, error) {
	e.State.Review = &ReviewState{Key: key, Message: msg, Changes: changes}
	e.Reporter.Event(stepID, "info", "waiting for approval: "+msg)
	e.save(protocol.StatusRunning, stepID, "approval", msg)
	for {
		c, err := e.Reporter.Control(ctx)
		if err == nil {
			if c.Cancelled {
				return protocol.Decision{}, ErrCancelled
			}
			if d, ok := c.Decisions[key]; ok {
				e.State.Review = nil
				return d, nil
			}
		}
		select {
		case <-ctx.Done():
			return protocol.Decision{}, ErrCancelled
		case <-time.After(decisionPoll):
		}
	}
}

// decisionPoll is how often approvals poll the control plane.
var decisionPoll = 5 * time.Second

// applyDecision turns an approval decision into the step result: approve
// (with specNotes, the comment reaches the next agents through the spec), request changes
// (jump to changesTo with the feedback) or reject (step failure).
func (e *Engine) applyDecision(step config.Step, d protocol.Decision, out map[string]any, changesTo string, specNotes bool) (map[string]any, error) {
	if out == nil {
		out = map[string]any{}
	}
	out["approved"], out["comment"], out["changes"] = d.Approved, d.Comment, d.Changes
	switch {
	case d.Approved && !d.Changes:
		if specNotes {
			e.addApprovalNotes(d.Comment)
		}
		return out, nil
	case d.Changes && changesTo != "":
		if e.Workflow.StepIndex(changesTo) < 0 {
			return out, fmt.Errorf("changes requested but step %q does not exist in the workflow", changesTo)
		}
		e.State.SpecFeedback, e.State.FeedbackStep = strings.TrimSpace(d.Comment), changesTo
		e.jump = changesTo
		e.Reporter.Event(step.ID, "info", "changes requested — back to "+changesTo)
		return out, nil
	case d.Changes:
		return out, failf("rejected: este gate não aceita ajustes: %s", d.Comment)
	default:
		return out, failf("rejected: %s", d.Comment)
	}
}

// addApprovalNotes appends the approval comment to the refined spec, so the
// agents that follow see it in Task.Description.
func (e *Engine) addApprovalNotes(comment string) {
	st := e.State
	comment = strings.TrimSpace(comment)
	if comment == "" || st.Spec == "" {
		return
	}
	original := st.originalText()
	st.Spec += "\n\n" + ApprovalNotesHeading + "\n" + comment
	st.ApplySpec(original)
}

// specFeedbackPrompt appends the pending "request changes" feedback to the
// prompt of the step it was sent to.
func specFeedbackPrompt(prompt, feedback string) string {
	return strings.TrimRight(prompt, "\n") + "\n\n# Feedback do usuário sobre a spec\n" + feedback +
		"\n\nRevise a spec incorporando esse feedback e responda no mesmo formato JSON."
}
