package protocol

import (
	"encoding/json"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/quota"
)

type Run struct {
	ID            string          `json:"id"`
	Project       string          `json:"project"`
	TaskKey       string          `json:"task_key"`
	TaskTitle     string          `json:"task_title"`
	TaskURL       string          `json:"task_url"`
	Repo          string          `json:"repo"`
	Status        string          `json:"status"`
	CurrentStep   string          `json:"current_step"`
	WaitingFor    string          `json:"waiting_for"`
	Message       string          `json:"message"`
	WorkerID      string          `json:"worker_id"`
	Branch        string          `json:"branch"`
	PRURL         string          `json:"pr_url"`
	CostUSD       float64         `json:"cost_usd"`
	Source        string          `json:"source,omitempty"`
	State         json.RawMessage `json:"state,omitempty"`
	StartStep     string          `json:"start_step,omitempty"`
	FailureKind   string          `json:"failure_kind,omitempty"`
	RequiresOS    string          `json:"requires_os,omitempty"`
	OSUnavailable bool            `json:"os_unavailable,omitempty"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
	LeaseUntil    time.Time       `json:"lease_until"`
	ClosedAt      *time.Time      `json:"closed_at,omitempty"`
	CloseStatus   string          `json:"close_status,omitempty"`
	CloseComment  string          `json:"close_comment,omitempty"`
	CloseError    string          `json:"close_error,omitempty"`
	Queue         *QueueRef       `json:"queue,omitempty"`
}

type Event struct {
	ID      int64     `json:"id"`
	RunID   string    `json:"run_id"`
	TS      time.Time `json:"ts"`
	Step    string    `json:"step"`
	Kind    string    `json:"kind"`
	Message string    `json:"message"`
}

type Decision struct {
	RunID    string    `json:"run_id"`
	Key      string    `json:"key"`
	Approved bool      `json:"approved"`
	Comment  string    `json:"comment"`
	Answers  []string  `json:"answers,omitempty"`
	Changes  bool      `json:"changes,omitempty"`
	At       time.Time `json:"at"`
}

type Worker struct {
	ID            string         `json:"id"`
	Hostname      string         `json:"hostname"`
	Projects      []string       `json:"projects"`
	ActiveRuns    []string       `json:"active_runs"`
	Capacity      int            `json:"capacity"`
	Version       string         `json:"version"`
	LastSeen      time.Time      `json:"last_seen"`
	Online        bool           `json:"online"`
	Stats         *HostStats     `json:"stats,omitempty"`
	History       []StatSample   `json:"history,omitempty"`
	Config        *WorkerConfig  `json:"config,omitempty"`
	Base          *WorkerConfig  `json:"base,omitempty"`
	Settings      WorkerSettings `json:"settings"`
	Applied       bool           `json:"applied"`
	OS            string         `json:"os,omitempty"`
	Arch          string         `json:"arch,omitempty"`
	BinarySHA256  string         `json:"binary_sha256,omitempty"`
	Update        *UpdateStatus  `json:"update,omitempty"`
	UpdateForce   bool           `json:"update_force,omitempty"`
	UpdateState   string         `json:"update_state,omitempty"`
	UpdateError   string         `json:"update_error,omitempty"`
	AutoUpdate    bool           `json:"auto_update"`
	ServerVersion string         `json:"server_version,omitempty"`
	ServerSHA256  string         `json:"server_sha256,omitempty"`
	Source        string         `json:"source,omitempty"`
	Revoked       bool           `json:"revoked,omitempty"`
}

const WorkerSourcePaired = "paired"

const (
	WorkerUpdated  = "up_to_date"
	WorkerOutdated = "outdated"
	WorkerPending  = "pending"
	WorkerUpdating = "updating"
	WorkerFailed   = "failed"
	WorkerDisabled = "disabled"
	WorkerNoBinary = "no_binary"
)

const (
	UpdateDownloading = "downloading"
	UpdateDraining    = "draining"
	UpdateApplying    = "applying"
	UpdateFailed      = "failed"
)

const (
	UpdateErrSHA        = "sha_mismatch"
	UpdateErrPermission = "permission"
	UpdateErrDownload   = "download"
	UpdateErrApply      = "apply"
)

type UpdateStatus struct {
	State    string    `json:"state,omitempty"`
	Target   string    `json:"target,omitempty"`
	Force    bool      `json:"force,omitempty"`
	Waiting  int       `json:"waiting,omitempty"`
	Code     string    `json:"code,omitempty"`
	Error    string    `json:"error,omitempty"`
	Path     string    `json:"path,omitempty"`
	Attempts int       `json:"attempts,omitempty"`
	RetryAt  time.Time `json:"retry_at,omitempty"`
}

type WorkerUpdate struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
	Force   bool   `json:"force,omitempty"`
}

type HostStats struct {
	At         time.Time `json:"at"`
	OS         string    `json:"os"`
	Arch       string    `json:"arch"`
	Cores      int       `json:"cores"`
	CPUPct     *float64  `json:"cpu_pct,omitempty"`
	Load1      float64   `json:"load1,omitempty"`
	MemUsed    uint64    `json:"mem_used,omitempty"`
	MemTotal   uint64    `json:"mem_total,omitempty"`
	DiskPath   string    `json:"disk_path,omitempty"`
	DiskUsed   uint64    `json:"disk_used,omitempty"`
	DiskTotal  uint64    `json:"disk_total,omitempty"`
	Battery    *Battery  `json:"battery,omitempty"`
	AgentsBusy int       `json:"agents_busy"`
	Uptime     int64     `json:"uptime_s,omitempty"`
}

type Battery struct {
	Pct       float64 `json:"pct"`
	Charging  bool    `json:"charging"`
	OnAC      bool    `json:"on_ac"`
	Remaining string  `json:"remaining,omitempty"`
}

type StatSample struct {
	At  time.Time `json:"at"`
	CPU *float64  `json:"cpu,omitempty"`
	Mem float64   `json:"mem"`
}

type WorkerConfig struct {
	Capacity        int      `json:"capacity"`
	AgentSlots      int      `json:"agent_slots"`
	KeepAwake       bool     `json:"keep_awake"`
	AutoUpdate      bool     `json:"auto_update"`
	Projects        []string `json:"projects"`
	Skills          []string `json:"skills,omitempty"`
	MCPServers      []string `json:"mcp_servers,omitempty"`
	SettingsVersion string   `json:"settings_version,omitempty"`
}

type WorkerSettings struct {
	Capacity   *int                        `json:"capacity,omitempty"`
	AgentSlots *int                        `json:"agent_slots,omitempty"`
	KeepAwake  *bool                       `json:"keep_awake,omitempty"`
	AutoUpdate *bool                       `json:"auto_update,omitempty"`
	Projects   *[]string                   `json:"projects,omitempty"`
	Skills     []Skill                     `json:"skills,omitempty"`
	MCPServers map[string]config.MCPServer `json:"mcp_servers,omitempty"`
	Version    string                      `json:"version,omitempty"`
	UpdatedAt  time.Time                   `json:"updated_at,omitempty"`
}

func (s WorkerSettings) Empty() bool {
	return s.Capacity == nil && s.AgentSlots == nil && s.KeepAwake == nil && s.AutoUpdate == nil &&
		s.Projects == nil && len(s.Skills) == 0 && len(s.MCPServers) == 0
}

type Skill = config.Skill

type ProjectSettings = config.ProjectSettings

const HeartbeatInterval = 10 * time.Second

type HeartbeatRequest struct {
	Hostname        string                  `json:"hostname"`
	Projects        []string                `json:"projects"`
	ActiveRuns      []string                `json:"active_runs"`
	Capacity        int                     `json:"capacity"`
	Version         string                  `json:"version"`
	Usage           map[string]*model.Usage `json:"usage,omitempty"`
	AutopilotCycles []string                `json:"autopilot_cycles,omitempty"`
	ActiveIngests   []string                `json:"active_ingests,omitempty"`
	ActiveCloses    []string                `json:"active_closes,omitempty"`
	Stats           *HostStats              `json:"stats,omitempty"`
	Config          *WorkerConfig           `json:"config,omitempty"`
	Base            *WorkerConfig           `json:"base,omitempty"`
	OS              string                  `json:"os,omitempty"`
	Arch            string                  `json:"arch,omitempty"`
	BinarySHA256    string                  `json:"binary_sha256,omitempty"`
	Update          *UpdateStatus           `json:"update,omitempty"`
	Pings           map[string]PingResult   `json:"pings,omitempty"`
}

const (
	PingSent          = "sent"
	PingOK            = "ok"
	PingSkippedActive = "skipped_active"
	PingFailed        = "failed"
	PingMissed        = "missed"
)

type PingResult struct {
	Result string    `json:"result"`
	Detail string    `json:"detail,omitempty"`
	At     time.Time `json:"at"`
}

type PingStatus struct {
	Enabled          bool      `json:"enabled"`
	Times            []string  `json:"times,omitempty"`
	TZ               string    `json:"tz"`
	SkipIfActive     bool      `json:"skip_if_active"`
	Subscription     string    `json:"subscription"`
	LastAt           time.Time `json:"last_at,omitzero"`
	LastSlot         string    `json:"last_slot,omitempty"`
	LastResult       string    `json:"last_result,omitempty"`
	LastDetail       string    `json:"last_detail,omitempty"`
	Next             time.Time `json:"next,omitzero"`
	Pending          bool      `json:"pending,omitempty"`
	FiveHourResetsAt time.Time `json:"five_hour_resets_at,omitzero"`
	FiveHourStatus   string    `json:"five_hour_status,omitempty"`
}

type HeartbeatResponse struct {
	Worker     string                   `json:"worker"`
	Projects   map[string]string        `json:"projects"`
	Intake     []string                 `json:"intake"`
	Ingest     bool                     `json:"ingest"`
	Cancel     []string                 `json:"cancel"`
	Close      bool                     `json:"close,omitempty"`
	Autopilot  []string                 `json:"autopilot,omitempty"`
	UsageProbe []string                 `json:"usage_probe,omitempty"`
	UsagePing  []string                 `json:"usage_ping,omitempty"`
	Settings   *WorkerSettings          `json:"settings,omitempty"`
	Queues     map[string][]QueueTarget `json:"queues,omitempty"`
	Update     *WorkerUpdate            `json:"update,omitempty"`
	Quota      map[string]*quota.State  `json:"quota,omitempty"`
	QuotaSubs  map[string]string        `json:"quota_subs,omitempty"`
	Logins     []LoginJob               `json:"logins,omitempty"`
}

const LeaseLongPoll = 20 * time.Second

type LeaseRequest struct {
	Projects []string `json:"projects"`
	OS       string   `json:"os,omitempty"`
}

type RequeueOSRequest struct {
	RequiresOS string `json:"requires_os"`
	Requeue    *bool  `json:"requeue,omitempty"`
}

type IntakeRequest struct {
	Project string       `json:"project"`
	Tasks   []model.Task `json:"tasks"`
}

type RunUpdate struct {
	Status        string          `json:"status"`
	CurrentStep   string          `json:"current_step"`
	WaitingFor    string          `json:"waiting_for"`
	Message       string          `json:"message"`
	Repo          string          `json:"repo"`
	Branch        string          `json:"branch"`
	PRURL         string          `json:"pr_url"`
	CostUSD       float64         `json:"cost_usd"`
	State         json.RawMessage `json:"state"`
	FailureKind   string          `json:"failure_kind,omitempty"`
	ErrorStep     string          `json:"error_step,omitempty"`
	ErrorStepType string          `json:"error_step_type,omitempty"`
	Calls         []UsageRecord   `json:"calls,omitempty"`
}

const (
	FailureInternal = "internal"
	FailureTask     = "task"
)

const (
	SourceInbox       = "inbox"
	SourceErrorReport = model.OriginErrorReport
	SourceAutopilot   = model.OriginAutopilot
)

const SourceManual = "manual"

const (
	IngestPending    = "pending"
	IngestProcessing = "processing"
	IngestDone       = "done"
	IngestFailed     = "failed"
	IngestRunFailed  = "run_failed"
)

type ProcessErrorKind string

const (
	ProcessErrorProcess ProcessErrorKind = "process"
	ProcessErrorIngest  ProcessErrorKind = "ingest"
)

type ProcessError struct {
	Kind     ProcessErrorKind `json:"kind"`
	Project  string           `json:"project,omitempty"`
	Op       string           `json:"op"`
	IngestID string           `json:"ingest_id,omitempty"`
	Message  string           `json:"message"`
	Count    int              `json:"count"`
	FirstAt  time.Time        `json:"first_at"`
	LastAt   time.Time        `json:"last_at"`
}

type Control struct {
	Cancelled bool                `json:"cancelled"`
	Decisions map[string]Decision `json:"decisions"`
}

type ProjectInfo struct {
	ID                  string               `json:"id"`
	Name                string               `json:"name"`
	Version             string               `json:"version"`
	Error               string               `json:"error,omitempty"`
	Tracker             string               `json:"tracker"`
	Repos               []string             `json:"repos"`
	Hosts               []string             `json:"hosts"`
	Provider            string               `json:"provider"`
	MCPServers          []string             `json:"mcp_servers,omitempty"`
	Workflow            []config.Step        `json:"workflow"`
	Counts              map[string]int       `json:"counts"`
	Ingest              bool                 `json:"ingest"`
	Autopilot           bool                 `json:"autopilot"`
	ExternalWrites      map[string]bool      `json:"external_writes"`
	CloseTransition     string               `json:"close_transition,omitempty"`
	Extra               map[string]string    `json:"extra,omitempty"`
	Settings            ProjectSettings      `json:"settings"`
	Base                *ProjectConfigFields `json:"base,omitempty"`
	Effective           *ProjectConfigFields `json:"effective,omitempty"`
	Ping                *PingStatus          `json:"ping,omitempty"`
	Quota               *quota.State         `json:"quota,omitempty"`
	Source              string               `json:"source,omitempty"`
	Conflict            string               `json:"conflict,omitempty"`
	SubscriptionWarning string               `json:"subscription_warning,omitempty"`
}

const (
	ProjectSourceLocal   = "local"
	ProjectSourceGit     = "git"
	ProjectSourceArchive = "archive"
)

type ProjectsSourceStatus struct {
	Configured   bool      `json:"configured"`
	Type         string    `json:"type,omitempty"`
	URL          string    `json:"url,omitempty"`
	Ref          string    `json:"ref,omitempty"`
	Path         string    `json:"path,omitempty"`
	Interval     string    `json:"interval,omitempty"`
	Version      string    `json:"version,omitempty"`
	LastSyncAt   time.Time `json:"last_sync_at,omitzero"`
	LastOKAt     time.Time `json:"last_ok_at,omitzero"`
	LastChangeAt time.Time `json:"last_change_at,omitzero"`
	LastError    string    `json:"last_error,omitempty"`
	ErrorSince   time.Time `json:"error_since,omitzero"`
	Projects     []string  `json:"projects,omitempty"`
	Conflicts    []string  `json:"conflicts,omitempty"`
}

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

type ProjectAIFields struct {
	Model         string            `json:"model"`
	FallbackModel string            `json:"fallback_model"`
	Timeout       config.Duration   `json:"timeout"`
	Ping          config.PingConfig `json:"ping"`
	Quota         quota.Caps        `json:"quota"`
}

type ProjectIngestFields struct {
	Enabled    bool `json:"enabled"`
	StartRun   bool `json:"start_run"`
	ReviewSpec bool `json:"review_spec"`
}

type ProjectAutopilotFields struct {
	Enabled bool `json:"enabled"`
	config.AutopilotLimits
}

type CreateRunRequest struct {
	Project string `json:"project"`
	TaskKey string `json:"task_key"`
	Repo    string `json:"repo,omitempty"`
	Start   bool   `json:"start"`
}

type RetryRequest struct {
	FromStep string `json:"from_step"`
}

type RetryFailedRequest struct {
	IDs     []string `json:"ids,omitempty"`
	Project string   `json:"project,omitempty"`
	Source  string   `json:"source,omitempty"`
	DryRun  bool     `json:"dry_run,omitempty"`
}

type RetrySkip struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

type RetryFailedResponse struct {
	Retried []string    `json:"retried"`
	Skipped []RetrySkip `json:"skipped"`
	Runs    []*Run      `json:"runs,omitempty"`
}

const MaxRetryFailedIDs = 1000

const WorkerOnlineWindow = 45 * time.Second

type CloseRequest struct {
	Comment string `json:"comment,omitempty"`
	ClosePR *bool  `json:"close_pr,omitempty"`
}

const (
	ClosePending    = "pending"
	CloseProcessing = "processing"
	CloseDone       = "done"
	CloseFailed     = "failed"
	CloseSkipped    = "skipped"
)

type CloseJob struct {
	Run     *Run     `json:"run"`
	ClosePR bool     `json:"close_pr"`
	Done    []string `json:"done,omitempty"`
}

const (
	CloseStepTaskComment = "task_comment"
	CloseStepTransition  = "transition"
	CloseStepPRComment   = "pr_comment"
	CloseStepPRClosed    = "pr_closed"
)

type CloseResult struct {
	OK    bool     `json:"ok"`
	Error string   `json:"error,omitempty"`
	Notes []Note   `json:"notes,omitempty"`
	Done  []string `json:"done,omitempty"`
}

type SetRepoRequest struct {
	Repo string `json:"repo"`
}

type LeaseResponse struct {
	Run  *Run        `json:"run"`
	Task *model.Task `json:"task"`
}

type Ingest struct {
	ID             string    `json:"id"`
	Project        string    `json:"project"`
	Title          string    `json:"title"`
	Briefing       string    `json:"briefing"`
	Labels         []string  `json:"labels"`
	Source         string    `json:"source"`
	Repo           string    `json:"repo,omitempty"`
	TitleAuto      bool      `json:"title_auto,omitempty"`
	InternalKey    string    `json:"internal_key,omitempty"`
	Status         string    `json:"status"`
	WorkerID       string    `json:"worker_id"`
	TaskKey        string    `json:"task_key"`
	TaskURL        string    `json:"task_url"`
	RunID          string    `json:"run_id"`
	Error          string    `json:"error"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	ReportCount    int       `json:"report_count,omitempty"`
	ReportProjects []string  `json:"report_projects,omitempty"`
}

