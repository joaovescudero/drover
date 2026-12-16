package server

import "time"

type graceReports[K comparable] struct {
	since    map[K]time.Time
	reported map[K]bool
}

func newGraceReports[K comparable]() graceReports[K] {
	return graceReports[K]{since: map[K]time.Time{}, reported: map[K]bool{}}
}

func (g graceReports[K]) see(k K, now time.Time, grace time.Duration) (first, due bool) {
	at, ok := g.since[k]
	if !ok {
		at = now
		g.since[k] = now
	}
	if !g.reported[k] && now.Sub(at) >= grace {
		g.reported[k] = true
		due = true
	}
	return !ok, due
}

func (g graceReports[K]) keepOnly(seen map[K]bool) {
	for k := range g.since {
		if !seen[k] {
			delete(g.since, k)
			delete(g.reported, k)
		}
	}
}
