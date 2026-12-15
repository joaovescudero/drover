// Package protocol defines the JSON types exchanged between the control plane,
// workers, the CLI and the dashboard.
package protocol

import (
	"encoding/json"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/quota"
)

// Run statuses.
const (
	StatusPending   = "pending"   // discovered, waiting for a human to start it
	StatusQueued    = "queued"    // ready to be leased by a worker
	StatusRunning   = "running"   // leased and executing (may be waiting on CI/review/approval)
	StatusSucceeded = "succeeded" //
	StatusFailed    = "failed"    //
	StatusCancelled = "cancelled" //
)

// Terminal reports whether a status is final.
func Terminal(s string) bool {
	return s == StatusSucceeded || s == StatusFailed || s == StatusCancelled
}

// WorkerReportable reports whether a worker may move its leased run to s:
// only running or a terminal status. Matching is exact.
func WorkerReportable(s string) bool {
	return s == StatusRunning || Terminal(s)
}

// Run is one execution of a workflow for one task.
type Run struct {
	ID          string          `json:"id"`
	Project     string          `json:"project"`
	TaskKey     string          `json:"task_key"`
	TaskTitle   string          `json:"task_title"`
	TaskURL     string          `json:"task_url"`
	Repo        string          `json:"repo"`
	Status      string          `json:"status"`
	CurrentStep string          `json:"current_step"`
	WaitingFor  string          `json:"waiting_for"` // "", approval, checks, review, quota (agent quota exhausted, no action needed), slot (waiting for a free agent slot on its host, no action needed)
	Message     string          `json:"message"`
	WorkerID    string          `json:"worker_id"`
	Branch      string          `json:"branch"`
	PRURL       string          `json:"pr_url"`
	CostUSD     float64         `json:"cost_usd"`
	Source      string          `json:"source,omitempty"` // "" (intake/manual/inbox) | autopilot
	State       json.RawMessage `json:"state,omitempty"`
	StartStep   string          `json:"start_step,omitempty"` // retry from this step
	FailureKind string          `json:"failure_kind,omitempty"`
	// RequiresOS is the worker OS (GOOS: darwin, linux) the task's `os:`
	// label asks for; "" runs anywhere. OSUnavailable is set by the API on a
	// queued run when no online worker of that OS serves its project.
	RequiresOS    string    `json:"requires_os,omitempty"`
	OSUnavailable bool      `json:"os_unavailable,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
	LeaseUntil    time.Time `json:"lease_until"`
	// Set when the operator closed a failed run (it stays "failed" but no
	// longer asks for attention). CloseStatus tracks the external part done
	// by a worker: pending | processing | done | failed | skipped.
	ClosedAt     *time.Time `json:"closed_at,omitempty"`
	CloseStatus  string     `json:"close_status,omitempty"`
	CloseComment string     `json:"close_comment,omitempty"`
	CloseError   string     `json:"close_error,omitempty"`
	// Queue is set when the run belongs to a queue or proposed one.
	Queue *QueueRef `json:"queue,omitempty"`
}

// Event is a log line attached to a run.
type Event struct {
	ID      int64     `json:"id"`
	RunID   string    `json:"run_id"`
	TS      time.Time `json:"ts"`
	Step    string    `json:"step"`
	Kind    string    `json:"kind"` // info | step | agent | tool | error | warn
	Message string    `json:"message"`
}

// Decision is a human answer to an approval step.
type Decision struct {
	RunID    string   `json:"run_id"`
	Key      string   `json:"key"` // <step>#<visit>
	Approved bool     `json:"approved"`
	Comment  string   `json:"comment"`
	Answers  []string `json:"answers,omitempty"` // answers to an `ask` step, in question order
	// Changes asks for adjustments instead of approving: Comment is the
	// feedback sent back to the refinement step. Implies Approved=false, so
	// clients that ignore it treat the decision as "not approved".
	Changes bool      `json:"changes,omitempty"`
	At      time.Time `json:"at"`
}

// Worker describes a connected worker host.
type Worker struct {
	ID         string    `json:"id"`
	Hostname   string    `json:"hostname"`
	Projects   []string  `json:"projects"`
	ActiveRuns []string  `json:"active_runs"`
	Capacity   int       `json:"capacity"`
	Version    string    `json:"version"`
	LastSeen   time.Time `json:"last_seen"`
	Online     bool      `json:"online"`
	// Stats is the host's latest resource reading (nil: older worker or
	// unsupported OS); History holds recent CPU/RAM samples, oldest first.
	Stats   *HostStats   `json:"stats,omitempty"`
	History []StatSample `json:"history,omitempty"`
	// Config is what the worker runs with now (worker.yaml + server
	// settings); Base is worker.yaml alone. Settings are the server-side
	// overrides edited from the dashboard/CLI; Applied reports whether the
	// worker already picked up their latest version.
	Config   *WorkerConfig  `json:"config,omitempty"`
	Base     *WorkerConfig  `json:"base,omitempty"`
	Settings WorkerSettings `json:"settings"`
	Applied  bool           `json:"applied"`
	// OS, Arch and BinarySHA256 identify the binary the worker runs (empty:
	// older worker). Update is the worker's own report of its self-update.
	OS           string        `json:"os,omitempty"`
	Arch         string        `json:"arch,omitempty"`
	BinarySHA256 string        `json:"binary_sha256,omitempty"`
	Update       *UpdateStatus `json:"update,omitempty"`
	// UpdateForce is an operator "update now" not yet taken by the worker.
	UpdateForce bool `json:"update_force,omitempty"`
	// UpdateState is the server's verdict (WorkerUpdate* constants; empty:
	// the server has no worker binaries). UpdateError explains "failed".
	// AutoUpdate is the effective auto_update (settings > worker.yaml).
	// ServerVersion/ServerSHA256 are what the server distributes for the
	// worker's OS/arch.
	UpdateState   string `json:"update_state,omitempty"`
	UpdateError   string `json:"update_error,omitempty"`
	AutoUpdate    bool   `json:"auto_update"`
	ServerVersion string `json:"server_version,omitempty"`
	ServerSHA256  string `json:"server_sha256,omitempty"`
}

// Worker update verdicts (Worker.UpdateState).
const (
	WorkerUpdated  = "up_to_date"
	WorkerOutdated = "outdated"
	WorkerPending  = "pending"  // binary downloaded, waiting for the safe point
	WorkerUpdating = "updating" // downloading or applying
	WorkerFailed   = "failed"
	WorkerDisabled = "disabled" // auto_update off and not up to date
	WorkerNoBinary = "no_binary"
)

// Self-update states reported by the worker (UpdateStatus.State).
const (
	UpdateIdle        = ""
	UpdateDownloading = "downloading"
	UpdateDraining    = "draining"
	UpdateApplying    = "applying"
	UpdateFailed      = "failed"
)

// Self-update failure codes (UpdateStatus.Code).
const (
	UpdateErrSHA        = "sha_mismatch"
	UpdateErrPermission = "permission"
	UpdateErrDownload   = "download"
	UpdateErrApply      = "apply"
)

// UpdateStatus is a worker's self-update progress, sent in every heartbeat.
type UpdateStatus struct {
	State  string `json:"state,omitempty"`
	Target string `json:"target,omitempty"` // sha256 being installed
	Force  bool   `json:"force,omitempty"`  // operator "update now" for Target
	// Waiting is how many executing steps/jobs the drain waits for.
	Waiting  int    `json:"waiting,omitempty"`
	Code     string `json:"code,omitempty"`
	Error    string `json:"error,omitempty"`
	Path     string `json:"path,omitempty"` // the executable being replaced
	Attempts int    `json:"attempts,omitempty"`
	// RetryAt is when a failed update is tried again (zero: no more tries
	// for this Target).
	RetryAt time.Time `json:"retry_at,omitempty"`
}

// WorkerUpdate asks a worker to install the server's binary for its OS/arch
// (GET /api/worker/binary/{os}/{arch}). Force skips the safe point: runs
// executing are interrupted and resume after the restart.
type WorkerUpdate struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
	Force   bool   `json:"force,omitempty"`
}

// HostStats is a worker host's resource reading, sampled by the worker.
// Byte counts are bytes; percentages are 0-100.
type HostStats struct {
	At        time.Time `json:"at"`
	OS        string    `json:"os"`
	Arch      string    `json:"arch"`
	Cores     int       `json:"cores"`
	CPUPct    *float64  `json:"cpu_pct,omitempty"` // nil until two samples exist
	Load1     float64   `json:"load1,omitempty"`
	MemUsed   uint64    `json:"mem_used,omitempty"`
	MemTotal  uint64    `json:"mem_total,omitempty"`
	DiskPath  string    `json:"disk_path,omitempty"` // the data dir's filesystem
	DiskUsed  uint64    `json:"disk_used,omitempty"`
	DiskTotal uint64    `json:"disk_total,omitempty"`
	Battery   *Battery  `json:"battery,omitempty"` // nil: no battery (desktop/server)
	// AgentsBusy is how many agent slots are executing right now.
	AgentsBusy int   `json:"agents_busy"`
	Uptime     int64 `json:"uptime_s,omitempty"` // worker process uptime
}

// Battery is the host battery state.
type Battery struct {
	Pct      float64 `json:"pct"`
	Charging bool    `json:"charging"`
	OnAC     bool    `json:"on_ac"`
	// Remaining is the OS estimate ("1:02"), empty when unknown.
	Remaining string `json:"remaining,omitempty"`
}

// StatSample is one point of a worker's recent CPU/RAM history.
type StatSample struct {
	At  time.Time `json:"at"`
	CPU *float64  `json:"cpu,omitempty"`
	Mem float64   `json:"mem"`
}

// WorkerConfig is a worker's runtime configuration as reported by the worker.
type WorkerConfig struct {
	Capacity   int      `json:"capacity"`
	AgentSlots int      `json:"agent_slots"`
	KeepAwake  bool     `json:"keep_awake"`
	AutoUpdate bool     `json:"auto_update"`
	Projects   []string `json:"projects"` // empty = every project assigned by the server
	Skills     []string `json:"skills,omitempty"`
	MCPServers []string `json:"mcp_servers,omitempty"`
	// SettingsVersion is the server settings version applied (Config only).
	SettingsVersion string `json:"settings_version,omitempty"`
}

// WorkerSettings are server-side overrides of a worker's worker.yaml, sent
// in every heartbeat response and applied without a restart. A nil field
// keeps the worker.yaml value. Skills and MCP servers are given to the agent
// in every run on that host, on top of the project's own.
type WorkerSettings struct {
	Capacity   *int                        `json:"capacity,omitempty"`
	AgentSlots *int                        `json:"agent_slots,omitempty"`
	KeepAwake  *bool                       `json:"keep_awake,omitempty"`
	AutoUpdate *bool                       `json:"auto_update,omitempty"`
	Projects   *[]string                   `json:"projects,omitempty"` // [] = every assigned project
	Skills     []Skill                     `json:"skills,omitempty"`
	MCPServers map[string]config.MCPServer `json:"mcp_servers,omitempty"`
	// Version changes on every save (empty: never saved); UpdatedAt is when.
	Version   string    `json:"version,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// Skill is a Claude Code skill installed for the agent (SKILL.md).
type Skill = config.Skill

// ProjectSettings are server-side overrides of a project.yaml, edited from
// the dashboard/CLI and shipped to workers inside the bundle.
type ProjectSettings = config.ProjectSettings

// HeartbeatRequest is sent by workers every few seconds.
type HeartbeatRequest struct {
	Hostname   string   `json:"hostname"`
	Projects   []string `json:"projects"` // projects this worker is willing to run (empty = any allowed)
	ActiveRuns []string `json:"active_runs"`
	Capacity   int      `json:"capacity"`
	Version    string   `json:"version"`
	// Usage is the latest quota reading per project seen on this host.
	Usage map[string]*model.Usage `json:"usage,omitempty"`
	// AutopilotCycles are cycles in progress on this host (lease renewal).
	AutopilotCycles []string `json:"autopilot_cycles,omitempty"`
	// ActiveIngests are inbox items this host is turning into tracker tasks
	// right now; the heartbeat keeps them fresh so no other worker takes them.
	ActiveIngests []string `json:"active_ingests,omitempty"`
	// ActiveCloses are closed runs whose tracker/PR part this host is doing.
	ActiveCloses []string `json:"active_closes,omitempty"`
	// Stats, Config and Base feed the dashboard's Workers page.
	Stats  *HostStats    `json:"stats,omitempty"`
	Config *WorkerConfig `json:"config,omitempty"`
	Base   *WorkerConfig `json:"base,omitempty"`
	// OS/Arch (runtime.GOOS/GOARCH) and BinarySHA256 (of the running
	// executable) let the server offer its binary; Update reports progress.
	OS           string        `json:"os,omitempty"`
	Arch         string        `json:"arch,omitempty"`
	BinarySHA256 string        `json:"binary_sha256,omitempty"`
	Update       *UpdateStatus `json:"update,omitempty"`
	// Pings are the outcomes of subscription pings (HeartbeatResponse.UsagePing)
	// finished since the last heartbeat, per project.
	Pings map[string]PingResult `json:"pings,omitempty"`
}

// Subscription ping outcomes (PingResult.Result, PingStatus.LastResult).
const (
	PingSent          = "sent"           // handed to the worker, outcome not reported yet
	PingOK            = "ok"             // the prompt ran: the 5h window is open
	PingSkippedActive = "skipped_active" // the 5h window was already open (skip_if_active)
	PingFailed        = "failed"
	PingMissed        = "missed" // no worker owned the project during the slot's tolerance
)

// PingResult is a worker's report of one subscription ping.
type PingResult struct {
	Result string    `json:"result"` // ok | failed
	Detail string    `json:"detail,omitempty"`
	At     time.Time `json:"at"`
}

// PingStatus is the dashboard view of a project's subscription pings
// (ai.ping), shared by every project on the same subscription.
type PingStatus struct {
	Enabled      bool     `json:"enabled"`
	Times        []string `json:"times,omitempty"`
	TZ           string   `json:"tz"`
	SkipIfActive bool     `json:"skip_if_active"`
	Subscription string   `json:"subscription"`
	// Last* is the latest recorded slot (scheduled, manual or missed).
	LastAt     time.Time `json:"last_at,omitzero"`
	LastSlot   string    `json:"last_slot,omitempty"`
	LastResult string    `json:"last_result,omitempty"`
	LastDetail string    `json:"last_detail,omitempty"`
	// Next is the next scheduled ping (zero: none).
	Next time.Time `json:"next,omitzero"`
	// Pending: a manual ping waits for the owner's next heartbeat.
	Pending bool `json:"pending,omitempty"`
	// FiveHour* come from the latest quota reading of the subscription.
	FiveHourResetsAt time.Time `json:"five_hour_resets_at,omitzero"`
	FiveHourStatus   string    `json:"five_hour_status,omitempty"`
}

// HeartbeatResponse tells the worker which projects it serves and their config versions.
type HeartbeatResponse struct {
	Projects map[string]string `json:"projects"`        // project id -> bundle version
	Intake   []string          `json:"intake"`          // projects whose tracker this worker must poll
	Ingest   bool              `json:"ingest"`          // briefings waiting for this worker (GET /api/worker/ingest)
	Cancel   []string          `json:"cancel"`          // active runs to abort
	Close    bool              `json:"close,omitempty"` // closed runs waiting for their tracker/PR part (GET /api/worker/closes)
	// Autopilot lists projects due for an autopilot cycle on this worker
	// (POST /api/worker/autopilot/{project}/claim).
	Autopilot []string `json:"autopilot,omitempty"`
	// UsageProbe lists projects whose quota is unknown: the worker runs a
	// minimal prompt to get a reading.
	UsageProbe []string `json:"usage_probe,omitempty"`
	// UsagePing lists projects whose subscription must be pinged now (a
	// scheduled ai.ping time or a manual ping); reported back in
	// HeartbeatRequest.Pings.
	UsagePing []string `json:"usage_ping,omitempty"`
	// Settings are this worker's server-side overrides (zero value: none).
	Settings *WorkerSettings `json:"settings,omitempty"`
	// Queues lists, per project, the open queues whose parent this worker
	// must read on its next intake poll (POST /api/worker/queues/{id}/snapshot).
	Queues map[string][]QueueTarget `json:"queues,omitempty"`
	// Update asks the worker to replace its binary (nil: nothing to do).
	Update *WorkerUpdate `json:"update,omitempty"`
	// Quota is, per subscription, the ai.quota state (only capped ones);
	// QuotaSubs maps each project to its subscription. The worker holds the
	// next agent step of a running run while its subscription is blocked.
	Quota     map[string]*quota.State `json:"quota,omitempty"`
	QuotaSubs map[string]string       `json:"quota_subs,omitempty"`
}

// LeaseRequest asks for a run to execute.
type LeaseRequest struct {
	Projects []string `json:"projects"`
	// OS is the worker's runtime.GOOS. Without it only runs with no OS
	// requirement are leased.
	OS string `json:"os,omitempty"`
}

// RequeueOSRequest reports the OS a leased run's task requires (from its
// labels, refreshed at the start of the execution). Requeue nil or true
// gives the run back to the queue for a worker of that OS; false only
// records the requirement (the worker has that OS and keeps running it).
type RequeueOSRequest struct {
	RequiresOS string `json:"requires_os"`
	Requeue    *bool  `json:"requeue,omitempty"`
}

// IntakeRequest reports tasks found by polling a tracker.
type IntakeRequest struct {
	Project string       `json:"project"`
	Tasks   []model.Task `json:"tasks"`
}

// RunUpdate is pushed by the worker after every step transition.
type RunUpdate struct {
	Status      string          `json:"status"`
	CurrentStep string          `json:"current_step"`
	WaitingFor  string          `json:"waiting_for"` // see Run.WaitingFor
	Message     string          `json:"message"`
	Repo        string          `json:"repo"`
	Branch      string          `json:"branch"`
	PRURL       string          `json:"pr_url"`
	CostUSD     float64         `json:"cost_usd"`
	State       json.RawMessage `json:"state"`
	// Set on a terminal "failed" update: FailureKind is "internal" (an
	// unexpected drover error) or "task" (an expected failure of the
	// work: CI red, rejection, blocked...). Empty = unknown (older workers).
	FailureKind   string `json:"failure_kind,omitempty"`
	ErrorStep     string `json:"error_step,omitempty"`
	ErrorStepType string `json:"error_step_type,omitempty"`
	// Calls are agent calls finished since the last accepted update.
	Calls []UsageRecord `json:"calls,omitempty"`
}

// Failure kinds reported with a failed run.
const (
	FailureInternal = "internal"
	FailureTask     = "task"
)

// Ingest sources.
const (
	SourceInbox       = "inbox"
	SourceErrorReport = "error_report"
	SourceAutopilot   = "autopilot"
)

// ProcessError is a server/worker process failure outside any run (heartbeat,
// lease, intake polling, bundles...), sent by workers to POST /api/worker/errors.
type ProcessError struct {
	Kind    string    `json:"kind"` // always "process" for now
	Project string    `json:"project,omitempty"`
	Op      string    `json:"op"`
	Message string    `json:"message"`
	Count   int       `json:"count"`
	FirstAt time.Time `json:"first_at"`
	LastAt  time.Time `json:"last_at"`
}

// Control is what a running engine polls: cancellation and approval decisions.
type Control struct {
	Cancelled bool                `json:"cancelled"`
	Decisions map[string]Decision `json:"decisions"`
}

// ProjectInfo is the dashboard view of a project.
type ProjectInfo struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Version  string   `json:"version"`
	Error    string   `json:"error,omitempty"`
	Tracker  string   `json:"tracker"`
	Repos    []string `json:"repos"`
	Hosts    []string `json:"hosts"`
	Provider string   `json:"provider"`
	// MCPServers names the project's own MCP servers (ai.mcp_servers).
	MCPServers []string       `json:"mcp_servers,omitempty"`
	Workflow   []config.Step  `json:"workflow"`
	Counts     map[string]int `json:"counts"`
	Ingest     bool           `json:"ingest"`
	// Autopilot reports autopilot.enabled.
	Autopilot bool `json:"autopilot"`
	// ExternalWrites: kind -> allowed (false = kept internal only)
	ExternalWrites map[string]bool `json:"external_writes"`
	// CloseTransition is tracker.transitions.closed: applied to the task when
	// the operator closes a failed run ("" = only a comment).
	CloseTransition string            `json:"close_transition,omitempty"`
	Extra           map[string]string `json:"extra,omitempty"`
	// Settings are the server-side overrides saved for the project; Base is
	// project.yaml alone and Effective the config in use, for the fields the
	// dashboard edits (nil while the project has no valid config).
	Settings  ProjectSettings      `json:"settings"`
	Base      *ProjectConfigFields `json:"base,omitempty"`
	Effective *ProjectConfigFields `json:"effective,omitempty"`
	// Ping is the subscription ping state (nil: the project's login cannot
	// be pinged, e.g. not claude-code or an API key).
	Ping *PingStatus `json:"ping,omitempty"`
	// Quota is the ai.quota state of the project's subscription: readings
	// per window, caps, budget and whether it holds runs back.
	Quota *quota.State `json:"quota,omitempty"`
	// Source is where the project's files come from: local (projects_dir),
	// git or archive (server.yaml projects_source).
	Source string `json:"source,omitempty"`
	// Conflict is set when the same id also exists in the other origin
	// (the local copy wins).
	Conflict string `json:"conflict,omitempty"`
}

