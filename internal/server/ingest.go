package server

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
	"github.com/joaovescudero/drover/internal/textutil"
)

func ingestTitle(briefing string) string {
	for _, l := range strings.Split(briefing, "\n") {
		l = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(l), "#*-> "))
		if l == "" {
			continue
		}
		return textutil.TruncateRunes(l, protocol.MaxTitleRunes)
	}
	return "Untitled briefing"
}

func (s *Server) hCreateIngest(w http.ResponseWriter, r *http.Request) {
	var req protocol.CreateIngestRequest
	if err := decode(r, &req); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	b, ok := s.bundle(req.Project)
	if !ok || !b.Project.Ingest.Enabled {
		httpErr(w, 400, "unknown project or ingest not enabled for it")
		return
	}
	req.Briefing = strings.TrimSpace(req.Briefing)
	if req.Briefing == "" {
		httpErr(w, 400, "briefing is empty")
		return
	}
	title := strings.TrimSpace(req.Title)
	auto := title == ""
	if auto {
		title = ingestTitle(req.Briefing)
	}
	in, err := s.store.CreateIngest(store.NewIngest{Project: req.Project, Title: title, Briefing: req.Briefing, Labels: req.Labels, TitleAuto: auto})
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	writeJSON(w, in)
}

func (s *Server) hListIngest(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListIngests(r.URL.Query().Get("project"), 100)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	list = textutil.NonNil(list)
	for _, in := range list {
		if !ingestPolicyFor(in.Source).errorReport {
			continue
		}
		rep, err := s.store.ErrorReportByIngest(in.ID)
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				s.log.Error("ingests: error report", "ingest", in.ID, "err", err)
			}
			continue
		}
		in.ReportCount, in.ReportProjects = rep.Count, rep.Projects
	}
	writeJSON(w, list)
}

func (s *Server) hRetryIngest(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	in, err := s.store.GetIngest(id)
	if errors.Is(err, store.ErrNotFound) {
		httpErr(w, 404, "ingest not found")
		return
	}
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	switch in.Status {
	case protocol.IngestFailed:
		err := s.store.RetryIngest(id)
		switch {
		case err == nil:
			w.WriteHeader(204)
		case errors.Is(err, store.ErrNotFound):
			httpErr(w, 404, "ingest not found")
		case errors.Is(err, store.ErrNotRetryable):
			httpErr(w, 409, "ingest not retryable")
		default:
			httpErr(w, 500, err.Error())
		}
	case protocol.IngestRunFailed:
		s.retryIngestRun(w, id)
	default:
		httpErr(w, 409, "ingest not retryable")
	}
}

func (s *Server) retryIngestRun(w http.ResponseWriter, id string) {
	in, t, err := s.store.BeginIngestRunRetry(id)
	if errors.Is(err, store.ErrNotRetryable) || errors.Is(err, store.ErrNotFound) {
		httpErr(w, 409, "ingest not retryable")
		return
	}
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	fail := func(code int, msg string) {
		if err := s.store.MarkIngestRunFailed(id, t, msg); err != nil {
			s.log.Warn("ingest: mark run failed", "ingest", id, "err", err)
		}
		s.log.Warn("ingest: retry run failed", "ingest", id, "project", in.Project, "err", msg)
		httpErr(w, code, msg)
	}
	if t.Key == "" {
		fail(409, "stored task missing or invalid")
		return
	}
	runID, err := s.relinkIngestRun(in, &t)
	switch {
	case errors.Is(err, errProjectNotLoaded):
		fail(409, err.Error())
	case err != nil:
		fail(502, err.Error())
	case runID == "":
		fail(409, "run not created: no active run for "+t.Key)
	default:
		w.WriteHeader(204)
	}
}

var errProjectNotLoaded = errors.New("project not loaded")

func (s *Server) startIngestRun(in *protocol.Ingest, t *model.Task) error {
	b, ok := s.bundle(in.Project)
	if !ok || !(b.Project.Ingest.StartRun || t.IsInternal() || ingestPolicyFor(in.Source).startRun) {
		return nil
	}
	run, err := s.createIngestRun(b, in, t)
	if run != nil {
		s.linkIngestRun(in.ID, run.ID)
	}
	return err
}

func (s *Server) relinkIngestRun(in *protocol.Ingest, t *model.Task) (string, error) {
	b, ok := s.bundle(in.Project)
	if !ok {
		return "", errProjectNotLoaded
	}
	run, err := s.createIngestRun(b, in, t)
	if err != nil {
		return "", err
	}
	if run == nil {
		run, err = s.store.ActiveRunForTask(in.Project, t.Key)
		if errors.Is(err, store.ErrNotFound) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		s.event(run.ID, protocol.EventInfo, "linked to ingest "+in.ID)
	}
	s.linkIngestRun(in.ID, run.ID)
	return run.ID, nil
}

func (s *Server) createIngestRun(b *config.Bundle, in *protocol.Ingest, t *model.Task) (*protocol.Run, error) {
	pol := ingestPolicyFor(in.Source)
	status := model.StatusPending
	if b.Project.Intake.AutoStart || pol.queue {
		status = model.StatusQueued
	}
	t.Origin = pol.origin
	repo := in.Repo
	if repo == "" {
		repo = b.Project.RouteRepo(*t)
	}
	run, err := s.store.CreateRun(store.NewRun{Project: in.Project, Task: *t, Repo: repo, Status: status, Source: pol.runSource})
	if errors.Is(err, store.ErrActiveRun) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("create run failed: %w", err)
	}
	s.event(run.ID, protocol.EventInfo, fmt.Sprintf(pol.created, in.ID))
	return run, nil
}

