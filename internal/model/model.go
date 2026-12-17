package model

import (
	"fmt"
	"slices"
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

const InternalKeyPrefix = "IN-"

func (t Task) IsInternal() bool { return t.Internal || strings.HasPrefix(t.Key, InternalKeyPrefix) }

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
	State     string `json:"state"`
	HeadSHA   string `json:"head_sha"`
	Draft     bool   `json:"draft"`
	Merged    bool   `json:"merged"`
	Conflicts bool   `json:"conflicts,omitempty"`
	Body      string `json:"-"`
}

const (
	PROpen   = "open"
	PRClosed = "closed"
	PRMerged = "merged"
)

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

const (
	CheckInProgress = "in_progress"
	CheckCompleted  = "completed"

	ConclusionSuccess   = "success"
	ConclusionNeutral   = "neutral"
	ConclusionSkipped   = "skipped"
	ConclusionFailure   = "failure"
	ConclusionCancelled = "cancelled"
	ConclusionStale     = "stale"
)

func (c Check) Passed() bool {
	if c.Status != CheckCompleted {
		return false
	}
	switch c.Conclusion {
	case ConclusionSuccess, ConclusionNeutral, ConclusionSkipped:
		return true
	}
	return false
}

func (c Check) Failed() bool {
	return c.Status == CheckCompleted && !c.Passed() && c.Conclusion != "" && c.Conclusion != ConclusionStale
}

type Review struct {
	ID          string    `json:"id"`
	Author      string    `json:"author"`
	State       string    `json:"state"`
	Body        string    `json:"body"`
	SubmittedAt time.Time `json:"submitted_at"`
}

const (
	ReviewApproved         = "APPROVED"
	ReviewChangesRequested = "CHANGES_REQUESTED"
)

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
	Status           string    `json:"status"`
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

const (
	UsageAllowed        = "allowed"
	UsageAllowedWarning = "allowed_warning"
	UsageRejected       = "rejected"
)

const (
	WindowFiveHour = "five_hour"
	WindowSevenDay = "seven_day"
)

const FiveHourWindow = 5 * time.Hour

func IsSevenDay(window string) bool {
	return window == WindowSevenDay || strings.HasPrefix(window, WindowSevenDay+"_")
}

func MergeUsage(prev, next *Usage) *Usage {
	if prev == nil || next == nil {
		return next
	}
	now := next.At
	out := *next
	c5 := carryWindow(&out.FiveHourPct, &out.FiveHourHasPct, &out.FiveHourResetsAt, &out.FiveHourStatus,
		prev.FiveHourPct, prev.FiveHourHasPct, prev.FiveHourResetsAt, prev.FiveHourStatus, now)
	c7 := carryWindow(&out.SevenDayPct, &out.SevenDayHasPct, &out.SevenDayResetsAt, &out.SevenDayStatus,
		prev.SevenDayPct, prev.SevenDayHasPct, prev.SevenDayResetsAt, prev.SevenDayStatus, now)
	changed := c5 || c7
	if !changed {
		return next
	}
	return &out
}

func carryWindow(pct *float64, has *bool, resets *time.Time, status *string,
	prevPct float64, prevHas bool, prevResets time.Time, prevStatus string, now time.Time) bool {
	if *has || !prevHas || !prevResets.After(now) {
		return false
	}
	*pct, *has = prevPct, true
	if resets.IsZero() {
		*resets = prevResets
	}
	if *status == "" {
		*status = prevStatus
	}
	return true
}

func FoldUsage(readings []*Usage) *Usage {
	all := slices.DeleteFunc(slices.Clone(readings), func(u *Usage) bool { return u == nil })
	slices.SortStableFunc(all, func(a, b *Usage) int { return a.At.Compare(b.At) })
	var acc *Usage
	for _, u := range all {
		acc = MergeUsage(acc, u)
	}
	return acc
}

func (u *Usage) Fresh(now time.Time) bool {
	return u != nil && now.Sub(u.At) < FiveHourWindow
}

func (u *Usage) Rejected() bool {
	return u != nil && (u.Status == UsageRejected || u.FiveHourStatus == UsageRejected || u.SevenDayStatus == UsageRejected)
}

func (u *Usage) FiveHourOpen(now time.Time) bool {
	return u.Fresh(now) && u.FiveHourResetsAt.After(now)
}
