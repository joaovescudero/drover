package agent

import (
	"errors"
	"regexp"
	"strings"
	"time"
)

// QuotaError is returned when the agent stopped because the subscription
// quota (Claude's 5-hour / 7-day windows) is exhausted. It is not a bug of
// the work nor of drover: the step can be retried once the window
// resets.
type QuotaError struct {
	Window   string    // five_hour, seven_day... ("" when unknown)
	ResetsAt time.Time // zero when the CLI did not report it
	Message  string    // CLI message, already redacted
}

func (e *QuotaError) Error() string {
	var b strings.Builder
	b.WriteString("claude quota exhausted")
	if e.Window != "" {
		b.WriteString(" (" + e.Window + ")")
	}
	if !e.ResetsAt.IsZero() {
		b.WriteString(", resets " + e.ResetsAt.UTC().Format(time.RFC3339))
	}
	if e.Message != "" {
		b.WriteString(": " + e.Message)
	}
	return b.String()
}

// IsQuota reports whether err (or anything it wraps) is a QuotaError.
func IsQuota(err error) bool {
	var qe *QuotaError
	return errors.As(err, &qe)
}

// AsQuota returns the QuotaError wrapped in err, if any.
func AsQuota(err error) (*QuotaError, bool) {
	var qe *QuotaError
	ok := errors.As(err, &qe)
	return qe, ok
}

// quotaText matches the CLI's "limit reached" messages, e.g. "You've hit
// your 5-hour limit · resets 1:50pm", "Claude usage limit reached".
var quotaText = regexp.MustCompile(`(?i)hit your .*limit|usage limit|limit reached`)

// quotaFailure decides whether a failed claude call (non-zero exit or an
// error result) was caused by an exhausted quota: a rejected
// rate_limit_event, or a known limit message in the error texts. It returns
// nil otherwise.
func quotaFailure(u *Usage, texts ...string) *QuotaError {
	msg := ""
	for _, t := range texts {
		if t = strings.TrimSpace(t); t != "" && quotaText.MatchString(t) {
			msg = t
			break
		}
	}
	rejected := u != nil && u.Status == "rejected"
	if !rejected && msg == "" {
		return nil
	}
	if msg == "" {
		msg = firstNonEmpty(trimAll(texts)...)
	}
	qe := &QuotaError{Message: truncate(msg, 500)}
	if u != nil {
		qe.Window, qe.ResetsAt = u.Window, u.ResetsAt
	}
	return qe
}

func trimAll(v []string) []string {
	out := make([]string, len(v))
	for i, s := range v {
		out[i] = strings.TrimSpace(s)
	}
	return out
}