// Project origins (ProjectInfo.Source).
const (
	ProjectSourceLocal   = "local"
	ProjectSourceGit     = "git"
	ProjectSourceArchive = "archive"
)

// ProjectsSourceStatus is GET /api/projects/source and the answer of
// POST /api/projects/refresh: the external source of project configs.
type ProjectsSourceStatus struct {
	// Configured is false when server.yaml has no projects_source (only
	// projects_dir is used; the other fields are empty).
	Configured bool   `json:"configured"`
	Type       string `json:"type,omitempty"` // git | archive
	// URL never carries credentials nor a query string.
	URL      string `json:"url,omitempty"`
	Ref      string `json:"ref,omitempty"`
	Path     string `json:"path,omitempty"`
	Interval string `json:"interval,omitempty"`
	// Version is the short commit sha (git) or the ETag / short sha256 of
	// the file (archive) in use.
	Version      string    `json:"version,omitempty"`
	LastSyncAt   time.Time `json:"last_sync_at,omitzero"`   // last attempt that ended (ok or not)
	LastOKAt     time.Time `json:"last_ok_at,omitzero"`     // last successful sync
	LastChangeAt time.Time `json:"last_change_at,omitzero"` // last sync that brought a new version
	LastError    string    `json:"last_error,omitempty"`    // "" after a successful sync
	ErrorSince   time.Time `json:"error_since,omitzero"`
	// Projects are the ids loaded from the source; Conflicts the ids that
	// also exist in projects_dir (the local copy is used).
	Projects  []string `json:"projects,omitempty"`
	Conflicts []string `json:"conflicts,omitempty"`
}

