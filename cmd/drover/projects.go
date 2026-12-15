package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/quota"
)

// projectKeys are the project.yaml keys editable with --set, and their type.
var projectKeys = func() [][2]string {
	k := [][2]string{
		{"hosts", "list"},
		{"ai.model", "string"}, {"ai.fallback_model", "string"}, {"ai.timeout", "duration"},
		{"ai.quota.max_5h_pct", "float"}, {"ai.quota.max_7d_pct", "float"}, {"ai.quota.budget_usd_per_day", "float"},
		{"ai.ping.enabled", "bool"}, {"ai.ping.times", "clocks"}, {"ai.ping.tz", "string"}, {"ai.ping.skip_if_active", "bool"},
		{"intake.enabled", "bool"}, {"intake.interval", "duration"}, {"intake.max_concurrent", "int"}, {"intake.auto_start", "bool"},
		{"ingest.enabled", "bool"}, {"ingest.start_run", "bool"}, {"ingest.review_spec", "bool"},
		{"autopilot.enabled", "bool"}, {"autopilot.max_active_tasks", "int"}, {"autopilot.max_tasks_per_cycle", "int"},
		{"autopilot.max_tasks_per_day", "int"}, {"autopilot.max_usage_pct", "float"}, {"autopilot.budget_usd_per_day", "float"},
		{"autopilot.idle_interval", "duration"},
		{"external_writes.mode", "string"},
	}
	for _, w := range config.WriteKinds {
		k = append(k, [2]string{"external_writes." + w, "bool"})
	}
	return k
}()

func projectKeyType(k string) string {
	for _, x := range projectKeys {
		if x[0] == k {
			return x[1]
		}
	}
	return ""
}

// projectsCLI shows one project and edits its server-side settings.
func projectsCLI(ctx context.Context, c *client.Client, tw *tabwriter.Writer, id string, args []string) error {
	fs := flag.NewFlagSet("projects", flag.ExitOnError)
	reset := fs.Bool("reset", false, "drop every override (back to project.yaml)")
	asJSON := fs.Bool("json", false, "print the settings as JSON")
	apply := fs.String("apply", "", "replace the settings with this JSON file (- = stdin)")
	var sets multiFlag
	fs.Var(&sets, "set", "override key=value (repeatable)")
	fs.Parse(args)
	find := func() (*protocol.ProjectInfo, error) {
		var ps []protocol.ProjectInfo
		if _, err := c.Do(ctx, "GET", "/api/projects", nil, &ps); err != nil {
			return nil, err
		}
		for i := range ps {
			if ps[i].ID == id {
				return &ps[i], nil
			}
		}
		return nil, fmt.Errorf("unknown project %s", id)
	}
	p, err := find()
	if err != nil {
		return err
	}
	path := "/api/projects/" + id + "/settings"
	switch {
	case *reset:
		if _, err := c.Do(ctx, "DELETE", path, nil, nil); err != nil {
			return err
		}
	case *apply != "":
		var b []byte
		if *apply == "-" {
			b, err = io.ReadAll(os.Stdin)
		} else {
			b, err = os.ReadFile(*apply)
		}
		if err != nil {
			return err
		}
		var ps protocol.ProjectSettings
		if err := json.Unmarshal(b, &ps); err != nil {
			return fmt.Errorf("%s: %w", *apply, err)
		}
		if _, err := c.Do(ctx, "PUT", path, ps, nil); err != nil {
			return err
		}
	case len(sets) > 0:
		ps := p.Settings
		for _, kv := range sets {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				return fmt.Errorf("--set expects key=value, got %q", kv)
			}
			if err := setProjectKey(&ps, p.Base, strings.TrimSpace(k), strings.TrimSpace(v)); err != nil {
				return err
			}
		}
		ps.Version, ps.UpdatedAt = "", time.Time{}
		if _, err := c.Do(ctx, "PUT", path, ps, nil); err != nil {
			return err
		}
	}
	if p, err = find(); err != nil {
		return err
	}
	if *asJSON {
		b, _ := json.MarshalIndent(p.Settings, "", "  ")
		fmt.Println(string(b))
		return nil
	}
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
		if v, ok := lookup(ov, k[0]); ok {
			o = showVal(v)
		}
		b, _ := lookup(base, k[0])
		e, _ := lookup(eff, k[0])
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", k[0], showVal(b), o, showVal(e))
	}
	var skills []string
	for _, s := range p.Settings.Skills {
		skills = append(skills, skillLabel(s))
	}
	fmt.Fprintf(tw, "skills\t\t%s\t\n", strings.Join(skills, ", "))
	var mcp []string
	if p.Base != nil {
		mcp = sortedNames(p.Base.MCPServers)
	}
	fmt.Fprintf(tw, "mcp_servers\t%s\t%s\t\n", strings.Join(mcp, ", "), strings.Join(sortedNames(p.Settings.MCPServers), ", "))
	return nil
}

