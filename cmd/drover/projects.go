package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/quota"
)

var projectKeys = config.Keys(protocol.ProjectSettings{})

func projectsCLI(ctx context.Context, c *client.Client, tw *tabwriter.Writer, id string, args []string) error {
	return settingsEditor[protocol.ProjectInfo, protocol.ProjectSettings]{
		kind: "projects", yaml: "project.yaml", path: client.Pathf("/api/projects/%s/settings", id),
		find: findByID(ctx, c, "/api/projects", "project", id, func(p protocol.ProjectInfo) string { return p.ID }),
		get:  func(p *protocol.ProjectInfo) protocol.ProjectSettings { return p.Settings },
		set: func(ps *protocol.ProjectSettings, p *protocol.ProjectInfo, k, v string) error {
			return setProjectKey(ps, p.Base, k, v)
		},
		print: func(p *protocol.ProjectInfo) { printProject(tw, p) },
	}.run(ctx, c, args)
}

func printProject(tw *tabwriter.Writer, p *protocol.ProjectInfo) {
	fmt.Fprintf(tw, "project\t%s (%s)\n", p.ID, p.Name)
	fmt.Fprintf(tw, "version\t%s\n", p.Version)
	if p.Error != "" {
		fmt.Fprintf(tw, "error\t%s\n", p.Error)
	}
	state := "none (project.yaml)"
	if p.Settings.Version != "" {
		state = "saved " + p.Settings.UpdatedAt.Local().Format(time.DateTime)
	}
	fmt.Fprintf(tw, "overrides\t%s\n", state)
	if pg := p.Ping; pg != nil {
		fmt.Fprintf(tw, "ping\t%s\n", pingLine(pg))
	}
	if q := p.Quota; q != nil {
		for _, l := range quotaLines(q) {
			fmt.Fprintln(tw, l)
		}
	}
	fmt.Fprintln(tw)
	base, ov, eff := asMap(p.Base), asMap(p.Settings), asMap(p.Effective)
	fmt.Fprintln(tw, "KEY\tPROJECT.YAML\tOVERRIDE\tEFFECTIVE")
	for _, k := range projectKeys {
		o := "-"
		if v, ok := lookup(ov, k); ok {
			o = showVal(v)
		}
		b, _ := lookup(base, k)
		e, _ := lookup(eff, k)
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", k, showVal(b), o, showVal(e))
	}
	var skills []string
	for _, s := range p.Settings.Skills {
		skills = append(skills, skillLabel(s))
	}
	fmt.Fprintf(tw, "skills\t\t%s\t\n", strings.Join(skills, ", "))
	var mcp []string
	if p.Base != nil {
		mcp = slices.Sorted(maps.Keys(p.Base.MCPServers))
	}
	fmt.Fprintf(tw, "mcp_servers\t%s\t%s\t\n", strings.Join(mcp, ", "), strings.Join(slices.Sorted(maps.Keys(p.Settings.MCPServers)), ", "))
}

func skillLabel(s config.Skill) string {
	n := s.Name
	if s.Source != nil {
		n += " [" + s.Source.Label() + "]"
	}
	if s.Disabled {
		n += " (off)"
	}
	return n
}

func asMap(v any) map[string]any {
	b, _ := json.Marshal(v)
	m := map[string]any{}
	json.Unmarshal(b, &m)
	return m
}