// ProjectConfigFields are the project fields editable from the dashboard.
type ProjectConfigFields struct {
	Hosts          []string                    `json:"hosts"`
	AI             ProjectAIFields             `json:"ai"`
	Intake         config.IntakeConfig         `json:"intake"`
	Ingest         ProjectIngestFields         `json:"ingest"`
	Autopilot      ProjectAutopilotFields      `json:"autopilot"`
	ExternalWrites config.ExternalWrites       `json:"external_writes"`
	Skills         []string                    `json:"skills,omitempty"`
	MCPServers     map[string]config.MCPServer `json:"mcp_servers,omitempty"`
}

// ProjectAIFields are the editable ai.* fields.
type ProjectAIFields struct {
	Model         string            `json:"model"`
	FallbackModel string            `json:"fallback_model"`
	Timeout       config.Duration   `json:"timeout"`
	Ping          config.PingConfig `json:"ping"`
	// Quota is ai.quota (zeros: no cap).
	Quota config.QuotaConfig `json:"quota"`
}

// ProjectIngestFields are the editable ingest.* fields.
type ProjectIngestFields struct {
	Enabled    bool `json:"enabled"`
	StartRun   bool `json:"start_run"`
	ReviewSpec bool `json:"review_spec"`
}

// ProjectAutopilotFields are the editable autopilot.* fields.
type ProjectAutopilotFields struct {
	Enabled bool `json:"enabled"`
	config.AutopilotLimits
}

