# 4. Project config reload, last good bundle and server-side settings

- Status: accepted
- Date: 2026-12-15

## Context

Project configs come from `projects_dir` and an optional external source
([ADR 6](0006-external-projects-source.md)). Operators also override some
values (hosts, AI model, ping, quota, intake, ingest, autopilot limits, external
writes, skills, MCP servers) from the dashboard or `drover projects --set`;
those are stored in SQLite. Worker hosts can add their own skills and MCP
servers (`agent.Extras`), and operators override `worker.yaml` values the same
way.

Workers only receive the project bundle, and both sides must compute the same
effective config. Files can be briefly invalid, for example after a `git pull`
of a config that the not-yet-rebuilt binary doesn't understand.

## Decision

Reloading:

- `reloadProjects`, `reloadProject`, `loadProject`, `trackConflicts` and
  `trackSubscriptionFees` run under `Server.reloadMu`, which also guards
  `projSig` and the `conflicts` and `feeReports` grace trackers. It is separate from `Server.mu`, which guards `projects`.
- `projectRoots` lists `projects_dir` first: when an id exists in both places
  the local copy wins, and the conflict is shown (`ProjectInfo.Conflict`,
  `ProjectsSourceStatus.Conflicts`).
- If the source directory disappears, the projects already loaded from it are
  kept.
- An invalid project keeps serving its last good bundle; its `base` becomes nil
  (`ProjectInfo.Effective` is nil while the config is invalid). The error is
  reported only after `configGrace`.

Server-side settings:

- `effectiveBundle` injects the settings into the bundle as the reserved file
  `config.SettingsFile` (`project.settings.json`), so they change the bundle
  `Version` and workers refetch. `config.LoadBundle` ignores a file of that
  name on disk, warning once per process (`warnedSettingsFile`) because
  projects reload every few seconds.
- `ProjectSettings.Canonical` strips `Version` and `UpdatedAt` and relies on
  `encoding/json` sorting map keys, so the bundle hash changes only when values
  do.
- `ProjectSettings.Normalize` copies `AISettings` before clearing sub-blocks,
  so normalizing a copy never mutates the caller's value.
- `ProjectInfo` exposes `Settings`, `Base` (project.yaml alone) and `Effective`.
- `setProjectKey` seeds `ExternalWrites` from the project.yaml block before
  setting one `external_writes.<kind>` key, because the override is stored as a
  whole map; starting from an empty map would turn every other kind off.
  `external_writes=yaml` drops the override.
- Precedence for MCP servers (`agent.New`, `ProjectSettings.applyTo`) and skills
  (`agent.mergeSkills`) is host extras, then project.yaml, then dashboard settings.
- `installSkills` records what it wrote in `.drover-managed.json` and never
  overwrites or deletes a skill it did not write. Skill descriptions are
  JSON-encoded so the frontmatter is valid YAML.

Worker settings:

- `WorkerSettings` comes in every heartbeat response and is applied without a
  restart ([ADR 3](0003-backward-compatible-wire-protocol.md) covers nil
  fields). Skills and MCP servers from it are added on top of the project's
  own.

## Consequences

- Workers keep running on the last valid config through transient breakage,
  and operators are not alerted for it.
- Code that touches the `reloadMu` fields without holding it races with
  reloads.
- Changing hashing, key order or precedence makes server and worker config
  diverge silently.
- Users' own skills in the Claude config dir are never touched.
