package engine

import (
	"context"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

const specReviewMessage = "Spec ready — review it, request changes or approve to run the implementation"

const approvalNotesHeading = "**User notes on approval:**"

const originalSep = "\n\n---\n## Original task text\n"

func (s *State) originalText() string {
	original := s.Task.Description
	if s.Spec != "" {
		if i := strings.Index(original, originalSep); i >= 0 {
			original = original[i+len(originalSep):]
		}
	}
	return original
}

func (e *Engine) specReviewGate(step config.Step) bool {
	if e.State.Task.Origin != model.OriginIngest || !e.Bundle.Project.Ingest.ReviewSpecEnabled() {
		return false
	}
	idx := e.Workflow.StepIndex(step.ID)
	if idx < 0 {
		return false
	}
	for _, s := range e.Workflow.Steps[idx+1:] {
		if s.Type == config.StepTypeApproval && e.stepWillRun(s) {
			return false
		}
		if s.Type == config.StepTypeAgent {
			break
		}
	}
	return true
}

func (e *Engine) stepWillRun(s config.Step) bool {
	if s.When == "" {
		return true
	}
	v, err := render(s.ID+".when", s.When, e.data())
	return err == nil && strings.TrimSpace(v) == "true"
}

func (e *Engine) followsSpecUpdate(stepID string) bool {
	idx := e.Workflow.StepIndex(stepID)
	for i := idx - 1; i >= 0; i-- {
		switch e.Workflow.Steps[i].Type {
		case config.StepTypeTaskUpdate:
			return true
		case config.StepTypeAgent:
			return false
		}
	}
	return false
}

func (e *Engine) reviewSpec(ctx context.Context, step config.Step, key string, out map[string]any) (map[string]any, error) {
	d, err := e.waitDecision(ctx, step.ID, key, specReviewMessage, true)
	if err != nil {
		return out, err
	}
	return e.applyDecision(step, d, out, e.Bundle.Project.Ingest.RefineStep, true)
}

func (e *Engine) waitDecision(ctx context.Context, stepID, key, msg string, changes bool) (protocol.Decision, error) {
	e.State.Review = &protocol.Review{Key: key, Message: msg, Changes: changes}
	e.Reporter.Event(stepID, protocol.EventInfo, "waiting for approval: "+msg)
	e.save(model.StatusRunning, stepID, protocol.WaitingApproval, msg)
	d, _, err := e.awaitDecision(ctx, key, 0)
	if err == nil {
		e.State.Review = nil
	}
	return d, err
}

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
		e.State.SpecFeedback, e.State.FeedbackStep = strings.TrimSpace(d.Comment), changesTo
		e.jump = changesTo
		e.Reporter.Event(step.ID, protocol.EventInfo, "changes requested — back to "+changesTo)
		return out, nil
	case d.Changes:
		return out, failf("rejected: this gate does not accept changes: %s", d.Comment)
	default:
		return out, failf("rejected: %s", d.Comment)
	}
}

func (e *Engine) addApprovalNotes(comment string) {
	st := e.State
	comment = strings.TrimSpace(comment)
	if comment == "" || st.Spec == "" {
		return
	}
	original := st.originalText()
	st.Spec += "\n\n" + approvalNotesHeading + "\n" + comment
	st.applySpec(original)
}

func specFeedbackPrompt(prompt, feedback string) string {
	return strings.TrimRight(prompt, "\n") + "\n\n# User feedback on the spec\n" + feedback +
		"\n\nRevise the spec to incorporate this feedback and answer in the same JSON format."
}