// pingFields is ai.ping with its defaults resolved (tz UTC, skip_if_active).
func pingFields(c *config.PingConfig) config.PingConfig {
	out := config.PingConfig{TZ: "UTC", Times: []string{}}
	if c != nil {
		out.Enabled, out.TZ = c.Enabled, c.TZ
		out.Times = append(out.Times, c.Times...)
		if out.TZ == "" {
			out.TZ = "UTC"
		}
	}
	skip := c.SkipActive()
	out.SkipIfActive = &skip
	return out
}

func quotaFields(c *config.QuotaConfig) config.QuotaConfig {
	if c == nil {
		return config.QuotaConfig{}
	}
	return *c
}

// ProjectFields extracts the editable fields of a project.
func ProjectFields(p *config.Project) *ProjectConfigFields {
	f := &ProjectConfigFields{
		Hosts:          append([]string{}, p.Hosts...),
		AI:             ProjectAIFields{p.AI.Model, p.AI.FallbackModel, p.AI.Timeout, pingFields(p.AI.Ping), quotaFields(p.AI.Quota)},
		Intake:         p.Intake,
		Ingest:         ProjectIngestFields{p.Ingest.Enabled, p.Ingest.StartRun, p.Ingest.ReviewSpecEnabled()},
		Autopilot:      ProjectAutopilotFields{p.Autopilot.Enabled, p.Autopilot.Limits()},
		ExternalWrites: p.ExternalWrites,
		MCPServers:     p.AI.MCPServers,
	}
	for _, s := range p.Skills {
		f.Skills = append(f.Skills, s.Name)
	}
	return f
}