type ingestPolicy struct {
	origin      string
	runSource   string
	startRun    bool
	queue       bool
	errorReport bool
	created     string
}

var defaultIngestPolicy = ingestPolicy{origin: model.OriginIngest, created: "created from ingest %s"}

var ingestPolicies = map[string]ingestPolicy{
	protocol.SourceErrorReport: {origin: model.OriginErrorReport, startRun: true, queue: true, errorReport: true, created: defaultIngestPolicy.created},
	protocol.SourceAutopilot:   {origin: model.OriginAutopilot, runSource: protocol.SourceAutopilot, startRun: true, created: "🤖 created by autopilot (ingest %s)"},
}

func ingestPolicyFor(source string) ingestPolicy {
	if p, ok := ingestPolicies[source]; ok {
		return p
	}
	return defaultIngestPolicy
}

func (s *Server) linkIngestRun(ingestID, runID string) {
	if err := s.store.SetIngestRun(ingestID, runID); err != nil {
		s.log.Warn("ingest: set run failed", "ingest", ingestID, "run", runID, "err", err)
	}
}

func (s *Server) hClaimIngest(w http.ResponseWriter, r *http.Request) {
	id := workerID(r)
	var projects []string
	owned, err := s.ownedProjects(id, s.projectsFor(id, nil))
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	for _, p := range owned {
		if b, ok := s.bundle(p); ok && b.Project.UsesIngest() {
			projects = append(projects, p)
		}
	}
	list, err := s.store.ClaimIngests(id, projects)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	writeJSON(w, textutil.NonNil(list))
}

func (s *Server) hIngestResult(w http.ResponseWriter, r *http.Request) {
	var res protocol.IngestResult
	if err := decode(r, &res); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	in, err := s.store.GetIngest(r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		httpErr(w, 404, "ingest not found")
		return
	}
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	wid := workerID(r)
	_, ok := s.assigned(wid, in.Project)
	if ok && in.WorkerID == wid && sameIngestResult(in, res) {
		w.WriteHeader(204)
		return
	}
	if !ok || in.WorkerID != wid || in.Status != protocol.IngestProcessing {
		httpErr(w, 409, "ingest not claimed by this worker")
		return
	}
	if res.Error != "" || res.Task == nil {
		msg := cmp.Or(res.Error, "worker returned no task")
		if err := s.store.FailIngest(in.ID, wid, msg); errors.Is(err, store.ErrNotFound) {
			httpErr(w, 409, err.Error())
			return
		} else if err != nil {
			httpErr(w, 500, err.Error())
			return
		}
		s.addIngestCalls(in, wid, res.Calls)
		if !ingestPolicyFor(in.Source).errorReport {
			s.report(errorReport{Kind: reportIngest, Project: in.Project, IngestID: in.ID, Worker: wid, Op: "ingest", Message: msg})
		}
		w.WriteHeader(204)
		return
	}
	t := res.Task
	title := ""
	if in.TitleAuto && strings.TrimSpace(t.Title) != "" && t.Title != in.Title {
		title = t.Title
	}
	if err := s.store.FinishIngest(in.ID, wid, t.Key, t.URL, title); errors.Is(err, store.ErrNotFound) {
		httpErr(w, 409, "ingest not claimed by this worker")
		return
	} else if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if title != "" {
		in.Title = title
	}
	s.addIngestCalls(in, wid, res.Calls)
	isReport := ingestPolicyFor(in.Source).errorReport
	if isReport {
		if err := s.store.SetErrorReportTask(in.ID, t.Key, t.URL); err != nil {
			s.log.Warn("error report: link task", "ingest", in.ID, "task", t.Key, "err", err)
		}
	}
	if err := s.startIngestRun(in, t); err != nil {
		s.log.Warn("ingest: create run failed", "ingest", in.ID, "project", in.Project, "task", t.Key, "err", err)
		if err := s.store.MarkIngestRunFailed(in.ID, *t, err.Error()); err != nil {
			s.log.Warn("ingest: mark run failed", "ingest", in.ID, "err", err)
		}
		if !isReport {
			s.report(errorReport{Kind: reportIngest, Project: in.Project, IngestID: in.ID, Worker: wid, Op: "create_run", Message: err.Error()})
		}
	}
	w.WriteHeader(204)
}

func sameIngestResult(in *protocol.Ingest, res protocol.IngestResult) bool {
	failed := res.Error != "" || res.Task == nil
	switch in.Status {
	case protocol.IngestDone, protocol.IngestRunFailed:
		return !failed && in.TaskKey != "" && in.TaskKey == res.Task.Key
	case protocol.IngestFailed:
		return failed
	}
	return false
}

func (s *Server) hRenewIngest(w http.ResponseWriter, r *http.Request) {
	wid := workerID(r)
	in, err := s.store.GetIngest(r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		httpErr(w, 404, "ingest not found")
		return
	}
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if _, ok := s.assigned(wid, in.Project); !ok {
		httpErr(w, 409, "ingest not claimed by this worker")
		return
	}
	if err := s.store.RenewIngestClaim(in.ID, wid); errors.Is(err, store.ErrNotFound) {
		httpErr(w, 409, "ingest not claimed by this worker")
		return
	} else if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	w.WriteHeader(204)
}

func (s *Server) addIngestCalls(in *protocol.Ingest, wid string, calls []protocol.UsageRecord) {
	if err := s.store.AddCalls("", in.Project, wid, calls); err != nil {
		s.log.Warn("ingest: store usage", "ingest", in.ID, "err", err)
	}
}
