# 6. External projects source

- Status: accepted
- Date: 2026-12-15

## Context

Besides `projects_dir`, project configs can come from a git repository or an
HTTPS archive (`projects_source`). They must update live without disturbing
running work. The source credential is a server secret, and the source content
is untrusted input that the server writes to disk and bundles.

## Decision

Sync:

- Only the server talks to the source; workers still receive bundles.
- A local `projects_dir` project wins over a source project with the same id
  ([ADR 4](0004-project-config-and-settings.md)).
- Each `projSource` splits `fetch` (network, outside `reloadMu`) from the
  `apply` it returns (file swap, under `reloadMu`). Git does `reset --hard` and
  `clean`; the archive source extracts to a temp dir and renames it.
- `syncSource` coalesces concurrent calls. A forced refresh that joined an
  older in-flight sync runs one more.
- `bootSource` syncs at startup only when there is no state on disk, bounded by
  `sourceBootTimeout`; otherwise the server starts with what it has.
- A failed refresh reports `LastError` and keeps the last good version.
  `gitSource` re-clones after `maxFetchFails` failed fetches and swaps only on
  success. Git runs with `WaitDelay` set, because a killed git leaves helpers
  holding its pipes.
- `archivePrefix` strips GitHub's `owner-repo-sha/` directory.
- `removeTemps` matches prefixes on `os.ReadDir` instead of `filepath.Glob`,
  because `data_dir` may contain pattern characters.
- `client.Download` and `drover projects --refresh` use `Client.NoTimeout()`, a
  copy of the `http.Client` with `Timeout=0`, because large downloads and source syncs can exceed the 60 s
  default. Callers must bound them with their context.

Credential and file safety:

- `newSourceManager` resolves the token reference once, so a bad reference
  fails startup. `token` resolves it again on every sync, so a `file:`
  reference can rotate. Errors name the reference, never the value.
- `validate` errors never include the credential or the URL, and
  `ProjectsSourceStatus.URL` never carries credentials or a query string.
- Git runs with an environment built from scratch (`gitSource.env`): no system
  or global config, no prompts, the token only through askpass helper variables
  and never in argv (`gitSource.command`), and `core.symlinks=false` so a
  commit cannot make the bundle read a file from the server.
- `archiveSource.checkRedirect` drops the credential when a redirect leaves
  the host or HTTPS. `net/http` strips only `Authorization` on such redirects,
  not custom headers like `PRIVATE-TOKEN`.
- Download errors unwrap `*url.Error`, since the URL may carry a signed query.
- `extractArchive` keeps only regular files and directories.

## Consequences

- A bad commit or a broken download never replaces the last good version, and
  network latency never holds `reloadMu`.
- Tests assert that the token never reaches argv, config, state, logs, errors
  or the API. New git or HTTP calls to the source must go through these
  helpers.