// CreateRunRequest starts a run manually.
type CreateRunRequest struct {
	Project string `json:"project"`
	TaskKey string `json:"task_key"`
	Repo    string `json:"repo,omitempty"`
	Start   bool   `json:"start"`
}

// RetryRequest re-queues a finished run, optionally from a given step.
type RetryRequest struct {
	FromStep string `json:"from_step"`
}

// RetryFailedRequest re-queues failed, not closed runs in bulk
// (POST /api/runs/retry-failed). With IDs, only those runs are considered and
// the filters are ignored; without, every open failed run matching Project
// and Source ("autopilot", "manual" or "" for any).
type RetryFailedRequest struct {
	IDs     []string `json:"ids,omitempty"`
	Project string   `json:"project,omitempty"`
	Source  string   `json:"source,omitempty"`
}

// RetrySkip is a run the bulk retry left alone, and why.
type RetrySkip struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// RetryFailedResponse lists the runs re-queued and the ones skipped.
type RetryFailedResponse struct {
	Retried []string    `json:"retried"`
	Skipped []RetrySkip `json:"skipped"`
}

// MaxRetryFailedIDs caps the ids of one bulk retry request.
const MaxRetryFailedIDs = 1000

// CloseRequest closes a failed run (POST /api/runs/{id}/close). ClosePR nil
// means "close the PR when the run has one".
type CloseRequest struct {
	Comment string `json:"comment,omitempty"`
	ClosePR *bool  `json:"close_pr,omitempty"`
}

