package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/knowledge"
	"github.com/joaovescudero/drover/internal/model"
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
func (e *Engine) stepAsk(ctx context.Context, step config.Step, w map[string]any) (map[string]any, error) {
	var items []AskQuestion
	if from := str(w, "questions_from", ""); from != "" {
		items = append(items, questionItems(e.State.Steps[from]["questions"])...)
	}
	items = append(items, questionItems(w["questions"])...)
	questions := make([]string, len(items))
	for i, it := range items {
		questions[i] = it.flat()
	}
	if len(questions) == 0 {
		return map[string]any{"answered": false, "count": 0}, nil
	}
	key := fmt.Sprintf("%s#%d", step.ID, e.State.Visits[step.ID])
	msg := str(w, "message", "The task needs clarification before work starts")
	e.State.Ask = &AskState{Key: key, Message: msg, Questions: questions, Items: items}
	defer func() { e.State.Ask = nil }()

	var b strings.Builder
	for i, q := range questions {
		fmt.Fprintf(&b, "%d. %s\n", i+1, q)
	}
	e.Reporter.Event(step.ID, "info", "waiting for answers:\n"+b.String())
	if bl(w, "post_to_tracker", false) && !e.State.Posted[key] {
		body := fmt.Sprintf("🤖 **Before starting, I need some clarification:**\n\n%s\nAnswer in the drover dashboard (run %s).", questionsMarkdown(items), e.RunID)
		if err := e.Tracker.Comment(ctx, e.State.Task.Key, body); err != nil {
			e.Reporter.Event(step.ID, "warn", "could not post questions to tracker: "+err.Error())
		} else {
			if e.State.Posted == nil {
				e.State.Posted = map[string]bool{}
			}
			e.State.Posted[key] = true
		}
	}
	e.save("running", step.ID, "input", msg)
	timeout := dur(w, "timeout", 0)
	start := time.Now()
	for {
		c, err := e.Reporter.Control(ctx)
		if err == nil {
			if c.Cancelled {
				return nil, ErrCancelled
			}
			if d, ok := c.Decisions[key]; ok {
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
		}
		if timeout > 0 && time.Since(start) > timeout {
			return nil, failf("no answer after %s", timeout)
		}
		select {
		case <-ctx.Done():
			return nil, ErrCancelled
		case <-time.After(5 * time.Second):
		}
	}
}

// questionItems extracts structured questions from a string, a list of
// strings and/or {question, why, options} objects.
func questionItems(v any) []AskQuestion {
	var out []AskQuestion
	switch x := v.(type) {
	case []any:
		for _, q := range x {
			switch qq := q.(type) {
			case string:
				out = append(out, AskQuestion{Question: qq})
			case map[string]any:
				it := AskQuestion{Question: fmt.Sprint(qq["question"])}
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
			out = append(out, AskQuestion{Question: q})
		}
	case string:
		if strings.TrimSpace(x) != "" {
			out = []AskQuestion{{Question: x}}
		}
	}
	return out
}

// flat renders the question as a single markdown line (CLI, answers_md, log):
// "<question> — _<why>_ (options: A | B)".
func (q AskQuestion) flat() string {
	s := q.Question
	if q.Why != "" {
		s += " — _" + q.Why + "_"
	}
	if len(q.Options) > 0 {
		s += " (options: " + strings.Join(q.Options, " | ") + ")"
	}
	return s
}

// questionsMarkdown renders the questions as a numbered markdown list with
// the why and the options as nested items (tracker comment).
func questionsMarkdown(items []AskQuestion) string {
	var b strings.Builder
	for i, q := range items {
		num := fmt.Sprintf("%d. ", i+1)
		pad := strings.Repeat(" ", len(num)) // nested content aligns with the item text
		question := oneLine(q.Question)
		if !strings.Contains(question, "**") { // nested ** would break the bold
			question = "**" + question + "**"
		}
		b.WriteString(num + question)
		if why := oneLine(q.Why); why != "" {
			b.WriteString("\\\n" + pad + "_" + why + "_") // backslash = hard line break
		}
		b.WriteString("\n")
		for _, o := range q.Options {
			b.WriteString(pad + "- " + oneLine(o) + "\n")
		}
	}
	return b.String()
}

// oneLine collapses whitespace (including newlines) so the text stays inside
// its markdown list item.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// stepTaskUpdate stores a refined spec on the run and syncs it to the tracker.
//
//	with:
//	  title: "..."              optional new title
//	  description: "..."        refined spec (markdown)
//	  sync: comment             comment | description | none
func (e *Engine) stepTaskUpdate(ctx context.Context, step config.Step, w map[string]any) (map[string]any, error) {
	st := e.State
	desc := strings.TrimSpace(str(w, "description", ""))
	title := strings.TrimSpace(str(w, "title", ""))
	sync := str(w, "sync", "comment")
	// Inbox runs stop here for the user's review of the spec (#63).
	gate := desc != "" && e.specReviewGate(step)
	key := fmt.Sprintf("%s#%d", step.ID, st.Visits[step.ID])
	if gate && e.resumed && st.Review != nil && st.Review.Key == key {
		// resumed while waiting for the review: the spec is already saved and synced
		return e.reviewSpec(ctx, step, key, map[string]any{"title": st.Task.Title, "spec": st.Spec, "synced": sync})
	}
	original := st.originalText() // description may already contain a previous spec
	if desc != "" {
		st.Spec = desc
		st.ApplySpec(original)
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
			full := desc + "\n\n---\n<details><summary>Original description</summary>\n\n" + original + "\n</details>"
			if e.Project.Tracker.Type == "jira" {
				full = desc + "\n\n---\nOriginal description:\n\n" + original
			}
			u.Description = &full
		}
		if title != "" {
			u.Title = &title
		}
		err = e.Tracker.Update(ctx, st.Task.Key, u)
	default:
		return nil, fmt.Errorf("task.update: sync must be comment, description or none")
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
func (e *Engine) stepConfluence(ctx context.Context, step config.Step, w map[string]any) (map[string]any, error) {
	c, err := knowledge.NewConfluence(e.Project.Knowledge.Confluence, e.Secrets)
	if err != nil {
		return nil, err
	}
	cql := str(w, "cql", "")
	if cql == "" {
		cql = c.BuildCQL(str(w, "query", e.State.Task.Title))
	}
	limit := int(toFloat(w["limit"]))
	maxChars := int(toFloat(w["max_chars"]))
	if maxChars == 0 {
		maxChars = 4000
	}
	docs, err := c.Search(ctx, cql, limit, maxChars)
	if err != nil {
		return nil, err
	}
	e.Reporter.Event(step.ID, "info", fmt.Sprintf("confluence: %d page(s) for %s", len(docs), cql))
	return map[string]any{"count": len(docs), "results": docs, "md": knowledge.Markdown(docs)}, nil
}
