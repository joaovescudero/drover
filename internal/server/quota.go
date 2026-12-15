package server

import (
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/quota"
)

func (s *Server) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

func (s *Server) subscriptionCaps(members []string) quota.Caps {
	var c quota.Caps
	for _, p := range members {
		if b, ok := s.bundle(p); ok {
			c = c.Min(b.Project.QuotaCaps())
		}
	}
	return c
}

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
					st = s.cachedQuota(sub, now)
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
	q := s.subscriptionQuota(sub, now, false)
	s.qcMu.Lock()
	if s.qc == nil {
		s.qc = map[string]quotaCacheEntry{}
	}
	s.qc[sub] = quotaCacheEntry{now, &q}
	s.qcMu.Unlock()
	return &q
}

func (s *Server) heartbeatQuota(projects []string, now time.Time, resp *protocol.HeartbeatResponse) {
	for p, st := range s.quotaStates(projects, now, true, true) {
		if resp.Quota == nil {
			resp.Quota, resp.QuotaSubs = map[string]*quota.State{}, map[string]string{}
		}
		resp.Quota[st.Subscription] = st
		resp.QuotaSubs[p] = st.Subscription
	}
}