// Close statuses (Run.CloseStatus).
const (
	CloseNone       = ""
	ClosePending    = "pending"
	CloseProcessing = "processing"
	CloseDone       = "done"
	CloseFailed     = "failed"
	CloseSkipped    = "skipped"
)

// CloseJob is a closed run whose external part (tracker comment and
// transition, PR comment and close) a worker must carry out.
type CloseJob struct {
	Run     *Run `json:"run"` // includes state (PR, task)
	ClosePR bool `json:"close_pr"`
	// Done lists the steps (CloseStep*) an earlier attempt already finished;
	// a retry skips them.
	Done []string `json:"done,omitempty"`
}

// Close job steps (CloseJob.Done, CloseResult.Done).
const (
	CloseStepTaskComment = "task_comment"
	CloseStepTransition  = "transition"
	CloseStepPRComment   = "pr_comment"
	CloseStepPRClosed    = "pr_closed"
)

// Note is a write kept internal by the external_writes policy (same shape as
// the run state's notes).
type Note struct {
	At      time.Time `json:"at"`
	Step    string    `json:"step"`
	Kind    string    `json:"kind"`
	What    string    `json:"what"`
	Content string    `json:"content"`
}

// CloseResult is reported by the worker after a close job.
type CloseResult struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	// Notes are writes kept internal; the server appends them to the run state.
	Notes []Note `json:"notes,omitempty"`
	// Done lists every step finished so far (the job's Done plus this
	// attempt's); the server merges it with what it stored.
	Done []string `json:"done,omitempty"`
}

// SetRepoRequest assigns a repo to a run that could not be routed.
type SetRepoRequest struct {
	Repo string `json:"repo"`
}

// LeaseResponse is a leased run plus the task snapshot captured at intake.
type LeaseResponse struct {
	Run  *Run            `json:"run"`
	Task json.RawMessage `json:"task"`
}

