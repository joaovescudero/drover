# 23. Code-host adapters and GitHub behaviours

- Status: accepted
- Date: 2026-12-15

## Context

drover must work in organizations where nobody can install a GitHub App, an
OAuth app or a webhook. GitHub, GitHub Enterprise Server and Bitbucket Cloud each
have API gaps and quirks. Several GitHub timing behaviours made runs loop or
fail:

- Mergeability is computed asynchronously and can report the previous head's
  conflict right after a push (initech #2182/#2183).
- Merges are refused with 409 "Head branch was modified" or 405 "Required
  status check ... is expected" moments after a push (runs
  261209-f21c267a2c9b, 261209-a26e5eb5e147). Routing those to `sync` burned
  `max_visits`.
- Pushing a new ref is refused for a missing `workflow` scope when the base
  changed a workflow file since the branch was cut, because GitHub compares a
  new ref with the default branch.

## Decision

Adapters (`vcs.Provider`):

- Authenticate with a personal or access token and poll; no apps, no webhooks.
- `httpapi.Client` with `Options.ETagCache` (`httpapi.NewGitHub`, and
  Bitbucket too) caches GETs by ETag, because 304 answers do not count
  against GitHub's rate limit.
- `aggregateChecks` treats a missing or `stale` conclusion as pending, never
  as success. `GitHub.Merge` sends the checked head SHA, so GitHub refuses if
  the head moved.
- GitHub quirks: GHES GraphQL lives at `/api/graphql`; only `GET /pulls/{n}`
  fills `mergeable_state` ("dirty" means conflicts, and GitHub then runs no
  `pull_request` CI, which `PullRequest.Conflicts` records so the checks step
  does not wait for checks that never come); an Actions check-run id equals
  its job id; job logs redirect to blob storage, and `net/http` drops
  `Authorization` across hosts; resolving review threads is GraphQL-only.
- Bitbucket quirks: there are no review objects (they are derived from
  participants), `PUT` needs the title, and access tokens use
  `x-token-auth`/Bearer.
- Thread resolution in `Reply` and `jobLogTail` are best-effort; a `Reply`
  retry cannot post twice.

Engine:

- `stepWaitChecks` counts a conflict only for the pushed head, and only when
  two consecutive polls see it.
- `stepMerge` with `on_checks` jumps back to the checks step on
  `vcs.ErrHeadMoved` (head only: "Base branch was modified" is not a head move)
  and on `vcs.ErrChecksExpected`, matched with `errors.Is`. Real conflicts still go to `on_failure`.
- `isWorkflowScopeRefusal` detects the scope refusal. For a new branch,
  `pushAfterBaseMerge` merges the base and pushes once more; otherwise the
  push fails as an environment failure.
- Every comment drover posts ends with `Marker` (`<!-- drover -->`), so
  `wait_review` never treats drover's own comments as reviewer feedback.

## Consequences

- Without push events, latency equals the poll interval.
- The string matches are coupled to GitHub's wording and must be revisited when
  it changes; so must the other host assumptions above.
- Removing `Marker` would make the engine answer its own comments.
