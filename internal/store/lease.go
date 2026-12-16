package store

import "time"

const (
	RunLease    = 2 * time.Minute
	RunSticky   = 15 * time.Minute
	CycleLease  = 2 * time.Minute
	closeLease  = 5 * time.Minute
	ingestLease = 5 * time.Minute
)
