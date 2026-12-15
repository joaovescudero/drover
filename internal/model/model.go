// Package model holds provider-agnostic types shared by trackers, VCS
// providers, the workflow engine and the control plane.
package model

import (
	"fmt"
	"strings"
	"time"
)

// Task is a unit of work coming from an issue tracker (Jira, GitHub Issues...).
type Task struct {
	Key         string   `json:"key"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	URL         string   `json:"url"`
	Status      string   `json:"status"`
	Type        string   `json:"type,omitempty"`
	Labels      []string `json:"labels,omitempty"`
	Components  []string `json:"components,omitempty"`
	Assignee    string   `json:"assignee,omitempty"`
	Priority    string   `json:"priority,omitempty"`
	// Internal marks a task that exists only inside drover (ingest with
	// external task creation disabled); it is never synced with a tracker.
	Internal bool `json:"internal,omitempty"`
	// Origin records how the task entered drover ("ingest" for the
	// Inbox). It is not a tracker field: it survives task refreshes.
	Origin string `json:"origin,omitempty"`
}

// OriginIngest marks tasks created from an Inbox briefing.
const OriginIngest = "ingest"

// OriginErrorReport marks tasks drover opened about its own failures
// (server.yaml error_reports). They skip Inbox approval gates.
const OriginErrorReport = "error_report"

// OriginAutopilot marks tasks created by the autopilot loop. They follow
// intake.auto_start and skip Inbox approval gates (gate them explicitly
// with `eq .Task.Origin "autopilot"` if wanted).
const OriginAutopilot = "autopilot"

// Child is a sub-task of a parent task as the tracker relates them (GitHub
// sub-issues, Jira child issues), with the tasks that block it ("blocked by").
type Child struct {
	Task      Task      `json:"task"`
	Closed    bool      `json:"closed"` // done in the tracker
	BlockedBy []Blocker `json:"blocked_by,omitempty"`
}

// Blocker is a task that must be done before another one starts.
type Blocker struct {
	Key    string `json:"key"`
	Closed bool   `json:"closed"`
}

// PullRequest is a PR (GitHub) or pull request / merge request (Bitbucket).
type PullRequest struct {
	ID      string `json:"id"` // provider-native identifier (number as string)
	Number  int    `json:"number"`
	URL     string `json:"url"`
	Title   string `json:"title"`
	Branch  string `json:"branch"`
	Base    string `json:"base"`
	State   string `json:"state"` // open | closed | merged
	HeadSHA string `json:"head_sha"`
	Draft   bool   `json:"draft"`
	Merged  bool   `json:"merged"`
	// Conflicts: the provider reports merge conflicts with the base. Hosts
	// do not run pull-request CI on such a PR, so checks never show up.
	Conflicts bool `json:"conflicts,omitempty"`
	// Body is the PR description as the host has it now. Kept out of the
	// persisted run state (it can be large and goes stale): an agent step
	// whose prompt uses {{.PR.Body}} re-reads the PR before rendering.
	Body string `json:"-"`
}

// PROptions are the inputs for opening a pull request.
type PROptions struct {
	Title  string
	Body   string
	Branch string
	Base   string
	Draft  bool
}

// Check states.
const (
	CheckPending = "pending"
	CheckSuccess = "success"
	CheckFailure = "failure"
	CheckNone    = "none" // repository has no checks configured
)

// CheckStatus is the aggregated CI state of a PR head commit.
type CheckStatus struct {
	State  string  `json:"state"`
	Checks []Check `json:"checks"`
}

// Check is a single CI check run or commit status.
type Check struct {
	Name       string `json:"name"`
	Status     string `json:"status"`     // queued | in_progress | completed
	Conclusion string `json:"conclusion"` // success | failure | neutral | cancelled | skipped | timed_out | action_required
	URL        string `json:"url"`
	Summary    string `json:"summary,omitempty"` // output summary / log tail when available
}

// Review is a top-level PR review.
type Review struct {
	ID          string    `json:"id"`
	Author      string    `json:"author"`
	State       string    `json:"state"` // APPROVED | CHANGES_REQUESTED | COMMENTED | DISMISSED
	Body        string    `json:"body"`
	SubmittedAt time.Time `json:"submitted_at"`
}

// Comment kinds.
const (
	CommentInline = "inline" // attached to a file/line
	CommentReview = "review" // review summary body
	CommentIssue  = "issue"  // general conversation comment
)

// Comment is any feedback left on a PR.
type Comment struct {
	ID        string    `json:"id"`
	ThreadID  string    `json:"thread_id,omitempty"`
	Kind      string    `json:"kind"`
	Author    string    `json:"author"`
	Body      string    `json:"body"`
	Path      string    `json:"path,omitempty"`
	Line      int       `json:"line,omitempty"`
	URL       string    `json:"url,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	Resolved  bool      `json:"resolved"`
	Outdated  bool      `json:"outdated"`
}

