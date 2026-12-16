package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/knowledge"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/textutil"
	"github.com/joaovescudero/drover/internal/tracker"
)

// stepAsk asks the user questions and waits for answers from the
// dashboard/CLI. Questions come from `questions` (list) and/or
// `questions_from` (a previous step whose output has a `questions` list).
//
//	with:
//	  questions_from: refine
//	  questions: ["..."]
//	  message: "Task needs clarification"
//	  post_to_tracker: true    also comment the questions on the task
//	  timeout: 72h             give up (fails the step) — default: wait forever
//
// Output: answered, proceed (user chose to continue with assumptions),
// answers[], answers_md, comment.
func (e *Engine) stepAsk(ctx context.Context, step config.Step, w *params) (map[string]any, error) {
	postToTracker, timeout := bl(w, "post_to_tracker", false), dur(w, "timeout", 0)
	if w.err != nil {
		return nil, w.err
	}
	var items []protocol.AskQuestion
	if from := str(w, "questions_from", ""); from != "" {
		items = append(items, questionItems(e.State.Steps[from]["questions"])...)
	}
	items = append(items, questionItems(w.m["questions"])...)
	ask := &protocol.Ask{Items: items}
	questions := ask.Questions()
	if len(questions) == 0 {
		return map[string]any{"answered": false, "count": 0}, nil
	}
	key := protocol.GateKey(step.ID, e.State.Visits[step.ID])
	msg := str(w, "message", "The task needs clarification before work starts")
	ask.Key, ask.Message = key, msg
	e.State.Ask = ask
	defer func() { e.State.Ask = nil }()

	var b strings.Builder
	for i, q := range questions {
		fmt.Fprintf(&b, "%d. %s\n", i+1, q)
	}
	e.Reporter.Event(step.ID, protocol.EventInfo, "waiting for answers:\n"+b.String())
	if postToTracker && !e.State.Posted[key] {
		body := fmt.Sprintf("🤖 **Before starting, I need some clarification:**\n\n%s\nAnswer in the drover dashboard (run %s).", questionsMarkdown(items), e.RunID)
		if err := e.Tracker.Comment(ctx, e.State.Task.Key, body); err != nil {
			e.Reporter.Event(step.ID, protocol.EventWarn, "could not post questions to tracker: "+err.Error())
		} else {
			if e.State.Posted == nil {
				e.State.Posted = map[string]bool{}
			}
			e.State.Posted[key] = true
		}
	}
	e.save(model.StatusRunning, step.ID, protocol.WaitingInput, msg)
	d, ok, err := e.awaitDecision(ctx, key, timeout)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, failf("no answer after %s", timeout)
	}
	if !d.Approved {
		return map[string]any{"answered": false, "comment": d.Comment}, failf("task rejected during refinement: %s", d.Comment)
	}
	var md strings.Builder
	answered := false
	for i, q := range questions {
		a := ""
		if i < len(d.Answers) {
			a = strings.TrimSpace(d.Answers[i])
		}
		if a != "" {
			answered = true
		} else {
			a = "(no answer — use your best judgment and state the assumption)"
		}
		fmt.Fprintf(&md, "**Q%d. %s**\n%s\n\n", i+1, q, a)
	}
	if d.Comment != "" {
		fmt.Fprintf(&md, "**Additional notes from the user:**\n%s\n", d.Comment)
	}
	return map[string]any{"answered": answered, "proceed": !answered, "answers": d.Answers,
		"answers_md": md.String(), "comment": d.Comment, "count": len(questions)}, nil
}

func questionItems(v any) []protocol.AskQuestion {
	var out []protocol.AskQuestion
	switch x := v.(type) {
	case []any:
		for _, q := range x {
			switch qq := q.(type) {
			case string:
				out = append(out, protocol.AskQuestion{Question: qq})
			case map[string]any:
				it := protocol.AskQuestion{Question: fmt.Sprint(qq["question"])}
				if why, ok := qq["why"].(string); ok {
					it.Why = why
				}
				if opts, ok := qq["options"].([]any); ok {
					for _, o := range opts {
						it.Options = append(it.Options, fmt.Sprint(o))
					}
				}
				out = append(out, it)
			}
		}
	case []string:
		for _, q := range x {
			out = append(out, protocol.AskQuestion{Question: q})
		}
	case string:
		if strings.TrimSpace(x) != "" {
			out = []protocol.AskQuestion{{Question: x}}
		}
	}
	return out
}

