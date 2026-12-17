package worker

import (
	"context"
	"fmt"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/quota"
)

const probeEvery = time.Hour

func (w *Worker) noteUsage(project string) func(*model.Usage) {
	return func(u *model.Usage) {
		if u == nil {
			return
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if cur := w.usage[project]; cur == nil || !u.At.Before(cur.At) {
			c := *model.MergeUsage(cur, u)
			w.usage[project] = &c
		}
	}
}

func (w *Worker) quotaGate(project string) func() (bool, string) {
	return func() (bool, string) {
		now := time.Now()
		w.mu.Lock()
		st := w.quota[w.quotaSubs[project]]
		var readings []*model.Usage
		if st != nil {
			readings = append(readings, st.Usage)
			for p, u := range w.usage {
				if b := w.bundles[p]; b != nil && b.Project.SubscriptionID() == st.Subscription {
					readings = append(readings, u)
				}
			}
		}
		w.mu.Unlock()
		if st == nil {
			return false, ""
		}
		q := quota.Evaluate(quota.Input{Subscription: st.Subscription, Caps: st.Caps, Usage: model.FoldUsage(readings), Spent: st.Spent, SpentUnknown: st.SpentUnknown, Now: now})
		return q.Blocked, q.Message()
	}
}

func (w *Worker) usageSnapshot() map[string]*model.Usage {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.usage) == 0 {
		return nil
	}
	out := make(map[string]*model.Usage, len(w.usage))
	for k, v := range w.usage {
		c := *v
		out[k] = &c
	}
	return out
}

func (w *Worker) syncUsageProbes(ctx context.Context, projects []string) {
	if w.draining() {
		return
	}
	for _, p := range projects {
		if w.cycles.passes.has(p) {
			continue
		}
		w.mu.Lock()
		if time.Since(w.probes[p]) < probeEvery {
			w.mu.Unlock()
			continue
		}
		w.probes[p] = time.Now()
		w.mu.Unlock()
		go func() {
			if _, err := w.runPing(ctx, p); err != nil {
				w.log.Warn("usage probe failed", "project", p, "err", err)
			}
		}()
	}
}

func (w *Worker) syncUsagePings(ctx context.Context, projects []string) {
	for _, p := range projects {
		w.mu.Lock()
		busy := w.pinging[p]
		w.pinging[p] = true
		w.mu.Unlock()
		if busy {
			w.log.Info("subscription ping already running", "project", p)
			continue
		}
		go func() {
			res := protocol.PingResult{Result: protocol.PingOK}
			out, err := w.runPing(ctx, p)
			switch {
			case err != nil:
				res.Result, res.Detail = protocol.PingFailed, err.Error()
			case out != nil && out.Usage.Rejected():
				res.Result, res.Detail = protocol.PingFailed, "rejected: subscription limit reached"
			}
			res.At = time.Now().UTC()
			if res.Result == protocol.PingOK {
				attrs := []any{"project", p}
				if out != nil && out.Usage != nil && !out.Usage.FiveHourResetsAt.IsZero() {
					attrs = append(attrs, "five_hour_resets_at", out.Usage.FiveHourResetsAt)
				}
				if out != nil {
					attrs = append(attrs, "cost_usd", out.CostUSD)
				}
				w.log.Info("subscription ping ok", attrs...)
			} else {
				w.log.Warn("subscription ping failed", "project", p, "err", res.Detail)
			}
			w.mu.Lock()
			w.pingResults[p] = res
			delete(w.pinging, p)
			w.mu.Unlock()
		}()
	}
}

func (w *Worker) takePingResults() map[string]protocol.PingResult {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pingResults) == 0 {
		return nil
	}
	out := w.pingResults
	w.pingResults = map[string]protocol.PingResult{}
	return out
}

func (w *Worker) restorePingResults(rs map[string]protocol.PingResult) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for p, r := range rs {
		if _, ok := w.pingResults[p]; !ok {
			w.pingResults[p] = r
		}
	}
}

func (w *Worker) runPing(ctx context.Context, project string) (*agent.Result, error) {
	b := w.bundle(project)
	if b == nil {
		return nil, fmt.Errorf("project %s not loaded on this worker", project)
	}
	return w.askAgent(ctx, b, w.log.With("project", project), "Reply with OK.", 2*time.Minute)
}