func lookup(m map[string]any, key string) (any, bool) {
	var cur any = m
	for _, part := range strings.Split(key, ".") {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = mm[part]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func showVal(v any) string {
	switch x := v.(type) {
	case nil:
		return "-"
	case []any:
		if len(x) == 0 {
			return "any"
		}
		var s []string
		for _, e := range x {
			s = append(s, fmt.Sprint(e))
		}
		return strings.Join(s, ",")
	case string:
		if x == "" {
			return `""`
		}
		return x
	}
	return fmt.Sprint(v)
}

func overrideKeys(ps protocol.ProjectSettings) string {
	if ps.Empty() {
		return "-"
	}
	m := asMap(ps)
	var out []string
	for _, k := range projectKeys {
		if _, ok := lookup(m, k); ok {
			out = append(out, k)
		}
	}
	if len(ps.Skills) > 0 {
		out = append(out, fmt.Sprintf("skills(%d)", len(ps.Skills)))
	}
	if len(ps.MCPServers) > 0 {
		out = append(out, fmt.Sprintf("mcp(%d)", len(ps.MCPServers)))
	}
	return strings.Join(out, ",")
}

func setProjectKey(ps *protocol.ProjectSettings, base *protocol.ProjectConfigFields, k, v string) error {
	if v == "yaml" {
		if err := config.UnsetKey(ps, k); err != nil {
			return err
		}
		ps.Normalize()
		return nil
	}
	if k == "hosts" && v == "any" {
		v = ""
	}
	if strings.HasPrefix(k, "external_writes.") && ps.ExternalWrites == nil && base != nil && slices.Contains(projectKeys, k) {
		ew := base.ExternalWrites
		ps.ExternalWrites = &ew
	}
	return config.SetKey(ps, k, v)
}

func pingCLI(ctx context.Context, c *client.Client, id string) error {
	var out protocol.PingQueued
	if _, err := c.Do(ctx, "POST", client.Pathf("/api/projects/%s/ping", id), nil, &out); err != nil {
		return err
	}
	fmt.Printf("ping of %s queued: runs on worker %s at its next heartbeat (see `drover projects %s`)\n", id, out.Worker, id)
	return nil
}

func pingLine(pg *protocol.PingStatus) string {
	t := func(x time.Time) string { return x.Local().Format("2006-01-02 15:04") }
	var parts []string
	if pg.Enabled {
		parts = append(parts, fmt.Sprintf("at %s %s", strings.Join(pg.Times, ","), pg.TZ))
	} else {
		parts = append(parts, "scheduled off")
	}
	if !pg.LastAt.IsZero() {
		l := "last " + t(pg.LastAt) + " " + pg.LastResult
		if pg.LastDetail != "" && pg.LastResult != protocol.PingOK {
			l += " (" + pg.LastDetail + ")"
		}
		parts = append(parts, l)
	}
	if pg.Pending {
		parts = append(parts, "manual ping pending")
	}
	if !pg.Next.IsZero() {
		parts = append(parts, "next "+t(pg.Next))
	}
	if !pg.FiveHourResetsAt.IsZero() {
		parts = append(parts, "5h window resets "+t(pg.FiveHourResetsAt))
	}
	return strings.Join(parts, " · ")
}

func projectsList(ctx context.Context, c *client.Client, tw *tabwriter.Writer, args []string) error {
	fs := flag.NewFlagSet("projects", flag.ExitOnError)
	refresh := fs.Bool("refresh", false, "sync projects_source now and reload every project")
	fs.Parse(args)
	var (
		st      protocol.ProjectsSourceStatus
		srcErr  error
		syncErr error
	)
	if *refresh {
		rctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		_, srcErr = c.NoTimeout().Do(rctx, http.MethodPost, "/api/projects/refresh", nil, &st)
		cancel()
		if srcErr != nil {
			return srcErr
		}
		if st.LastError != "" {
			syncErr = fmt.Errorf("projects_source sync failed (last good version kept): %s", st.LastError)
		}
	} else {
		_, srcErr = c.Do(ctx, http.MethodGet, "/api/projects/source", nil, &st)
	}
	if srcErr == nil && st.Configured {
		printSource(tw, st)
	} else if srcErr != nil && !client.IsNotFound(srcErr) {
		fmt.Fprintf(tw, "source\tunavailable: %v\n", srcErr)
		fmt.Fprintln(tw)
	} else if *refresh {
		fmt.Fprintln(tw, "projects_dir reloaded (no projects_source in server.yaml)")
		fmt.Fprintln(tw)
	}
	var ps []protocol.ProjectInfo
	if _, err := c.Do(ctx, "GET", "/api/projects", nil, &ps); err != nil {
		return err
	}
	fmt.Fprintln(tw, "ID\tNAME\tORIGIN\tTRACKER\tREPOS\tHOSTS\tRUNNING\tOVERRIDES\tERROR")
	for _, p := range ps {
		errs := p.Error
		if p.Conflict != "" {
			errs = strings.TrimPrefix(errs+"; "+p.Conflict, "; ")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", p.ID, p.Name, dash(p.Source), p.Tracker, strings.Join(p.Repos, ","),
			strings.Join(p.Hosts, ","), p.Counts[model.StatusRunning], overrideKeys(p.Settings), errs)
	}
	return syncErr
}

func printSource(tw *tabwriter.Writer, st protocol.ProjectsSourceStatus) {
	src := st.Type + " " + st.URL
	if st.Ref != "" {
		src += " @ " + st.Ref
	}
	if st.Path != "" && st.Path != "." {
		src += " (path " + st.Path + ")"
	}
	fmt.Fprintf(tw, "source\t%s\n", src)
	fmt.Fprintf(tw, "version\t%s\n", dash(st.Version))
	since := func(t time.Time) string {
		if t.IsZero() {
			return "never"
		}
		return t.Local().Format(time.DateTime) + " (" + time.Since(t).Round(time.Second).String() + " ago)"
	}
	fmt.Fprintf(tw, "last sync\t%s, every %s\n", since(st.LastSyncAt), st.Interval)
	fmt.Fprintf(tw, "last change\t%s\n", since(st.LastChangeAt))
	if st.LastError != "" {
		fmt.Fprintf(tw, "last error\t%s (since %s)\n", st.LastError, since(st.ErrorSince))
	}
	if len(st.Conflicts) > 0 {
		fmt.Fprintf(tw, "conflicts\t%s (exist in projects_dir too; using the local copy)\n", strings.Join(st.Conflicts, ", "))
	}
	fmt.Fprintln(tw)
}

func quotaLines(q *quota.State) []string {
	t := func(x time.Time) string { return x.Local().Format("2006-01-02 15:04") }
	head := fmt.Sprintf("quota\tsubscription %s, source %s", q.Subscription, q.Source)
	switch {
	case q.Blocked && q.Until.IsZero():
		head += ": BLOCKED, " + q.Detail
	case q.Blocked:
		head += ": BLOCKED, " + q.Detail + ", resumes " + t(q.Until)
	case q.Caps.Zero():
		head += ": no cap (ai.quota)"
	default:
		head += ": ok"
	}
	out := []string{head}
	win := func(name string, w quota.Window) string {
		use := "-"
		if w.Known {
			use = fmt.Sprintf("%.0f%%", w.Pct)
		}
		max := "no cap"
		if w.Max > 0 {
			max = fmt.Sprintf("max %g%%", w.Max)
		}
		l := fmt.Sprintf("  %s\t%s used, %s", name, use, max)
		if !w.ResetsAt.IsZero() {
			l += ", resets " + t(w.ResetsAt)
		}
		if w.Status != "" && w.Status != model.UsageAllowed {
			l += ", " + w.Status
		}
		if w.Blocked {
			l += " [blocking]"
		}
		return l
	}
	out = append(out, win("5h", q.FiveHour), win("7d", q.SevenDay))
	if b := q.Budget; b != nil {
		l := fmt.Sprintf("  budget\t$%.2f spent in 24h of $%.2f/day", b.Spent24h, b.Max)
		if !b.Active {
			l += " (inactive: the login reports %)"
		}
		if b.Blocked {
			l += " [blocking]"
		}
		out = append(out, l)
	}
	return out
}
