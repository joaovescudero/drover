package server

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
	_ "time/tzdata" // the dashboard sends the operator's IANA zone; the server may lack zoneinfo

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
)

// maxUsageDays bounds a usage query; past weekBucketDays the series is weekly.
const (
	maxUsageDays   = 731
	weekBucketDays = 92
	maxUsageTasks  = 500
	daysPerMonth   = 365.25 / 12
)

// usageQuery is a parsed GET /api/usage request. From/To are local midnights
// in Loc; To is exclusive (the day after the last day asked for).
type usageQuery struct {
	From, To                  time.Time
	Loc                       *time.Location
	Project, Worker, Provider string
}

func (q usageQuery) days() int {
	return int(q.To.Sub(q.From).Hours()/24 + 0.5)
}

// parseUsageQuery reads from/to (YYYY-MM-DD, inclusive), tz (IANA) and the
// project/worker/provider filters. Without dates the range is the last 30
// days ending today.
func parseUsageQuery(r *http.Request, now time.Time) (usageQuery, error) {
	v := r.URL.Query()
	loc := time.UTC
	if tz := v.Get("tz"); tz != "" {
		l, err := time.LoadLocation(tz)
		if err != nil {
			return usageQuery{}, fmt.Errorf("tz: unknown zone %q", tz)
		}
		loc = l
	}
	today := now.In(loc)
	today = time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, loc)
	day := func(name string, def time.Time) (time.Time, error) {
		s := v.Get(name)
		if s == "" {
			return def, nil
		}
		t, err := time.ParseInLocation(time.DateOnly, s, loc)
		if err != nil {
			return time.Time{}, fmt.Errorf("%s: want YYYY-MM-DD", name)
		}
		return t, nil
	}
	to, err := day("to", today)
	if err != nil {
		return usageQuery{}, err
	}
	from, err := day("from", to.AddDate(0, 0, -29))
	if err != nil {
		return usageQuery{}, err
	}
	if from.After(to) {
		return usageQuery{}, fmt.Errorf("from is after to")
	}
	q := usageQuery{From: from, To: to.AddDate(0, 0, 1), Loc: loc,
		Project: v.Get("project"), Worker: v.Get("worker"), Provider: v.Get("provider")}
	if q.days() > maxUsageDays {
		return usageQuery{}, fmt.Errorf("range is longer than %d days", maxUsageDays)
	}
	return q, nil
}

func (s *Server) hUsage(w http.ResponseWriter, r *http.Request) {
	q, err := parseUsageQuery(r, time.Now())
	if err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	prevFrom := q.From.AddDate(0, 0, -q.days())
	rows, err := s.store.UsageRows(prevFrom, q.To)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	workers := map[string]string{}
	if ws, err := s.store.Workers(onlineWithin); err == nil {
		for _, wk := range ws {
			workers[wk.ID] = wk.Hostname
		}
	}
	writeJSON(w, buildUsageReport(rows, q, prevFrom, s.usageProjects(), workers))
}

// usageProject is what the report needs from a project's config.
type usageProject struct {
	Name, Provider, SubID string
	MonthlyUSD            float64
}

func (s *Server) usageProjects() map[string]usageProject {
	out := map[string]usageProject{}
	for _, id := range s.projectIDs() {
		b, ok := s.bundle(id)
		if !ok {
			continue
		}
		p := b.Project
		up := usageProject{Name: p.Name, Provider: p.AI.Provider, SubID: id}
		if sub := p.AI.Subscription; sub != nil {
			up.MonthlyUSD = sub.MonthlyUSD
			if sub.ID != "" {
				up.SubID = sub.ID
			}
		}
		out[id] = up
	}
	return out
}

func addRow(sum *protocol.UsageSum, r store.UsageRow) {
	sum.CostUSD += r.CostUSD
	sum.InputTokens += r.InputTokens
	sum.OutputTokens += r.OutputTokens
	sum.CacheReadTokens += r.CacheReadTokens
	sum.CacheWriteTokens += r.CacheWriteTokens
	if !r.Measured {
		sum.Unmeasured++
	}
	if r.Legacy {
		sum.Legacy++
	}
}

func providerKey(r store.UsageRow) string {
	return r.Provider + "/" + r.Model
}

// groups accumulates UsageGroups by key, counting distinct runs/cycles.
type groups struct {
	m    map[string]*protocol.UsageGroup
	seen map[string]bool
}

func newGroups() *groups {
	return &groups{m: map[string]*protocol.UsageGroup{}, seen: map[string]bool{}}
}