// Ingest is a briefing dropped in the inbox that becomes a tracker task.
type Ingest struct {
	ID        string    `json:"id"`
	Project   string    `json:"project"`
	Title     string    `json:"title"`
	Briefing  string    `json:"briefing"`
	Labels    []string  `json:"labels"`
	Source    string    `json:"source"`               // inbox | error_report | autopilot
	Repo      string    `json:"repo,omitempty"`       // repo hint (autopilot finding)
	TitleAuto bool      `json:"title_auto,omitempty"` // no title typed (inbox): the worker generates one
	Status    string    `json:"status"`               // pending | processing | done | failed | run_failed
	WorkerID  string    `json:"worker_id"`
	TaskKey   string    `json:"task_key"`
	TaskURL   string    `json:"task_url"`
	RunID     string    `json:"run_id"`
	Error     string    `json:"error"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// Error report details (source=error_report), for the dashboard.
	ReportCount    int      `json:"report_count,omitempty"`
	ReportProjects []string `json:"report_projects,omitempty"`
}

// CreateIngestRequest drops a briefing into a project's inbox.
type CreateIngestRequest struct {
	Project  string   `json:"project"`
	Title    string   `json:"title"`
	Briefing string   `json:"briefing"`
	Labels   []string `json:"labels"`
}

// IngestResult is reported by the worker after creating the task.
type IngestResult struct {
	Task  *model.Task `json:"task,omitempty"`
	Error string      `json:"error,omitempty"`
	// Calls are the agent calls made for the ingest (title generation).
	Calls []UsageRecord `json:"calls,omitempty"`
}

// ------------------------------------------------------------------ autopilot

// Autopilot cycle statuses.
const (
	CycleRunning = "running"
	CycleDone    = "done"
	CycleFailed  = "failed"
	CycleSkipped = "skipped"
)

// Autopilot blocking reasons.
const (
	ReasonPaused       = "paused"
	ReasonRunning      = "running"       // a cycle is in progress
	ReasonWaitingTasks = "waiting_tasks" // previous cycle's tasks not finished
	ReasonIdle         = "idle"          // empty/failed cycle: waiting idle_interval
	ReasonTaskLimit    = "task_limit"
	ReasonQuota        = "quota"
	ReasonQuotaUnknown = "quota_unknown"
)

// AutopilotFinding is one improvement suggested by the discovery agent.
type AutopilotFinding struct {
	Title       string `json:"title"`
	Briefing    string `json:"briefing"`
	Category    string `json:"category"`
	Priority    string `json:"priority"`
	Fingerprint string `json:"fingerprint"`
	Repo        string `json:"repo,omitempty"`
	// Set by the server when processing the result.
	Outcome  string `json:"outcome,omitempty"` // created | duplicate | blocked:<reason> | over_limit
	IngestID string `json:"ingest_id,omitempty"`
}

// AutopilotTask is a task created by a cycle, with its current progress.
type AutopilotTask struct {
	Title     string `json:"title"`
	IngestID  string `json:"ingest_id"`
	Ingest    string `json:"ingest_status"`
	TaskKey   string `json:"task_key"`
	TaskURL   string `json:"task_url"`
	RunID     string `json:"run_id"`
	RunStatus string `json:"run_status"`
}

// AutopilotCycle is one discovery cycle (or a skipped check).
type AutopilotCycle struct {
	ID         string             `json:"id"`
	Project    string             `json:"project"`
	Status     string             `json:"status"` // running | done | failed | skipped
	Reason     string             `json:"reason,omitempty"`
	WorkerID   string             `json:"worker_id"`
	StartedAt  time.Time          `json:"started_at"`
	FinishedAt time.Time          `json:"finished_at"`
	Summary    string             `json:"summary"`
	Error      string             `json:"error"`
	CostUSD    float64            `json:"cost_usd"`
	Findings   []AutopilotFinding `json:"findings"`
	Tasks      []AutopilotTask    `json:"tasks,omitempty"`
	LeaseUntil time.Time          `json:"lease_until"`
}

// AutopilotClaim is handed to the worker when it claims a cycle.
type AutopilotClaim struct {
	Cycle  *AutopilotCycle `json:"cycle"`
	Max    int             `json:"max"`    // findings the agent may return
	Recent []string        `json:"recent"` // titles already open/created/rejected (dedupe)
}

// AutopilotResult is reported by the worker at the end of a cycle.
type AutopilotResult struct {
	Error    string             `json:"error,omitempty"`
	Summary  string             `json:"summary"`
	Findings []AutopilotFinding `json:"findings"`
	CostUSD  float64            `json:"cost_usd"`
	Usage    *model.Usage       `json:"usage,omitempty"`
	Calls    []UsageRecord      `json:"calls,omitempty"`
}

// AutopilotStatus is the dashboard/CLI view of a project's autopilot.
type AutopilotStatus struct {
	Project      string                 `json:"project"`
	Enabled      bool                   `json:"enabled"`
	Paused       bool                   `json:"paused"`
	PausedReason string                 `json:"paused_reason,omitempty"`
	RunNow       bool                   `json:"run_now"`
	Due          bool                   `json:"due"`
	Reason       string                 `json:"reason,omitempty"` // why it is not due
	Detail       string                 `json:"detail,omitempty"`
	NextAt       *time.Time             `json:"next_at,omitempty"`
	Usage        *model.Usage           `json:"usage,omitempty"`
	UsagePct     float64                `json:"usage_pct"`    // effective % used by the guard
	QuotaSource  string                 `json:"quota_source"` // subscription | budget | unknown
	CostToday    float64                `json:"cost_today"`   // USD spent in the last 24h
	Active       int                    `json:"active"`       // autopilot tasks not finished
	Today        int                    `json:"today"`        // autopilot tasks created in the last 24h
	Limits       config.AutopilotLimits `json:"limits"`
	YAMLLimits   config.AutopilotLimits `json:"yaml_limits"`
	Sources      map[string]string      `json:"sources"` // limit -> yaml | override
	Cycles       []*AutopilotCycle      `json:"cycles"`
}

// Attachment is an image pasted in the dashboard (briefing or answers),
// referenced in text as `![name](attachment:<id>)`.
type Attachment struct {
	ID        string    `json:"id"`
	Project   string    `json:"project"`
	Name      string    `json:"name"`
	Mime      string    `json:"mime"`
	Size      int64     `json:"size"`
	Ref       string    `json:"ref,omitempty"` // markdown to insert in the text
	CreatedAt time.Time `json:"created_at"`
}

// UsageRecord is one agent call's consumption for one model: tokens and the
// provider's API-price estimate. A run or autopilot cycle sends them as the
// calls finish; ID makes a resend idempotent. Measured is false when the
// provider reports no usage (provider=command): the call happened, but its
// tokens and price are unknown, which is not the same as $0.
type UsageRecord struct {
	ID               string    `json:"id"`
	Step             string    `json:"step,omitempty"`
	Provider         string    `json:"provider"`
	Model            string    `json:"model,omitempty"`
	InputTokens      int64     `json:"input_tokens"`
	OutputTokens     int64     `json:"output_tokens"`
	CacheReadTokens  int64     `json:"cache_read_tokens"`
	CacheWriteTokens int64     `json:"cache_write_tokens"`
	CostUSD          float64   `json:"cost_usd"`
	Measured         bool      `json:"measured"`
	At               time.Time `json:"at"`
}

// UsageReport is the dashboard/CLI usage report for a date range (GET /api/usage).
// Amounts are API-price estimates: on a subscription nothing is billed per
// call, so Subscriptions sets them against the fee prorated to the range.
type UsageReport struct {
	From     time.Time `json:"from"`
	To       time.Time `json:"to"`
	TZ       string    `json:"tz"`
	Bucket   string    `json:"bucket"` // day | week
	Total    UsageSum  `json:"total"`
	Previous UsageSum  `json:"previous"` // same-length range right before From
	// Breakdowns, each sorted by cost then tokens, descending. Projects,
	// Workers and Providers each ignore their own filter (the selected item
	// is listed with its alternatives); Steps, Series and Tasks use them all.
	Projects  []UsageGroup `json:"projects"`
	Workers   []UsageGroup `json:"workers"`
	Providers []UsageGroup `json:"providers"` // key "provider/model"
	Steps     []UsageGroup `json:"steps"`
	Series    []UsagePoint `json:"series"`
	Tasks     []UsageTask  `json:"tasks"`
	// Subscriptions lists each subscription that has a monthly fee, with the
	// fee prorated to the range and the API-price usage of its projects.
	Subscriptions []UsageSubscription `json:"subscriptions"`
	// Filter options: every value seen in the range, unfiltered.
	Options UsageOptions `json:"options"`
}

// UsageSum totals a set of records. Unmeasured counts records whose provider
// reported nothing; Legacy counts runs/cycles from before per-call capture,
// which carry a cost but no tokens.
type UsageSum struct {
	CostUSD          float64 `json:"cost_usd"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	Runs             int     `json:"runs"`
	Cycles           int     `json:"cycles"`
	Unmeasured       int     `json:"unmeasured"`
	Legacy           int     `json:"legacy"`
}

