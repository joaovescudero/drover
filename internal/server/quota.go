package server

import (
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/quota"
)

func (s *Server) subscriptionCaps(members []string) quota.Caps {
	var c quota.Caps
	for _, p := range members {
		if b, ok := s.bundle(p); ok {
			c = c.Min(b.Project.AI.Quota)
		}
	}
	return c
}

func (s *Server) capped(sub string) bool {
	return !s.subscriptionCaps(s.subscriptionMembers(sub)).Zero()
}

func (s *Server) subscriptionQuota(sub string, now time.Time) quota.State {
	members := s.subscriptionMembers(sub)
	in := quota.Input{Subscription: sub, Caps: s.subscriptionCaps(members), Usage: s.subscriptionUsage(members), Now: now}
	if in.Caps.BudgetUSDPerDay > 0 {
		sp, err := s.store.SpentSince(members, now.Add(-quota.BudgetWindow))
		if err != nil {
			s.log.Error("quota: spent", "subscription", sub, "err", err)
		}
		in.Spent, in.SpentUnknown = sp, err != nil
	}
	st := quota.Evaluate(in)
	st.Spent, st.SpentUnknown = in.Spent, in.SpentUnknown
	return st
}

func (s *Server) quotaStates(projects []string, eval func(sub string) *quota.State) map[string]*quota.State {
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
			st = eval(sub)
			subs[sub] = st
		}
		if st != nil {
			out[p] = st
		}
	}
	return out
}

func (s *Server) leaseOpen(projects []string, now time.Time) []string {
	held := s.quotaStates(projects, func(sub string) *quota.State {
		if !s.capped(sub) {
			return nil
		}
		return s.cachedQuota(sub, now)
	})
	if len(held) == 0 {
		return projects
	}
	var open []string
	for _, p := range projects {
		if st := held[p]; st == nil || !st.Blocked {
			open = append(open, p)
		}
	}
	return open
}

const quotaCacheTTL = time.Second

type quotaCacheEntry struct {
	at time.Time
	st *quota.State
}

func (s *Server) cachedQuota(sub string, now time.Time) *quota.State {
	s.qcMu.Lock()
	e, ok := s.qc[sub]
	s.qcMu.Unlock()
	if ok && now.Sub(e.at) >= 0 && now.Sub(e.at) < quotaCacheTTL {
		return e.st
	}
	q := s.subscriptionQuota(sub, now)
	s.qcMu.Lock()
	if s.qc == nil {
		s.qc = map[string]quotaCacheEntry{}
	}
	s.qc[sub] = quotaCacheEntry{now, &q}
	s.qcMu.Unlock()
	return &q
}

func (s *Server) heartbeatQuota(projects []string, now time.Time, resp *protocol.HeartbeatResponse) {
	states := s.quotaStates(projects, func(sub string) *quota.State {
		if !s.capped(sub) {
			return nil
		}
		q := s.subscriptionQuota(sub, now)
		return &q
	})
	for p, st := range states {
		if resp.Quota == nil {
			resp.Quota, resp.QuotaSubs = map[string]*quota.State{}, map[string]string{}
		}
		resp.Quota[st.Subscription] = st
		resp.QuotaSubs[p] = st.Subscription
	}
}
