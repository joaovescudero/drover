package model

import (
	"fmt"
	"strings"
	"time"
)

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
	Internal    bool     `json:"internal,omitempty"`
	Origin      string   `json:"origin,omitempty"`
}

const OriginIngest = "ingest"

const OriginErrorReport = "error_report"

const OriginAutopilot = "autopilot"

type Child struct {
	Task      Task      `json:"task"`
	Closed    bool      `json:"closed"`
	BlockedBy []Blocker `json:"blocked_by,omitempty"`
}

type Blocker struct {
	Key    string `json:"key"`
	Closed bool   `json:"closed"`
}

type PullRequest struct {
	ID        string `json:"id"`
	Number    int    `json:"number"`
	URL       string `json:"url"`
	Title     string `json:"title"`
	Branch    string `json:"branch"`
	Base      string `json:"base"`
	State     string `json:"state"` // open | closed | merged
	HeadSHA   string `json:"head_sha"`
	Draft     bool   `json:"draft"`
	Merged    bool   `json:"merged"`
	Conflicts bool   `json:"conflicts,omitempty"`
	Body      string `json:"-"`
}

type PROptions struct {
	Title  string
	Body   string
	Branch string
	Base   string
	Draft  bool
}

const (
	CheckPending = "pending"
	CheckSuccess = "success"
	CheckFailure = "failure"
	CheckNone    = "none"
)

type CheckStatus struct {
	State  string  `json:"state"`
	Checks []Check `json:"checks"`
}

type Check struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	URL        string `json:"url"`
	Summary    string `json:"summary,omitempty"`
}

type Review struct {
	ID          string    `json:"id"`
	Author      string    `json:"author"`
	State       string    `json:"state"`
	Body        string    `json:"body"`
	SubmittedAt time.Time `json:"submitted_at"`
}

const (
	CommentInline = "inline"
	CommentReview = "review"
	CommentIssue  = "issue"
)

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

type TaskDraft struct {
	Title       string            `json:"title"`
	Description string            `json:"description"`
	Labels      []string          `json:"labels,omitempty"`
	Attachments []LocalAttachment `json:"attachments,omitempty"`
	WorkDir     string            `json:"-"`
	Warn        func(msg string)  `json:"-"`
}

type LocalAttachment struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Path string `json:"path"`
	Mime string `json:"mime"`
}

func (d TaskDraft) Warnf(format string, a ...any) {
	if d.Warn != nil {
		d.Warn(fmt.Sprintf(format, a...))
	}
}

type TaskUpdate struct {
	Title       *string `json:"title,omitempty"`
	Description *string `json:"description,omitempty"`
}

type Usage struct {
	Window           string    `json:"window"`
	Pct              float64   `json:"pct"`
	HasPct           bool      `json:"has_pct"`
	ResetsAt         time.Time `json:"resets_at"`
	Status           string    `json:"status"` // allowed | allowed_warning | rejected
	At               time.Time `json:"at"`
	FiveHourResetsAt time.Time `json:"five_hour_resets_at,omitzero"`
	FiveHourStatus   string    `json:"five_hour_status,omitempty"`
	FiveHourPct      float64   `json:"five_hour_pct,omitzero"`
	FiveHourHasPct   bool      `json:"five_hour_has_pct,omitempty"`
	SevenDayPct      float64   `json:"seven_day_pct,omitzero"`
	SevenDayHasPct   bool      `json:"seven_day_has_pct,omitempty"`
	SevenDayResetsAt time.Time `json:"seven_day_resets_at,omitzero"`
	SevenDayStatus   string    `json:"seven_day_status,omitempty"`
}

func IsSevenDay(window string) bool {
	return window == "seven_day" || strings.HasPrefix(window, "seven_day_")
}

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

func (u *Usage) FiveHourOpen(now time.Time) bool {
	return u != nil && now.Sub(u.At) < 5*time.Hour && u.FiveHourResetsAt.After(now)
}
