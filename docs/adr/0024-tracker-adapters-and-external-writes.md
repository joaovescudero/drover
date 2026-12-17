# 24. Tracker adapters, external_writes and attachments

- Status: accepted
- Date: 2026-12-15

## Context

The Jira and GitHub Issues adapters read relations and create issues, including
images. Some projects must not let drover write comments, labels, status or
fields to Jira, GitHub or Bitbucket. Images pasted in the dashboard are
referenced in markdown as `(attachment:<id>)` and must be readable by agents and
the `gh` CLI, and `gh issue create --attach` rewrites image links.

## Decision

`external_writes`:

- `config.ExternalWrites` has `mode: all` (the default) or `internal` (start
  with everything blocked), then per-kind overrides (`task_create`,
  `task_comments`, `task_fields`, `task_labels`, `task_status`,
  `pr_comments`), evaluated by `ExternalWrites.Allow`.
- `tracker.Guard` and `vcs.Guard` enforce it through
  `ExternalWrites.Permit(kind, what, content, rec)`. A blocked write goes to the
  `config.Recorder` and returns success, so the run continues and the content
  stays visible in drover; a blocked `task_create` returns
  `tracker.ErrKeptInternal` instead, and the worker keeps the task internal.
  Reads are never blocked.
- Opening, merging and closing the pull request always pass: without them there
  is no delivery.
- Server-side overrides of the block replace it whole
  ([ADR 4](0004-project-config-and-settings.md)).

Issue creation and reads:

- Creation is best-effort once the issue exists: failures of
  `Jira.uploadAttachments` and partial `gh` failures only warn, so a retry
  never creates a duplicate issue.
- Issues are never deleted. A duplicate created for an ingest whose claim was
  lost is commented and closed instead
  ([ADR 10](0010-worker-api-and-job-delivery.md)); `task_comments` and
  `task_status` still apply to it.
- GitHub's REST API cannot upload images, so `GitHubIssues.createWithGH` uses
  `gh issue create --attach` (detected at run time) and treats a printed URL as
  success even on a non-zero exit.
- GitHub issue comments sort ascending only, so `lastComments` fetches the last
  pages by count.
- Jira's "is blocked by" link carries the blocker as `inwardIssue`.
- `GitHubIssues.Children` drops sub-issues from other repos, because runs only
  work on the tracker's repo.

Attachments:

- `Layout.Attachments` puts downloads in `<project>/attachments/<run>/`,
  outside git checkouts, so they never show in `git status` or commits.
- `attachments.RewriteLinks` replaces each link target with the local path and
  appends a marker (`<!-- drover:attachment:<id> -->`).
  `attachments.IDs` recognizes both forms, so the id survives later rewrites by
  `gh`.

## Consequences

- Blocked writes look successful to callers. Callers must check `Allow` before
  each external write other than PR open, merge and close; a new write kind
  needs a `Write*` constant and an `ExternalWrites` field whose json tag equals
  it (`Allow` finds the field by tag).
- Removing the attachment marker breaks re-materializing attachments after
  `gh` rewrites a body.