type UsageGroup struct {
	Key   string `json:"key"`
	Label string `json:"label,omitempty"`
	UsageSum
}

type UsagePoint struct {
	Start time.Time `json:"start"`
	UsageSum
}

type UsageTask struct {
	RunID     string       `json:"run_id,omitempty"`
	CycleID   string       `json:"cycle_id,omitempty"` // autopilot cycle (no task)
	Project   string       `json:"project"`
	TaskKey   string       `json:"task_key,omitempty"`
	TaskTitle string       `json:"task_title,omitempty"`
	Status    string       `json:"status"`
	Workers   []string     `json:"workers"`
	Steps     []UsageGroup `json:"steps"`
	At        time.Time    `json:"at"` // last usage in range
	UsageSum
}

type UsageSubscription struct {
	ID         string   `json:"id"`
	Projects   []string `json:"projects"`
	MonthlyUSD float64  `json:"monthly_usd"`
	FeeUSD     float64  `json:"fee_usd"` // MonthlyUSD prorated to the range
	CostUSD    float64  `json:"cost_usd"`
}

type UsageOptions struct {
	Projects  []string `json:"projects"`
	Workers   []string `json:"workers"`
	Providers []string `json:"providers"`
}

// Queue is a parent task whose sub-tasks run in dependency order (see
// package queue for the state machine). The server owns the state; the
// tracker supplies the sub-tasks and their "blocked by" relations.
type Queue struct {
	ID          string       `json:"id"`
	Project     string       `json:"project"`
	ParentKey   string       `json:"parent_key"`
	ParentTitle string       `json:"parent_title"`
	ParentURL   string       `json:"parent_url"`
	ParentRun   string       `json:"parent_run,omitempty"` // run that proposed it ("" when adopted)
	State       string       `json:"state"`                // proposed | active | paused | stalled | done | cancelled
	Problem     string       `json:"problem,omitempty"`
	CreatedAt   time.Time    `json:"created_at"`
	UpdatedAt   time.Time    `json:"updated_at"`
	SyncedAt    *time.Time   `json:"synced_at,omitempty"` // last tracker read
	Items       []QueueItem  `json:"items"`
	Events      []QueueEvent `json:"events,omitempty"`
}

// QueueItem is one sub-task of a queue.
type QueueItem struct {
	Key          string   `json:"key"`
	Title        string   `json:"title"`
	URL          string   `json:"url"`
	Position     int      `json:"position"`
	State        string   `json:"state"` // waiting | held | ready | running | done | failed | skipped | removed
	BlockedBy    []string `json:"blocked_by"`
	OpenExternal []string `json:"open_external,omitempty"`
	Held         bool     `json:"held,omitempty"`
	Closed       bool     `json:"closed,omitempty"`
	RunID        string   `json:"run_id,omitempty"`
	// The linked run, for the dashboard (empty without a run).
	RunStatus  string `json:"run_status,omitempty"`
	RunStep    string `json:"run_step,omitempty"`
	RunWaiting string `json:"run_waiting,omitempty"`
	RunPR      string `json:"run_pr,omitempty"`
}

// QueueEvent is one recorded state change of a queue or of one of its items.
type QueueEvent struct {
	ID     int64     `json:"id"`
	TS     time.Time `json:"ts"`
	Item   string    `json:"item,omitempty"` // "" = the queue itself
	From   string    `json:"from"`
	To     string    `json:"to"`
	Reason string    `json:"reason"`
}

// QueueRef ties a run to the queue it belongs to (as an item) or proposed
// (as the parent).
type QueueRef struct {
	ID        string `json:"id"`
	ParentKey string `json:"parent_key"`
	State     string `json:"state"`
	Parent    bool   `json:"parent,omitempty"`
	Position  int    `json:"position,omitempty"`
	Total     int    `json:"total"`
	Done      int    `json:"done"`
}

// QueueTarget is an open queue whose parent a worker must read.
type QueueTarget struct {
	ID        string `json:"id"`
	ParentKey string `json:"parent_key"`
}

// QueueSnapshot is a worker's read of a queue parent's sub-tasks.
type QueueSnapshot struct {
	Parent   model.Task    `json:"parent"`
	Children []model.Child `json:"children"`
}

// QueueCreate adopts a parent task as a queue (POST /api/queues).
type QueueCreate struct {
	Project   string `json:"project"`
	ParentKey string `json:"parent_key"`
}

// QueueAction is an operator action on a queue.
type QueueAction struct {
	Reason string `json:"reason,omitempty"`
}

// Push device registrations (POST /api/devices).
const (
	DevicePlatformIOS   = "ios"
	DevicePlatformMacOS = "macos"

	DeviceEnvSandbox    = "sandbox"
	DeviceEnvProduction = "production"

	DeviceKindDevice       = "device"       // APNs device token (alert pushes)
	DeviceKindLiveActivity = "liveactivity" // update token of one run's Live Activity
	DeviceKindPushToStart  = "pushtostart"  // push-to-start token for Live Activities
)

// DeviceRegistration is the body of POST /api/devices.
type DeviceRegistration struct {
	Token       string `json:"token"`
	Platform    string `json:"platform"`
	Environment string `json:"environment"`
	BundleID    string `json:"bundle_id"`
	Kind        string `json:"kind,omitempty"`   // default device
	RunID       string `json:"run_id,omitempty"` // only with kind=liveactivity
	// PreviousToken is the Live Activity token this one replaces (the
	// activity got a new token): deleted if it belongs to the same run, and
	// the new token keeps its created_at. Only with kind=liveactivity.
	PreviousToken string `json:"previous_token,omitempty"`
}