const MaxTitleRunes = 80

type CreateIngestRequest struct {
	Project  string   `json:"project"`
	Title    string   `json:"title"`
	Briefing string   `json:"briefing"`
	Labels   []string `json:"labels"`
}

type IngestResult struct {
	Task  *model.Task   `json:"task,omitempty"`
	Error string        `json:"error,omitempty"`
	Calls []UsageRecord `json:"calls,omitempty"`
}

const (
	CycleRunning = "running"
	CycleDone    = "done"
	CycleFailed  = "failed"
	CycleSkipped = "skipped"
)

const (
	ReasonDisabled     = "disabled"
	ReasonPaused       = "paused"
	ReasonRunning      = "running"
	ReasonWaitingTasks = "waiting_tasks"
	ReasonIdle         = "idle"
	ReasonTaskLimit    = "task_limit"
	ReasonQuota        = "quota"
	ReasonQuotaUnknown = "quota_unknown"
)

type AutopilotFinding struct {
	Title       string `json:"title"`
	Briefing    string `json:"briefing"`
	Category    string `json:"category"`
	Priority    string `json:"priority"`
	Fingerprint string `json:"fingerprint"`
	Repo        string `json:"repo,omitempty"`
	Outcome     string `json:"outcome,omitempty"`
	IngestID    string `json:"ingest_id,omitempty"`
}

