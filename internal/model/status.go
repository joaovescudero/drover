package model

import "slices"

const (
	StatusPending   = "pending"
	StatusQueued    = "queued"
	StatusRunning   = "running"
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
	StatusCancelled = "cancelled"
)

var ActiveStatuses = []string{StatusPending, StatusQueued, StatusRunning}

var TerminalStatuses = []string{StatusSucceeded, StatusFailed, StatusCancelled}

func Active(s string) bool { return slices.Contains(ActiveStatuses, s) }

func Terminal(s string) bool { return slices.Contains(TerminalStatuses, s) }

func WorkerReportable(s string) bool {
	return s == StatusRunning || Terminal(s)
}
