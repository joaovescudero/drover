# 21. Branch and base policy: rebase only before the first push, then merge

- Status: accepted
- Date: 2026-12-15

## Context

Agents must not rewrite pushed history, yet the base branch moves while they
work. A stale first push makes the PR revert base commits, and GitHub refuses
tokens without the `workflow` scope when those commits touch
`.github/workflows`. An agent can start a rebase past a `Bash(git rebase:*)`
deny rule and then be denied `--continue`/`--abort`, leaving a detached HEAD
(initech #2188). Some changes must go to a release branch instead of `main`.

## Decision

- `rebaseBeforeFirstPush` rebases onto `origin/<base>` only while the branch
  is not on origin (`git ls-remote --exit-code` returns 2). A conflicting
  rebase is aborted and the branch pushed as is.
- After the first push, `git.sync_base` (`stepSyncBase`) only merges
  `origin/<base>`; there is no force push. Conflicts are left mid-merge for an
  agent and concluded by `git.commit_push`.
- `abortStuckRebase` runs before git steps to undo rebases an agent started.
- `moveToBase` changes the run's base, either because an agent asked for it
  (`set_base`) or because a developer retargeted the PR on the host
  (`followPRBase`). It replays only the run's own commits on the new base,
  force-pushes with `--force-with-lease` against the observed SHA and
  retargets the PR. A conflicting replay falls back to `mergeIntoBase`: a
  clean merge is pushed at once when the branch is on origin (`pushOnNewBase`)
  so CI runs on the new base; a conflicting merge is aborted and left to
  `git.sync_base`.
- Only the repo's `base_branch`/`base_branches` are allowed as bases.

## Consequences

- PR history is stable after the first push, and reviewers' comments stay
  anchored.
- Retargeting a PR in the host's UI is a supported control.
- A base move may force-push once, guarded by a lease.