func (g *groups) add(key, label string, r store.UsageRow) {
	e := g.m[key]
	if e == nil {
		e = &protocol.UsageGroup{Key: key, Label: label}
		g.m[key] = e
	}
	addRow(&e.UsageSum, r)
	countWork(&e.UsageSum, g.seen, key, r)
}

// countWork counts r's run or cycle once per scope.
func countWork(sum *protocol.UsageSum, seen map[string]bool, scope string, r store.UsageRow) {
	switch {
	case r.RunID != "" && !seen[scope+"\x00r"+r.RunID]:
		seen[scope+"\x00r"+r.RunID] = true
		sum.Runs++
	case r.CycleID != "" && !seen[scope+"\x00c"+r.CycleID]:
		seen[scope+"\x00c"+r.CycleID] = true
		sum.Cycles++
	}
}

func tokens(s protocol.UsageSum) int64 {
	return s.InputTokens + s.OutputTokens + s.CacheReadTokens + s.CacheWriteTokens
}

func (g *groups) sorted() []protocol.UsageGroup {
	out := make([]protocol.UsageGroup, 0, len(g.m))
	for _, e := range g.m {
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.CostUSD != b.CostUSD {
			return a.CostUSD > b.CostUSD
		}
		if ta, tb := tokens(a.UsageSum), tokens(b.UsageSum); ta != tb {
			return ta > tb
		}
		return a.Key < b.Key
	})
	return out
}