// skillLabel is a skill entry for lists: its name, its origin when external
// and whether it is off.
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

func sortedNames[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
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

// overrideKeys lists the overridden keys of a project, for the projects table.
func overrideKeys(ps protocol.ProjectSettings) string {
	if ps.Empty() {
		return "-"
	}
	m := asMap(ps)
	var out []string
	for _, k := range projectKeys {
		if _, ok := lookup(m, k[0]); ok {
			out = append(out, k[0])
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

// setProjectKey sets (or, with value "yaml", drops) one dotted key. Setting
// one external_writes key starts from the project.yaml block, since the
// override replaces the whole block.
func setProjectKey(ps *protocol.ProjectSettings, base *protocol.ProjectConfigFields, k, v string) error {
	if k == "external_writes" && v == "yaml" {
		ps.ExternalWrites = nil
		return nil
	}
	typ := projectKeyType(k)
	if typ == "" {
		var names []string
		for _, x := range projectKeys {
			names = append(names, x[0])
		}
		return fmt.Errorf("unknown key %q (%s)", k, strings.Join(names, ", "))
	}
	if strings.HasPrefix(k, "external_writes.") && ps.ExternalWrites == nil && v != "yaml" {
		ew := config.ExternalWrites{}
		if base != nil {
			ew = base.ExternalWrites
		}
		ps.ExternalWrites = &ew
	}
	m := asMap(ps)
	parts := strings.Split(k, ".")
	parent := m
	for _, part := range parts[:len(parts)-1] {
		sub, ok := parent[part].(map[string]any)
		if !ok {
			sub = map[string]any{}
			parent[part] = sub
		}
		parent = sub
	}
	last := parts[len(parts)-1]
	if v == "yaml" {
		delete(parent, last)
	} else {
		var val any
		var err error
		switch typ {
		case "list", "clocks":
			l := []string{}
			if (typ == "clocks" || v != "any") && v != "" {
				for _, h := range strings.Split(v, ",") {
					if h = strings.TrimSpace(h); h != "" {
						l = append(l, h)
					}
				}
			}
			val = l
		case "string":
			val = v
		case "bool":
			val, err = strconv.ParseBool(v)
		case "int":
			val, err = strconv.Atoi(v)
		case "float":
			val, err = strconv.ParseFloat(v, 64)
		case "duration":
			_, err = time.ParseDuration(v)
			val = v
		}
		if err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
		parent[last] = val
	}
	b, _ := json.Marshal(m)
	var out protocol.ProjectSettings
	if err := json.Unmarshal(b, &out); err != nil {
		return fmt.Errorf("%s: %w", k, err)
	}
	out.Normalize()
	*ps = out
	return nil
}

// pingCLI asks the server for a manual ping of a project's subscription.
func pingCLI(ctx context.Context, c *client.Client, id string) error {
	var out struct {
		Worker string `json:"worker"`
	}
	if _, err := c.Do(ctx, "POST", "/api/projects/"+id+"/ping", nil, &out); err != nil {
		return err
	}
	fmt.Printf("ping of %s queued: runs on worker %s at its next heartbeat (see `drover projects %s`)\n", id, out.Worker, id)
	return nil
}

// pingLine summarizes the subscription ping state of a project.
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

// projectsList is `drover projects [--refresh]`: the projects with
// their origin, after the status of the external source (if any).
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
		st, srcErr = c.RefreshProjects(rctx)
		cancel()
		if srcErr != nil {
			return srcErr
		}
		if st.LastError != "" {
			syncErr = fmt.Errorf("projects_source sync failed (last good version kept): %s", st.LastError)
		}
	} else {
		st, srcErr = c.ProjectsSource(ctx) // an older server has no such route: just skip the block
	}
	if srcErr == nil && st.Configured {
		printSource(tw, st)
	} else if *refresh {
		fmt.Fprintln(tw, "projects_dir reloaded (no projects_source in server.yaml)")
		fmt.Fprintln(tw)
	}
	var ps []protocol.ProjectInfo
	if _, err := c.Do(ctx, "GET", "/api/projects", nil, &ps); err != nil {
		return err
	}
	fmt.Fprintln(tw, "ID\tNAME\tORIGEM\tTRACKER\tREPOS\tHOSTS\tRUNNING\tOVERRIDES\tERROR")
	for _, p := range ps {
		errs := p.Error
		if p.Conflict != "" {
			errs = strings.TrimPrefix(errs+"; "+p.Conflict, "; ")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", p.ID, p.Name, dash(p.Source), p.Tracker, strings.Join(p.Repos, ","),
			strings.Join(p.Hosts, ","), p.Counts["running"], overrideKeys(p.Settings), errs)
	}
	return syncErr
}

// printSource prints the projects_source status block.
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

// quotaLines summarizes the ai.quota state of a project's subscription.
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
		if w.Status != "" && w.Status != "allowed" {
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
