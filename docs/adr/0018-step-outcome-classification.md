# 18. Step outcomes: work failures, environment failures and drover errors

- Status: accepted
- Date: 2026-12-15

## Context

A step can end badly for three reasons: the work is wrong (CI red, agent
blocked, step timeout), the host or network is broken, or drover has a bug.
Sending all of them to `on_failure` fix agents wastes visits on problems an agent
cannot fix, and reporting work failures as internal errors hides real bugs.
Agents also produce results that look like success but are not, such as an empty
`no_code` or a progress note at the deadline. Agents may end a turn while a
background task (a long test run) keeps going; the CLI stays alive and wakes the
agent later, and a silence timeout used to kill such runs mid-test. Hosts may run
with a non-English locale, while classification matches English message text.

## Decision

- `stepFailure` (built with `failf`, `blockedf`, `envf`) marks an expected
  failure. Anything else is a drover error, reported as `FailureInternal`.
- `isTransient` matches `transientPatterns` (net/http, git, curl) and
  deliberately excludes credential errors, server refusals and TLS certificate
  errors. `runStep` retries transient errors, then turns them into `envf`
  failures: never routed to fix steps, resumable at that step. Best-effort
  steps still continue.
- Setup commands that fail in `materialize` are step failures.
- `ClaudeCode.Run` has no silence timeout. If the step deadline hits while the
  last message was a `result` (`resultLast`), that result is kept and
  `Result.KeptAtDeadline` is set. New assistant output after a result clears
  `resultLast`, so a later deadline is `agent.ErrTimeout`.
- `ErrTimeout` is a failure of the work, not a bug. An agent result kept at the
  deadline without JSON is treated as a timeout, with no repair turn.
- `agent.QuotaError` is neither a work failure nor a bug; it leads to a quota
  wait ([ADR 20](0020-agent-slots-quota-waits-and-host-locks.md)).
- `no_code` passes only after `checkNoCode` verifies it. `extractJSON`
  decodes from the opening brace, because values contain code fences.
- `sh` steps kill the whole process group on timeout. Exit 0 with a child still
  holding the pipes is success.
- `workspace.NewGit` runs git through `unlocalized`: it sets
  `LC_MESSAGES=C`, removes `LC_ALL` and `LANGUAGE` (both override
  `LC_MESSAGES`), moves the charset from `LC_ALL` to `LC_CTYPE` when that is
  unset, and keeps `LANG`. `LC_ALL=C` is not used because it would reach hooks
  and break UTF-8.
- An invalid `os:` label is a task failure (`FailureTask`), not a drover bug.

## Consequences

- Fix agents only see failures they can act on, and network outages stop the
  run resumably instead of burning `max_visits`.
- New error strings from git, curl or GitHub must be added to
  `transientPatterns` deliberately.
- Agents cannot fake completion with `no_code` or a stalled turn, and long
  background tasks can finish.
- Anyone adding locale variables to the git environment must keep `LC_ALL` and
  `LANGUAGE` out of it.