func sortedSet(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		if k != "" {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// bucketStart returns the local midnight that starts t's bucket (the day,
// or the Monday of its week).
func bucketStart(t time.Time, loc *time.Location, weekly bool) time.Time {
	l := t.In(loc)
	d := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, loc)
	if weekly {
		back := (int(d.Weekday()) + 6) % 7 // days since Monday
		d = d.AddDate(0, 0, -back)
	}
	return d
}

// buildUsageReport aggregates rows (covering [prevFrom, q.To)) into the
// report for q. Legacy rows get their provider from the project config.
func buildUsageReport(rows []store.UsageRow, q usageQuery, prevFrom time.Time,
	projects map[string]usageProject, workers map[string]string) protocol.UsageReport {
	rep := protocol.UsageReport{From: q.From, To: q.To, TZ: q.Loc.String(), Bucket: "day",
		Projects: []protocol.UsageGroup{}, Workers: []protocol.UsageGroup{}, Providers: []protocol.UsageGroup{},
		Steps: []protocol.UsageGroup{}, Series: []protocol.UsagePoint{}, Tasks: []protocol.UsageTask{},
		Subscriptions: []protocol.UsageSubscription{}}
	weekly := q.days() > weekBucketDays
	if weekly {
		rep.Bucket = "week"
	}
	optP, optW, optV := map[string]bool{}, map[string]bool{}, map[string]bool{}
	byProject, byWorker, byProvider, byStep := newGroups(), newGroups(), newGroups(), newGroups()
	series := map[time.Time]*protocol.UsagePoint{}
	tasks := map[string]*protocol.UsageTask{}
	taskSteps := map[string]*groups{}
	taskWorkers := map[string]map[string]bool{}
	subCost := map[string]float64{}
	seen, prevSeen := map[string]bool{}, map[string]bool{}
	// Each breakdown ignores its own filter, so the list keeps showing the
	// alternatives to the selected item.
	okP := func(r store.UsageRow) bool { return q.Project == "" || r.Project == q.Project }
	okW := func(r store.UsageRow) bool { return q.Worker == "" || r.WorkerID == q.Worker }
	okV := func(r store.UsageRow) bool {
		return q.Provider == "" || r.Provider == q.Provider || providerKey(r) == q.Provider
	}
	matches := func(r store.UsageRow) bool { return okP(r) && okW(r) && okV(r) }
	for _, r := range rows {
		if r.Provider == "" {
			r.Provider = projects[r.Project].Provider
		}
		if r.At.Before(q.From) {
			if r.At.Before(prevFrom) || !matches(r) {
				continue
			}
			addRow(&rep.Previous, r)
			countWork(&rep.Previous, prevSeen, "", r)
			continue
		}
		optP[r.Project], optW[r.WorkerID], optV[r.Provider] = true, true, true
		// A flat fee covers every call on its login: the multiple ignores
		// the filters (subscriptions picks the subscription to show).
		subCost[r.Project] += r.CostUSD
		if okW(r) && okV(r) {
			byProject.add(r.Project, projects[r.Project].Name, r)
		}
		if okP(r) && okV(r) {
			byWorker.add(r.WorkerID, workers[r.WorkerID], r)
		}
		if okP(r) && okW(r) {
			byProvider.add(providerKey(r), "", r)
		}
		if !matches(r) {
			continue
		}
		addRow(&rep.Total, r)
		countWork(&rep.Total, seen, "", r)
		if r.Step != "" {
			byStep.add(r.Step, "", r)
		}
		b := bucketStart(r.At, q.Loc, weekly)
		pt := series[b]
		if pt == nil {
			pt = &protocol.UsagePoint{Start: b}
			series[b] = pt
		}
		addRow(&pt.UsageSum, r)

		key := "r" + r.RunID
		if r.RunID == "" {
			key = "c" + r.CycleID
		}
		if r.RunID == "" && r.CycleID == "" {
			// Calls of no run or cycle (inbox title generation): one
			// line per project.
			key = "i" + r.Project
			r.TaskKey, r.TaskTitle = "Inbox", "títulos gerados por IA"
		}
		t := tasks[key]
		if t == nil {
			t = &protocol.UsageTask{RunID: r.RunID, CycleID: r.CycleID, Project: r.Project,
				TaskKey: r.TaskKey, TaskTitle: r.TaskTitle, Status: r.Status}
			tasks[key], taskSteps[key], taskWorkers[key] = t, newGroups(), map[string]bool{}
		}
		addRow(&t.UsageSum, r)
		if r.At.After(t.At) {
			t.At = r.At
		}
		if r.Step != "" {
			taskSteps[key].add(r.Step, "", r)
		}
		taskWorkers[key][r.WorkerID] = true
	}
	rep.Projects, rep.Workers, rep.Providers, rep.Steps = byProject.sorted(), byWorker.sorted(), byProvider.sorted(), byStep.sorted()
	// Fill empty buckets so the strip shows quiet days as zero, not gaps.
	for b := bucketStart(q.From, q.Loc, weekly); b.Before(q.To); {
		pt := protocol.UsagePoint{Start: b}
		if p := series[b]; p != nil {
			pt = *p
		}
		rep.Series = append(rep.Series, pt)
		if weekly {
			b = b.AddDate(0, 0, 7)
		} else {
			b = b.AddDate(0, 0, 1)
		}
	}
	for key, t := range tasks {
		t.Steps = taskSteps[key].sorted()
		t.Workers = sortedSet(taskWorkers[key])
		if t.RunID != "" {
			t.Runs = 1
		} else if t.CycleID != "" {
			t.Cycles = 1
		}
		rep.Tasks = append(rep.Tasks, *t)
	}
	sort.Slice(rep.Tasks, func(i, j int) bool {
		a, b := rep.Tasks[i], rep.Tasks[j]
		if a.CostUSD != b.CostUSD {
			return a.CostUSD > b.CostUSD
		}
		if ta, tb := tokens(a.UsageSum), tokens(b.UsageSum); ta != tb {
			return ta > tb
		}
		return a.At.After(b.At)
	})
	if len(rep.Tasks) > maxUsageTasks {
		rep.Tasks = rep.Tasks[:maxUsageTasks]
	}
	rep.Subscriptions = subscriptions(projects, subCost, q)
	rep.Options = protocol.UsageOptions{Projects: sortedSet(optP), Workers: sortedSet(optW), Providers: sortedSet(optV)}
	return rep
}

// subscriptions groups projects by subscription and sets each one's fee,
// prorated to the range, against the API-price usage of all its projects.
// With a project filter only that project's subscription is listed.
func subscriptions(projects map[string]usageProject, cost map[string]float64, q usageQuery) []protocol.UsageSubscription {
	subs := map[string]*protocol.UsageSubscription{}
	for id, p := range projects {
		if p.MonthlyUSD <= 0 || (q.Project != "" && p.SubID != projects[q.Project].SubID) {
			continue
		}
		s := subs[p.SubID]
		if s == nil {
			s = &protocol.UsageSubscription{ID: p.SubID, MonthlyUSD: p.MonthlyUSD}
			subs[p.SubID] = s
		}
		// Projects on one login should declare the same fee; keep the largest.
		if p.MonthlyUSD > s.MonthlyUSD {
			s.MonthlyUSD = p.MonthlyUSD
		}
		s.Projects = append(s.Projects, id)
		s.CostUSD += cost[id]
	}
	out := make([]protocol.UsageSubscription, 0, len(subs))
	for _, s := range subs {
		sort.Strings(s.Projects)
		s.FeeUSD = s.MonthlyUSD * float64(q.days()) / daysPerMonth
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool { return strings.Compare(out[i].ID, out[j].ID) < 0 })
	return out
}
