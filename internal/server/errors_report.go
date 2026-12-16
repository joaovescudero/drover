package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/store"
)

type ErrorReportsConfig struct {
	Enabled     bool            `yaml:"enabled"`
	Project     string          `yaml:"project"`
	Labels      []string        `yaml:"labels"`
	MaxPerDay   int             `yaml:"max_per_day"`
	DedupWindow config.Duration `yaml:"dedup_window"`
	ConfigGrace config.Duration `yaml:"config_grace"`
}

const (
	defaultMaxReportsPerDay = 5
	defaultDedupWindow      = 7 * 24 * time.Hour
	defaultConfigGrace      = 10 * time.Minute
	maxReportMessage        = 2000
	maxReportEvent          = 500
	reportEvents            = 10
)

const (
	reportRun     = "run"
	reportIngest  = "ingest"
	reportProcess = "process"
)

func (c *ErrorReportsConfig) applyDefaults() {
	if c.Labels == nil {
		c.Labels = []string{"bug"}
	}
	if c.MaxPerDay <= 0 {
		c.MaxPerDay = defaultMaxReportsPerDay
	}
	if c.DedupWindow <= 0 {
		c.DedupWindow = config.Duration(defaultDedupWindow)
	}
}

func (s *Server) setupErrorReports() {
	c := s.cfg.ErrorReports
	if c == nil || !c.Enabled {
		return
	}
	c.applyDefaults()
	b, ok := s.bundle(c.Project)
	switch {
	case c.Project == "":
		s.log.Warn("error_reports disabled: project not set")
	case !ok:
		s.log.Warn("error_reports disabled: project not found or invalid", "project", c.Project)
	case !b.Project.Ingest.Enabled:
		s.log.Warn("error_reports disabled: project must have ingest.enabled", "project", c.Project)
	default:
		s.reports = c
		s.log.Info("error reports enabled", "project", c.Project, "max_per_day", c.MaxPerDay, "dedup_window", c.DedupWindow.D())
	}
}

type errorReport struct {
	Kind     string
	Project  string // affected project ("" = server-wide)
	RunID    string
	IngestID string
	Worker   string
	Workflow string
	Step     string
	StepType string
	Op       string
	Message  string
	Count    int
	FirstAt  time.Time
	Events   []protocol.Event
	AntiLoop bool
	TaskKey  string
}

func (s *Server) report(r errorReport) {
	if s.onReport != nil {
		s.onReport(r)
	}
	if s.reports == nil {
		return
	}
	if s.syncReports {
		if err := s.doReport(r); err != nil {
			s.log.Warn("error report failed", "kind", r.Kind, "project", r.Project, "err", err)
		}
		return
	}
	go func() {
		defer func() {
			if x := recover(); x != nil {
				s.log.Error("error report panicked", "panic", x)
			}
		}()
		if err := s.doReport(r); err != nil {
			s.log.Warn("error report failed", "kind", r.Kind, "project", r.Project, "err", err)
		}
	}()
}