// TaskDraft is a new task to create in a tracker (ingest).
type TaskDraft struct {
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Labels      []string `json:"labels,omitempty"`
	// Attachments are images referenced in Description (`attachment:<id>`),
	// already downloaded to local files, to upload with the new task.
	Attachments []LocalAttachment `json:"attachments,omitempty"`
	// WorkDir is a private scratch dir for the upload (body file, gh HOME);
	// a temporary dir is used when empty.
	WorkDir string `json:"-"`
	// Warn receives non-fatal problems (e.g. an image that failed to upload).
	Warn func(msg string) `json:"-"`
}

// LocalAttachment is an attachment materialized on the worker host.
type LocalAttachment struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Path string `json:"path"`
	Mime string `json:"mime"`
}

// Warnf reports a non-fatal problem through d.Warn, if set.
func (d TaskDraft) Warnf(format string, a ...any) {
	if d.Warn != nil {
		d.Warn(fmt.Sprintf(format, a...))
	}
}

// TaskUpdate changes fields of an existing task; nil fields are untouched.
type TaskUpdate struct {
	Title       *string `json:"title,omitempty"`
	Description *string `json:"description,omitempty"`
}

// Usage is a reading of an AI provider's subscription quota. Pct is the
// highest utilization across the reported windows (5h / 7d), 0-100. When the
// provider omits utilization HasPct is false and only Status is known.
type Usage struct {
	Window   string    `json:"window"`
	Pct      float64   `json:"pct"`
	HasPct   bool      `json:"has_pct"`
	ResetsAt time.Time `json:"resets_at"`
	Status   string    `json:"status"` // allowed | allowed_warning | rejected
	At       time.Time `json:"at"`
	// FiveHourResetsAt / FiveHourStatus are the 5h window's own reading (kept
	// even when another window has more use): when it resets, and its status.
	// Zero when the provider did not report it.
	FiveHourResetsAt time.Time `json:"five_hour_resets_at,omitzero"`
	FiveHourStatus   string    `json:"five_hour_status,omitempty"`
	// FiveHourPct is the 5h window's own utilization (0-100), valid when
	// FiveHourHasPct.
	FiveHourPct    float64 `json:"five_hour_pct,omitzero"`
	FiveHourHasPct bool    `json:"five_hour_has_pct,omitempty"`
	// SevenDay* are the 7-day window's reading: the highest of seven_day and
	// its per-model variants (seven_day_opus, seven_day_sonnet...), with the
	// reset and status of that window.
	SevenDayPct      float64   `json:"seven_day_pct,omitzero"`
	SevenDayHasPct   bool      `json:"seven_day_has_pct,omitempty"`
	SevenDayResetsAt time.Time `json:"seven_day_resets_at,omitzero"`
	SevenDayStatus   string    `json:"seven_day_status,omitempty"`
}

// IsSevenDay reports whether a window name is the 7-day window or one of
// its per-model variants.
func IsSevenDay(window string) bool {
	return window == "seven_day" || strings.HasPrefix(window, "seven_day_")
}

// MergeUsage combines a new reading with the previous one: a window the new
// reading does not carry is kept from prev while prev's reading of it is
// still valid (its reset is in the future). The top-level fields (Pct,
// Window, ResetsAt, Status) stay the new reading's. It returns next
// unchanged when there is nothing to keep; it never modifies its arguments.
func MergeUsage(prev, next *Usage, now time.Time) *Usage {
	if prev == nil || next == nil {
		return next
	}
	out := *next
	changed := false
	if !out.FiveHourHasPct && prev.FiveHourHasPct && prev.FiveHourResetsAt.After(now) {
		out.FiveHourPct, out.FiveHourHasPct = prev.FiveHourPct, true
		if out.FiveHourResetsAt.IsZero() {
			out.FiveHourResetsAt = prev.FiveHourResetsAt
		}
		if out.FiveHourStatus == "" {
			out.FiveHourStatus = prev.FiveHourStatus
		}
		changed = true
	}
	if !out.SevenDayHasPct && prev.SevenDayHasPct && prev.SevenDayResetsAt.After(now) {
		out.SevenDayPct, out.SevenDayHasPct = prev.SevenDayPct, true
		out.SevenDayResetsAt, out.SevenDayStatus = prev.SevenDayResetsAt, prev.SevenDayStatus
		changed = true
	}
	if !changed {
		return next
	}
	return &out
}

// FiveHourOpen reports whether the reading shows the 5h window still open
// at now. A reading older than 5h says nothing about the current window.
func (u *Usage) FiveHourOpen(now time.Time) bool {
	return u != nil && now.Sub(u.At) < 5*time.Hour && u.FiveHourResetsAt.After(now)
}
