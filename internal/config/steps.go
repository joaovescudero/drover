package config

const (
	StepTypeLog               = "log"
	StepTypeSet               = "set"
	StepTypeWorkspacePrepare  = "workspace.prepare"
	StepTypeAgent             = "agent"
	StepTypeShell             = "shell"
	StepTypeGitCommitPush     = "git.commit_push"
	StepTypeGitSyncBase       = "git.sync_base"
	StepTypeApproval          = "approval"
	StepTypeAsk               = "ask"
	StepTypeTaskUpdate        = "task.update"
	StepTypeConfluenceSearch  = "confluence.search"
	StepTypeTrackerTransition = "tracker.transition"
	StepTypeTrackerComment    = "tracker.comment"
	StepTypeVCSOpenPR         = "vcs.open_pr"
	StepTypeVCSWaitChecks     = "vcs.wait_checks"
	StepTypeVCSWaitReview     = "vcs.wait_review"
	StepTypeVCSComment        = "vcs.comment"
	StepTypeVCSReplyComments  = "vcs.reply_comments"
	StepTypeVCSMerge          = "vcs.merge"
	StepTypeQueuePropose      = "queue.propose"
)

var KnownStepTypes = map[string]bool{
	StepTypeLog: true, StepTypeSet: true, StepTypeWorkspacePrepare: true, StepTypeAgent: true,
	StepTypeShell: true, StepTypeGitCommitPush: true, StepTypeGitSyncBase: true,
	StepTypeApproval: true, StepTypeAsk: true, StepTypeTaskUpdate: true, StepTypeConfluenceSearch: true,
	StepTypeTrackerTransition: true, StepTypeTrackerComment: true,
	StepTypeVCSOpenPR: true, StepTypeVCSWaitChecks: true, StepTypeVCSWaitReview: true,
	StepTypeVCSComment: true, StepTypeVCSReplyComments: true, StepTypeVCSMerge: true,
	StepTypeQueuePropose: true,
}

var BundleFileKeys = []string{WithPromptFile, WithBodyFile}

const (
	WithPromptFile = "prompt_file"
	WithBodyFile   = "body_file"
	WithChangesTo  = "changes_to"
	WithOnConflict = "on_conflict"
	WithOnChecks   = "on_checks"
)
