package worker

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/joaovescudero/drover/internal/client"
)

type keySet struct {
	mu sync.Mutex
	m  map[string]bool
}

func (s *keySet) add(k string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m[k] {
		return false
	}
	if s.m == nil {
		s.m = map[string]bool{}
	}
	s.m[k] = true
	return true
}

func (s *keySet) remove(k string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, k)
}

func (s *keySet) has(k string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[k]
}

func (s *keySet) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}

func (s *keySet) keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := slices.AppendSeq(make([]string, 0, len(s.m)), maps.Keys(s.m))
	slices.Sort(out)
	return out
}

type leasedJobs struct {
	name   string
	path   string
	passes keySet
	held   keySet
}

func (w *Worker) startPass(ctx context.Context, j *leasedJobs, key string, pass func(context.Context)) {
	if w.draining() || !j.passes.add(key) {
		return
	}
	go func() {
		defer j.passes.remove(key)
		pass(ctx)
	}()
}

func (w *Worker) claim(ctx context.Context, j *leasedJobs, project string, out any) bool {
	method, path := "GET", j.path
	if project != "" {
		method, path = "POST", j.path+client.Pathf("/%s/claim", project)
	}
	got, err := w.api.Do(ctx, method, path, nil, out)
	if err != nil {
		w.log.Warn(j.name+" claim failed", "project", project, "err", err)
		if ctx.Err() == nil {
			w.errs.failErr(j.name+"_claim", project, j.name+" claim failed: ", err)
		}
		return false
	}
	w.errs.ok(j.name+"_claim", project)
	return got
}

func claimBatch[T any](ctx context.Context, w *Worker, j *leasedJobs, id func(T) string) []T {
	var items []T
	if !w.claim(ctx, j, "", &items) {
		return nil
	}
	for _, it := range items {
		if k := id(it); k != "" {
			j.held.add(k)
		}
	}
	return items
}

func (w *Worker) work(ctx context.Context, j *leasedJobs, id, project string, do func() (any, []any)) error {
	j.held.add(id)
	defer j.held.remove(id)
	res, attrs := do()
	if res == nil {
		return nil
	}
	attrs = append([]any{"project", project, j.name, id}, attrs...)
	op := j.name + "_result"
	err := w.postResult(ctx, j.path+client.Pathf("/%s/result", id), res)
	switch {
	case err == nil:
		w.errs.ok(op, project)
		w.log.Info(j.name+" processed", attrs...)
	case client.IsConflict(err):
		w.log.Warn(j.name+" claim lost", append(attrs, "err", err)...)
	default:
		w.log.Warn(j.name+" result failed", append(attrs, "err", err)...)
		if ctx.Err() == nil {
			w.errs.failErr(op, project, j.name+" result failed: ", err)
		}
	}
	return err
}

type workload struct {
	runs                    []string
	busyRuns                int
	cycles, ingests, closes []string
	passes                  int
	pings                   int
	slots                   int
}

func (w *Worker) workload() workload {
	var l workload
	var reps []*reporter
	w.mu.Lock()
	l.runs = make([]string, 0, len(w.active))
	for id, r := range w.active {
		l.runs = append(l.runs, id)
		if r.rep == nil {
			l.busyRuns++
		} else {
			reps = append(reps, r.rep)
		}
	}
	l.pings = len(w.pinging)
	w.mu.Unlock()
	for _, r := range reps {
		if !r.parked() {
			l.busyRuns++
		}
	}
	slices.Sort(l.runs)
	l.cycles, l.ingests, l.closes = w.cycles.held.keys(), w.ingests.held.keys(), w.closes.held.keys()
	l.passes = w.cycles.passes.len() + w.ingests.passes.len() + w.closes.passes.len()
	l.slots = w.slots.busy()
	return l
}

func (l workload) pending() int {
	if n := l.busyRuns + l.passes + l.pings; n > 0 {
		return n
	}
	return l.slots
}

func (l workload) running() int { return len(l.runs) + l.passes + l.pings + l.slots }