const (
	OutcomeCreated   = "created"
	OutcomeDuplicate = "duplicate"
	OutcomeInvalid   = "invalid"
	OutcomeOverLimit = "over_limit"
	OutcomeBlocked   = "blocked"
)

type AutopilotTask struct {
	Title     string `json:"title"`
	IngestID  string `json:"ingest_id"`
	Ingest    string `json:"ingest_status"`
	TaskKey   string `json:"task_key"`
	TaskURL   string `json:"task_url"`
	RunID     string `json:"run_id"`
	RunStatus string `json:"run_status"`
}

type AutopilotCycle struct {
	ID         string             `json:"id"`
	Project    string             `json:"project"`
	Status     string             `json:"status"`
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

type AutopilotClaim struct {
	Cycle  *AutopilotCycle `json:"cycle"`
	Max    int             `json:"max"`
	Recent []string        `json:"recent"`
}

type AutopilotResult struct {
	Error    string             `json:"error,omitempty"`
	Summary  string             `json:"summary"`
	Findings []AutopilotFinding `json:"findings"`
	CostUSD  float64            `json:"cost_usd"`
	Usage    *model.Usage       `json:"usage,omitempty"`
	Calls    []UsageRecord      `json:"calls,omitempty"`
}

type AutopilotStatus struct {
	Project      string                 `json:"project"`
	Enabled      bool                   `json:"enabled"`
	Paused       bool                   `json:"paused"`
	PausedReason string                 `json:"paused_reason,omitempty"`
	RunNow       bool                   `json:"run_now"`
	Due          bool                   `json:"due"`
	Reason       string                 `json:"reason,omitempty"`
	Detail       string                 `json:"detail,omitempty"`
	NextAt       *time.Time             `json:"next_at,omitempty"`
	Usage        *model.Usage           `json:"usage,omitempty"`
	UsagePct     float64                `json:"usage_pct"`
	QuotaSource  string                 `json:"quota_source"`
	CostToday    float64                `json:"cost_today"`
	Active       int                    `json:"active"`
	Today        int                    `json:"today"`
	Limits       config.AutopilotLimits `json:"limits"`
	YAMLLimits   config.AutopilotLimits `json:"yaml_limits"`
	Sources      map[string]string      `json:"sources"`
	Cycles       []*AutopilotCycle      `json:"cycles"`
}

type Attachment struct {
	ID        string    `json:"id"`
	Project   string    `json:"project"`
	Name      string    `json:"name"`
	Mime      string    `json:"mime"`
	Size      int64     `json:"size"`
	Ref       string    `json:"ref,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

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

type UsageReport struct {
	From          time.Time           `json:"from"`
	To            time.Time           `json:"to"`
	TZ            string              `json:"tz"`
	Bucket        string              `json:"bucket"`
	Total         UsageSum            `json:"total"`
	Previous      UsageSum            `json:"previous"`
	Projects      []UsageGroup        `json:"projects"`
	Workers       []UsageGroup        `json:"workers"`
	Providers     []UsageGroup        `json:"providers"`
	Steps         []UsageGroup        `json:"steps"`
	Series        []UsagePoint        `json:"series"`
	Tasks         []UsageTask         `json:"tasks"`
	Subscriptions []UsageSubscription `json:"subscriptions"`
	Options       UsageOptions        `json:"options"`
}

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
	CycleID   string       `json:"cycle_id,omitempty"`
	Project   string       `json:"project"`
	TaskKey   string       `json:"task_key,omitempty"`
	TaskTitle string       `json:"task_title,omitempty"`
	Status    string       `json:"status"`
	Workers   []string     `json:"workers"`
	Steps     []UsageGroup `json:"steps"`
	At        time.Time    `json:"at"`
	UsageSum
}

type UsageSubscription struct {
	ID          string    `json:"id"`
	Projects    []string  `json:"projects"`
	MonthlyUSD  float64   `json:"monthly_usd"`
	FeeUSD      float64   `json:"fee_usd"`
	CostUSD     float64   `json:"cost_usd"`
	FeeConflict []float64 `json:"fee_conflict,omitempty"`
}

type UsageOptions struct {
	Projects  []string `json:"projects"`
	Workers   []string `json:"workers"`
	Providers []string `json:"providers"`
}

type Queue struct {
	ID          string       `json:"id"`
	Project     string       `json:"project"`
	ParentKey   string       `json:"parent_key"`
	ParentTitle string       `json:"parent_title"`
	ParentURL   string       `json:"parent_url"`
	ParentRun   string       `json:"parent_run,omitempty"`
	State       string       `json:"state"`
	Problem     string       `json:"problem,omitempty"`
	CreatedAt   time.Time    `json:"created_at"`
	UpdatedAt   time.Time    `json:"updated_at"`
	SyncedAt    *time.Time   `json:"synced_at,omitempty"`
	Items       []QueueItem  `json:"items"`
	Events      []QueueEvent `json:"events,omitempty"`
}

type QueueItem struct {
	Key          string   `json:"key"`
	Title        string   `json:"title"`
	URL          string   `json:"url"`
	Position     int      `json:"position"`
	State        string   `json:"state"`
	BlockedBy    []string `json:"blocked_by"`
	OpenExternal []string `json:"open_external,omitempty"`
	Held         bool     `json:"held,omitempty"`
	Closed       bool     `json:"closed,omitempty"`
	RunID        string   `json:"run_id,omitempty"`
	RunStatus    string   `json:"run_status,omitempty"`
	RunStep      string   `json:"run_step,omitempty"`
	RunWaiting   string   `json:"run_waiting,omitempty"`
	RunPR        string   `json:"run_pr,omitempty"`
}

type QueueEvent struct {
	ID     int64     `json:"id"`
	TS     time.Time `json:"ts"`
	Item   string    `json:"item,omitempty"`
	From   string    `json:"from"`
	To     string    `json:"to"`
	Reason string    `json:"reason"`
}

type QueueRef struct {
	ID        string `json:"id"`
	ParentKey string `json:"parent_key"`
	State     string `json:"state"`
	Parent    bool   `json:"parent,omitempty"`
	Position  int    `json:"position,omitempty"`
	Total     int    `json:"total"`
	Done      int    `json:"done"`
}

type QueueTarget struct {
	ID        string `json:"id"`
	ParentKey string `json:"parent_key"`
}

type QueueSnapshot struct {
	Parent   model.Task    `json:"parent"`
	Children []model.Child `json:"children"`
}

type QueueCreate struct {
	Project   string `json:"project"`
	ParentKey string `json:"parent_key"`
}

type QueueAction struct {
	Reason string `json:"reason,omitempty"`
}

const (
	DevicePlatformIOS   = "ios"
	DevicePlatformMacOS = "macos"

	DeviceEnvSandbox    = "sandbox"
	DeviceEnvProduction = "production"

	DeviceKindDevice       = "device"
	DeviceKindLiveActivity = "liveactivity"
	DeviceKindPushToStart  = "pushtostart"
)

type DeviceRegistration struct {
	Token         string `json:"token"`
	Platform      string `json:"platform"`
	Environment   string `json:"environment"`
	BundleID      string `json:"bundle_id"`
	Kind          string `json:"kind,omitempty"`
	RunID         string `json:"run_id,omitempty"`
	PreviousToken string `json:"previous_token,omitempty"`
}

type BundleResponse struct {
	Version string            `json:"version"`
	Files   map[string]string `json:"files"`
}

type IntakeResponse struct {
	Created int `json:"created"`
}

type IDResponse struct {
	ID string `json:"id"`
}

type RunDetail struct {
	Run             *Run             `json:"run"`
	Control         Control          `json:"control"`
	ApprovalKey     string           `json:"approval_key"`
	DecisionPending *DecisionPending `json:"decision_pending,omitempty"`
}

type DecisionPending struct {
	Key      string    `json:"key"`
	Approved bool      `json:"approved"`
	Changes  bool      `json:"changes"`
	At       time.Time `json:"at"`
}

type PingQueued struct {
	Queued bool   `json:"queued"`
	Worker string `json:"worker"`
}

const (
	StreamHello          = "hello"
	StreamReset          = "reset"
	StreamProjects       = "projects"
	StreamEvent          = "event"
	StreamRun            = "run"
	StreamQueue          = "queue"
	StreamWorker         = "worker"
	StreamPairing        = "pairing"
	StreamSecretTransfer = "secret_transfer"
	StreamRemoteLogin    = "remote_login"
)

func StepErrorPrefix(stepID string) string { return "step " + stepID + ": " }

type PairingRequest struct {
	WorkerID string   `json:"worker_id"`
	Projects []string `json:"projects"`
	TTL      string   `json:"ttl,omitempty"`
}

type PairingResponse struct {
	ID        string    `json:"id"`
	Code      string    `json:"code"`
	WorkerID  string    `json:"worker_id"`
	Projects  []string  `json:"projects"`
	ExpiresAt time.Time `json:"expires_at"`
}

const (
	PairingPending   = "pending"
	PairingUsed      = "used"
	PairingExpired   = "expired"
	PairingCancelled = "cancelled"
)

type PairingInfo struct {
	ID        string     `json:"id"`
	WorkerID  string     `json:"worker_id"`
	Projects  []string   `json:"projects"`
	Status    string     `json:"status"`
	Attempts  int        `json:"attempts"`
	ExpiresAt time.Time  `json:"expires_at"`
	CreatedAt time.Time  `json:"created_at"`
	UsedAt    *time.Time `json:"used_at,omitempty"`
}

type PairRedeemRequest struct {
	Code     string `json:"code"`
	Hostname string `json:"hostname"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
}

type PairRedeemResponse struct {
	WorkerID string   `json:"worker_id"`
	Token    string   `json:"token"`
	Projects []string `json:"projects"`
}

type SecretTransferRequest struct {
	SrcWorker  string   `json:"src_worker"`
	SrcProject string   `json:"src_project"`
	DstProject string   `json:"dst_project"`
	Keys       []string `json:"keys"`
	Pubkey     string   `json:"pubkey"`
}

const (
	SecretTransferPending   = "pending"
	SecretTransferSent      = "sent"
	SecretTransferDelivered = "delivered"
	SecretTransferExpired   = "expired"
	SecretTransferRejected  = "rejected"
	SecretTransferCancelled = "cancelled"
)

type SecretTransfer struct {
	ID         string    `json:"id"`
	SrcWorker  string    `json:"src_worker"`
	SrcProject string    `json:"src_project"`
	DstWorker  string    `json:"dst_worker"`
	DstProject string    `json:"dst_project"`
	Keys       []string  `json:"keys"`
	Pubkey     string    `json:"pubkey,omitempty"`
	Ciphertext string    `json:"ciphertext,omitempty"`
	Status     string    `json:"status"`
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

func (t SecretTransfer) Final() bool {
	return t.Status != SecretTransferPending && t.Status != SecretTransferSent
}

type SecretTransferPayload struct {
	Ciphertext string `json:"ciphertext"`
}

type SecretTransferAck struct {
	OK bool `json:"ok"`
}

const (
	LoginModeSetupToken = "setup_token"
	LoginModeLogin      = "login"
)

const (
	LoginPending      = "pending"
	LoginStarting     = "starting"
	LoginAwaitingCode = "awaiting_code"
	LoginVerifying    = "verifying"
	LoginSucceeded    = "succeeded"
	LoginFailed       = "failed"
	LoginExpired      = "expired"
	LoginCancelled    = "cancelled"
)

const (
	LoginClaimTimeout = 2 * time.Minute
	LoginTimeout      = 10 * time.Minute
)

func LoginActive(status string) bool {
	switch status {
	case LoginPending, LoginStarting, LoginAwaitingCode, LoginVerifying:
		return true
	}
	return false
}

type LoginJob struct {
	ID      string `json:"id"`
	Project string `json:"project"`
	Mode    string `json:"mode"`
}

type LoginStart struct {
	Mode string `json:"mode,omitempty"`
}

type LoginCreated struct {
	LoginID   string    `json:"login_id"`
	Status    string    `json:"status"`
	ExpiresAt time.Time `json:"expires_at"`
}

type RemoteLogin struct {
	ID        string    `json:"id"`
	Worker    string    `json:"worker"`
	Project   string    `json:"project"`
	Mode      string    `json:"mode"`
	Status    string    `json:"status"`
	URL       string    `json:"url,omitempty"`
	Error     string    `json:"error,omitempty"`
	Warning   string    `json:"warning,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (l RemoteLogin) Final() bool { return !LoginActive(l.Status) }

type LoginURL struct {
	URL string `json:"url"`
}

type LoginCode struct {
	Code string `json:"code"`
}

type LoginPoll struct {
	Status string `json:"status"`
	Code   string `json:"code,omitempty"`
}

type LoginResult struct {
	OK      bool   `json:"ok"`
	Error   string `json:"error_redacted,omitempty"`
	Warning string `json:"warning,omitempty"`
}