func (s *Server) doReport(r errorReport) error {
	c := s.reports
	r.Message = s.redactTokens(r.Message)
	if r.AntiLoop {
		rep, err := s.store.BumpErrorReportFor(r.Project, r.TaskKey, r.RunID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if r.RunID != "" {
			msg := "error from an automatic-report run: no new report is generated"
			if rep != nil {
				msg = "error already reported: " + rep.Link()
			}
			s.runEvent(r.RunID, "info", msg)
		}
		return nil
	}
	b, ok := s.bundle(c.Project)
	if !ok || !b.Project.Ingest.Enabled {
		return fmt.Errorf("destination project %q unavailable or without ingest", c.Project)
	}
	if r.RunID != "" && r.Events == nil {
		evs, _ := s.store.ProblemEvents(r.RunID, reportEvents+3)
		for _, e := range evs {
			if !strings.Contains(r.Message, e.Message) {
				r.Events = append(r.Events, e)
			}
		}
		if len(r.Events) > reportEvents {
			r.Events = r.Events[len(r.Events)-reportEvents:]
		}
	}
	if r.Count <= 0 {
		r.Count = 1
	}
	if r.FirstAt.IsZero() {
		r.FirstAt = time.Now()
	}
	norm := normalizeError(r.Message, r.Project)
	what := nonEmpty(r.StepType, r.Op)
	occ := store.ErrorOccurrence{
		Fingerprint: fingerprint(r.Kind, what, norm),
		Kind:        r.Kind, Project: r.Project, RunID: r.RunID, Count: r.Count, At: time.Now(),
		Target: c.Project, Title: reportTitle(what, norm), Briefing: s.reportBriefing(r), Labels: c.Labels,
	}
	outcome, rep, err := s.store.RecordError(occ, c.DedupWindow.D(), c.MaxPerDay)
	if err != nil {
		return err
	}
	switch outcome {
	case store.ErrorDeduped:
		s.log.Info("error already reported", "kind", r.Kind, "project", r.Project, "op", what, "report", rep.Link(), "count", rep.Count)
		s.runEvent(r.RunID, "info", "error already reported: "+rep.Link())
	case store.ErrorReported:
		s.log.Warn("error reported to drover", "kind", r.Kind, "project", r.Project, "op", what, "ingest", rep.IngestID)
		s.runEvent(r.RunID, "info", "error reported to drover: ingest "+rep.IngestID)
	case store.ErrorLimited:
		s.log.Warn("error report skipped: daily limit reached", "kind", r.Kind, "project", r.Project, "op", what, "max_per_day", c.MaxPerDay)
		s.runEvent(r.RunID, "warn", fmt.Sprintf("error not reported to drover: daily limit (%d) reached", c.MaxPerDay))
	}
	return nil
}

func (s *Server) runEvent(runID, kind, msg string) {
	if runID == "" {
		return
	}
	s.store.AddEvents(runID, []protocol.Event{{Kind: kind, Message: msg}})
}

func (s *Server) redactTokens(msg string) string {
	if len(s.admin) >= 6 {
		msg = strings.ReplaceAll(msg, s.admin, "***")
	}
	for tok := range s.workers {
		if len(tok) >= 6 {
			msg = strings.ReplaceAll(msg, tok, "***")
		}
	}
	if s.src != nil {
		msg = s.src.mask(msg)
	}
	return secrets.RedactAuthorization(msg)
}

func (s *Server) reportRunFailure(runID, worker string, u protocol.RunUpdate) {
	if s.reports == nil || u.Status != protocol.StatusFailed || u.FailureKind != protocol.FailureInternal {
		return
	}
	run, err := s.store.GetRun(runID)
	if err != nil {
		return
	}
	var task model.Task
	if raw, err := s.store.TaskJSON(runID); err == nil {
		json.Unmarshal(raw, &task)
	}
	var st struct {
		Task model.Task `json:"task"`
	}
	json.Unmarshal(u.State, &st)
	origin := nonEmpty(st.Task.Origin, task.Origin)
	r := errorReport{Kind: reportRun, Project: run.Project, RunID: run.ID, Worker: worker, Step: u.ErrorStep,
		StepType: u.ErrorStepType, Message: u.Message, TaskKey: run.TaskKey, AntiLoop: origin == model.OriginErrorReport}
	if r.StepType == "" {
		r.Op = "run"
	}
	if b, ok := s.bundle(run.Project); ok {
		if wf := b.WorkflowFor(run.Repo); wf != nil {
			r.Workflow = wf.Name
		}
	}
	s.report(r)
}

func (s *Server) reportProcessError(worker string, pe protocol.ProcessError) {
	kind := reportProcess
	if pe.Kind == protocol.ProcessErrorIngest {
		kind = reportIngest
	}
	s.report(errorReport{Kind: kind, Project: pe.Project, IngestID: pe.IngestID, Worker: worker, Op: pe.Op, Message: pe.Message,
		Count: pe.Count, FirstAt: pe.FirstAt})
}

func (s *Server) hWorkerErrors(w http.ResponseWriter, r *http.Request) {
	var list []protocol.ProcessError
	if err := decode(r, &list); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	id := workerID(r)
	for _, pe := range list {
		if pe.Op == "" || pe.Message == "" {
			continue
		}
		if pe.Op == "error_reports" {
			continue
		}
		s.log.Warn("worker process error", "worker", id, "project", pe.Project, "op", pe.Op, "count", pe.Count, "err", pe.Message)
		s.reportProcessError(id, pe)
	}
	w.WriteHeader(204)
}

var (
	normURL   = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"'<>)\]]+`)
	normTS    = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}(:\d{2}(\.\d+)?)?(Z|[+-]\d{2}:?\d{2})?`)
	normPath  = regexp.MustCompile(`(^|[\s"'(=:\[,])(~?/[^\s"'),\]]+)`)
	normID    = regexp.MustCompile(`\b\d{6}-[0-9a-f]{12}\b`)
	normHex   = regexp.MustCompile(`\b[0-9a-fA-F]{7,}\b`)
	normNum   = regexp.MustCompile(`\d+`)
	normSpace = regexp.MustCompile(`\s+`)
	normStep  = regexp.MustCompile(`^step [^\s:]+: `)
)

func normalizeError(msg, project string) string {
	msg = strings.TrimSpace(msg)
	msg = normStep.ReplaceAllString(msg, "")
	msg = normURL.ReplaceAllString(msg, "<url>")
	msg = normTS.ReplaceAllString(msg, "<ts>")
	msg = normPath.ReplaceAllString(msg, "${1}<path>")
	msg = normID.ReplaceAllString(msg, "<id>")
	msg = normHex.ReplaceAllStringFunc(msg, func(h string) string {
		if strings.ContainsAny(h, "0123456789") {
			return "<hex>"
		}
		return h
	})
	if project != "" {
		msg = regexp.MustCompile(`\b`+regexp.QuoteMeta(project)+`\b`).ReplaceAllString(msg, "<project>")
	}
	msg = normNum.ReplaceAllString(msg, "<n>")
	return normSpace.ReplaceAllString(msg, " ")
}

func fingerprint(kind, what, normalized string) string {
	h := sha256.Sum256([]byte(kind + "\x00" + what + "\x00" + normalized))
	return hex.EncodeToString(h[:])
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func reportTitle(what, normalized string) string {
	return "Error: " + nonEmpty(what, "unknown") + " — " + truncate(strings.TrimSpace(normalized), 80)
}

func fenced(s string) string {
	return "~~~text\n" + strings.ReplaceAll(s, "~~~", "~ ~ ~") + "\n~~~\n"
}

func (s *Server) reportBriefing(r errorReport) string {
	kinds := map[string]string{reportRun: "run", reportIngest: "ingest", reportProcess: "process"}
	var b strings.Builder
	b.WriteString("Unexpected error in drover itself, reported automatically.\n\n")
	fmt.Fprintf(&b, "- **Type:** %s\n", kinds[r.Kind])
	fmt.Fprintf(&b, "- **Project:** %s\n", nonEmpty(r.Project, "(server)"))
	if r.RunID != "" {
		fmt.Fprintf(&b, "- **Run:** %s\n", r.RunID)
	}
	if r.IngestID != "" {
		fmt.Fprintf(&b, "- **Ingest:** %s\n", r.IngestID)
	}
	if r.Worker != "" {
		ver := ""
		if ws, err := s.store.Workers(protocol.WorkerOnlineWindow); err == nil {
			for _, wk := range ws {
				if wk.ID == r.Worker {
					ver = wk.Version
				}
			}
		}
		fmt.Fprintf(&b, "- **Worker:** %s (version %s)\n", r.Worker, nonEmpty(ver, "unknown"))
	} else {
		b.WriteString("- **Source:** server (control plane)\n")
	}
	if r.Workflow != "" {
		fmt.Fprintf(&b, "- **Workflow:** %s\n", r.Workflow)
	}
	if r.Step != "" || r.StepType != "" {
		fmt.Fprintf(&b, "- **Step:** %s (`%s`)\n", nonEmpty(r.Step, "?"), nonEmpty(r.StepType, "?"))
	}
	if r.Op != "" {
		fmt.Fprintf(&b, "- **Operation:** %s\n", r.Op)
	}
	fmt.Fprintf(&b, "- **Occurrences:** %d (first at %s)\n", max(r.Count, 1), r.FirstAt.UTC().Format(time.RFC3339))
	b.WriteString("\n## Error message\n\n")
	b.WriteString(fenced(truncate(r.Message, maxReportMessage)))
	if len(r.Events) > 0 {
		b.WriteString("\n## Last error/warn events of the run\n\n")
		var lines []string
		for _, e := range r.Events {
			step := ""
			if e.Step != "" {
				step = "[" + e.Step + "] "
			}
			lines = append(lines, fmt.Sprintf("%s %s%s: %s", e.TS.UTC().Format(time.RFC3339), step, e.Kind,
				truncate(s.redactTokens(e.Message), maxReportEvent)))
		}
		b.WriteString(fenced(strings.Join(lines, "\n")))
	}
	b.WriteString(`
## What to do

Investigate the cause of this error in the drover code and fix it with a test that reproduces the problem.
If the cause is in the affected project, the environment or external infrastructure (not drover),
do not change the code: answer ` + "`blocked`" + ` and explain why.
`)
	return b.String()
}