func questionsMarkdown(items []protocol.AskQuestion) string {
	var b strings.Builder
	for i, q := range items {
		num := fmt.Sprintf("%d. ", i+1)
		pad := strings.Repeat(" ", len(num))
		question := textutil.OneLine(q.Question)
		if !strings.Contains(question, "**") {
			question = "**" + question + "**"
		}
		b.WriteString(num + question)
		if why := textutil.OneLine(q.Why); why != "" {
			b.WriteString("\\\n" + pad + "_" + why + "_")
		}
		b.WriteString("\n")
		for _, o := range q.Options {
			b.WriteString(pad + "- " + textutil.OneLine(o) + "\n")
		}
	}
	return b.String()
}

func (e *Engine) stepTaskUpdate(ctx context.Context, step config.Step, w *params) (map[string]any, error) {
	st := e.State
	desc := strings.TrimSpace(str(w, "description", ""))
	title := strings.TrimSpace(str(w, "title", ""))
	sync := oneOf(w, "sync", "comment", "description", "none")
	if w.err != nil {
		return nil, w.err
	}
	gate := desc != "" && e.specReviewGate(step)
	key := protocol.GateKey(step.ID, st.Visits[step.ID])
	if gate && e.resumed && st.Review != nil && st.Review.Key == key {
		return e.reviewSpec(ctx, step, key, map[string]any{"title": st.Task.Title, "spec": st.Spec, "synced": sync})
	}
	original := st.originalText()
	if desc != "" {
		st.Spec = desc
		st.applySpec(original)
	}
	if title != "" {
		st.Task.Title = title
	}
	var err error
	switch sync {
	case "none":
	case "comment":
		if desc != "" {
			err = e.Tracker.Comment(ctx, st.Task.Key, "🤖 **Refined specification**\n\n"+desc)
		}
		if err == nil && title != "" {
			err = e.Tracker.Update(ctx, st.Task.Key, model.TaskUpdate{Title: &title})
		}
	case "description":
		u := model.TaskUpdate{}
		if desc != "" {
			full := tracker.SpecDescription(e.Bundle.Project.Tracker, desc, original)
			u.Description = &full
		}
		if title != "" {
			u.Title = &title
		}
		err = e.Tracker.Update(ctx, st.Task.Key, u)
	}
	if err != nil {
		return nil, err
	}
	out := map[string]any{"title": st.Task.Title, "spec": st.Spec, "synced": sync}
	if gate {
		return e.reviewSpec(ctx, step, key, out)
	}
	return out, nil
}

// stepConfluence searches Confluence for pages related to the task.
//
//	with:
//	  query: "{{.Task.Title}}"   text search (default: task title)
//	  cql: "..."                 raw CQL instead of query
//	  limit: 5
//	  max_chars: 4000            per page body
//
// Output: count, results[], md (ready to paste into a prompt).
func (e *Engine) stepConfluence(ctx context.Context, step config.Step, w *params) (map[string]any, error) {
	c, err := knowledge.NewConfluence(e.Bundle.Project.Knowledge.Confluence, e.Secrets)
	if err != nil {
		return nil, err
	}
	cql := str(w, "cql", "")
	if cql == "" {
		cql = c.BuildCQL(str(w, "query", e.State.Task.Title))
	}
	limit, maxChars := num(w, "limit", 0), num(w, "max_chars", 0)
	if w.err != nil {
		return nil, w.err
	}
	docs, err := c.Search(ctx, cql, limit, maxChars)
	if err != nil {
		return nil, err
	}
	e.Reporter.Event(step.ID, protocol.EventInfo, fmt.Sprintf("confluence: %d page(s) for %s", len(docs), cql))
	return map[string]any{"count": len(docs), "results": docs, "md": knowledge.Markdown(docs)}, nil
}
