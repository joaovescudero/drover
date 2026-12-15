package server

import (
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/quota"
)

// Subscription quota (ai.quota): caps on the use of a provider login shared
// by every project with the same ai.subscription.id. A blocked subscription
// gets no new leases and its running runs hold their next agent step (the
// worker gets the state in the heartbeat).

func (s *Server) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

// subscriptionCaps combines the ai.quota of the members of a subscription:
// per field, the smallest cap > 0.
func (s *Server) subscriptionCaps(members []string) quota.Caps {
	var c quota.Caps
	for _, p := range members {
		if b, ok := s.bundle(p); ok {
			c = c.Min(b.Project.QuotaCaps())
		}
	}
	return c
}

// subscriptionQuota evaluates the quota of a subscription: the effective
// caps, the newest reading among its projects and, with a budget, what
// they spent in the last 24h. withSpent keeps the costs in the state (for
// the worker, which re-evaluates the budget on its own clock).
func (s *Server) subscriptionQuota(sub string, now time.Time, withSpent bool) quota.State {
	members := s.subscriptionMembers(sub)
	in := quota.Input{Subscription: sub, Caps: s.subscriptionCaps(members), Usage: s.subscriptionUsage(members), Now: now}
	if in.Caps.BudgetUSDPerDay > 0 {
		sp, err := s.store.SpentSince(members, now.Add(-quota.BudgetWindow))
		if err != nil {
			s.log.Error("quota: spent", "subscription", sub, "err", err)
		}
		in.Spent = sp
	}
	st := quota.Evaluate(in)
	if withSpent {
		st.Spent = in.Spent
	}
	return st
}

// quotaStates is the quota state of each given project's subscription
// (one evaluation per subscription). onlyCapped skips subscriptions
// without caps.
func (s *Server) quotaStates(projects []string, now time.Time, onlyCapped, withSpent bool) map[string]*quota.State {
	subs := map[string]*quota.State{}
	out := map[string]*quota.State{}
	for _, p := range projects {
		b, ok := s.bundle(p)
		if !ok {
			continue
		}
		sub := b.Project.SubscriptionID()
		st, seen := subs[sub]
		if !seen {
			if !onlyCapped || !s.subscriptionCaps(s.subscriptionMembers(sub)).Zero() {
				if onlyCapped && !withSpent {
					st = s.cachedQuota(sub, now) // the lease long-poll asks every second
				} else {
					q := s.subscriptionQuota(sub, now, withSpent)
					st = &q
				}
			}
			subs[sub] = st
		}
		if st != nil {
			out[p] = st
		}
	}
	return out
}

// quotaCacheTTL is how long the lease path reuses a subscription's state.
const quotaCacheTTL = time.Second

type quotaCacheEntry struct {
	at time.Time // now of the evaluation
	st *quota.State
}

// cachedQuota is subscriptionQuota (without costs) reused for about a
// second: hLease re-evaluates on every long-poll iteration of every worker.
func (s *Server) cachedQuota(sub string, now time.Time) *quota.State {
	s.qcMu.Lock()
	e, ok := s.qc[sub]
	s.qcMu.Unlock()
	if ok && now.Sub(e.at) >= 0 && now.Sub(e.at) < quotaCacheTTL {
		return e.st
	}
	q := s.subscriptionQuota(sub, now, false)
	s.qcMu.Lock()
	if s.qc == nil {
		s.qc = map[string]quotaCacheEntry{}
	}
	s.qc[sub] = quotaCacheEntry{now, &q}
	s.qcMu.Unlock()
	return &q
}

// heartbeatQuota is the quota state, once per subscription, of the
// projects with a capped subscription, plus which subscription each uses.
func (s *Server) heartbeatQuota(projects []string, now time.Time, resp *protocol.HeartbeatResponse) {
	for p, st := range s.quotaStates(projects, now, true, true) {
		if resp.Quota == nil {
			resp.Quota, resp.QuotaSubs = map[string]*quota.State{}, map[string]string{}
		}
		resp.Quota[st.Subscription] = st
		resp.QuotaSubs[p] = st.Subscription
	}
}
