# 28. Credentials stay out of URLs, logs and errors

- Status: accepted
- Date: 2026-12-15

## Context

drover holds PATs, Atlassian tokens, worker tokens and APNs device tokens. Its
error strings reach logs, the dashboard, error reports and agent prompts. Go's
`*url.Error` embeds the full request URL, and `strings.NewReplacer` picks the
first match by argument order, not by length.

## Decision

- Credentials travel only in headers set by an `auth` function
  (`httpapi.Client` with `Options.Auth`, used by tracker and vcs adapters),
  which never appears in errors. New
  adapters authenticate through headers, never query strings.
- `vcs.Provider.CloneURL` returns a URL without credentials; git receives
  `GitCredentials` through askpass.
- Errors carry only paths. `httpapi.safePath` drops the host, userinfo and
  query; `httpapi.scrubURLError` and the APNs client unwrap `*url.Error` (the
  APNs URL contains the device token).
- Only `tokenPrefix` of a device token is logged.
- `GitHubIssues.createWithGH` runs `gh` with an environment built from scratch
  (temporary `HOME` and `GH_CONFIG_DIR`, `GH_TOKEN`). `GitHubIssues.token` is
  never logged, and `stderrTail` masks it in `gh`'s stderr
  (`secrets.Mask(stderr, token)`).
- `Worker.redactFor` masks the project's secrets, the worker token and
  `Authorization` headers in everything that leaves the host: error and warning
  events, final messages and error reports.
- `Resolver.Redact` masks the secrets-file values and every `file:`/`osenv:`
  value it resolved, through `secrets.Mask`. `Mask` skips values under 6
  characters, finds every occurrence of every other value in the original
  input, including overlapping occurrences of the same value, merges the
  overlapping `[start, end)` intervals and writes `***` once per merged span.
  No character of a secret survives, whatever the overlaps between secrets. It
  does not use `strings.NewReplacer`, which picks the first match by argument
  order and could expose the tail of a longer secret, nor sequential
  `strings.ReplaceAll`, which leaks the part of a secret that overlaps one
  already masked. The list is rebuilt on every call because `NewStatic` shares
  the caller's map.
- The projects source has its own credential rules
  ([ADR 6](0006-external-projects-source.md)).

## Consequences

- Debugging shows paths, not full URLs.
- New outbound paths must go through redaction, and adapters must not wrap raw
  `*url.Error`s that might hold secrets.
