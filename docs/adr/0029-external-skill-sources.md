# 29. External skill sources installed by the worker

- Status: accepted
- Date: 2026-12-15

## Context

Skills (`config.Skill`) can be written inline (name, description, body) by the
project settings or by a worker host (`agent.Extras`). Operators also want to
install published skills, either with a command such as
`npx -y skills add o/r -a claude-code -y` or from a public git repository. One
such entry may produce several skills, needs tools that `host_setup` installs,
and must not be fetched again on every run.

## Decision

- A `config.Skill` with `Source` is an external entry. `Name` labels the entry
  (toggle and cache key), `Description` is an optional note and `Body` is
  empty. The installed skills are the ones the source produces.
- `config.SkillSource` is `command` (`run`, `timeout`, default
  `SkillSourceDefaultTimeout` = 5m, allowed 10s–30m) or `git` (`url`, `ref`
  default `main`, relative `path` without `..`). The server validates and
  fills defaults in `config.ValidateExtras` (`SkillSource.validate`), for
  project and worker settings; git URLs must be https, ssh or scp-like,
  without credentials.
- `skillsrc` materializes an entry. It runs the command (or clones the repo)
  in an empty temp dir with a throwaway `HOME` and config dirs, so `-g`
  installs and tool caches never reach the real or the project's `HOME`. It
  collects every subdir holding a `SKILL.md` with the frontmatter `name` and
  `description` Claude Code needs. A symlinked subdir counts only when it
  points inside the temp dir; symlinks, special files and `.git` dirs are
  never copied. Total size is capped by `skillsrc.MaxBytes`.
- The cache is keyed by `skillsrc.Key`, the entry's content: editing any
  field fetches again. A cache dir is valid only after its marker file is
  written, so a crash mid-fetch never counts. Fetches of the same dir are
  serialised inside the worker process. `Prune` removes dirs whose key is no
  longer listed and that were not used for an hour, since an older run may
  still be copying one. Project entries are cached under `Layout.SkillsSrc()`
  (`<workspace root>/skills-src`); host entries under
  `workspace.HostSkillsSrc` (`<data>/host-skills-src`, `Extras.SkillsCache`).
- `agent.New` installs external entries from the cache only; when one is not
  cached it leaves the installed skills alone. The engine's `ensureSkills`
  runs once per `Execute`, after `host_setup` and before the first step,
  fetches what is missing with the steps' `HOME`, and installs everything
  (`agent.SyncSkills`).
- A fetch failure is an `*agent.SkillSourceError`, a host environment failure
  like `host_setup` ([ADR 18](0018-step-outcome-classification.md)): the run
  stops at that step and a retry starts there again, citing the entry and the
  tail of its output.
- Merging: the project's skills win over the host's on a name clash. Between
  entries of the same owner the first in the list wins and the clash is
  warned.
- An installed external skill is a whole tree copied aside and renamed in
  place. A stamp file inside records the cache dir it came from, so the same
  dir is not copied again. A user's own skill dir with the same name is never
  touched ([ADR 4](0004-project-config-and-settings.md)).

## Consequences

- Commands run on worker hosts with the steps' environment; operators who can
  edit skills can run code on workers, the same trust as `host_setup`.
- The first run after an entry changes pays the fetch; later runs copy from
  the cache.
- A source that is down fails runs that are not cached yet, as an environment
  failure that can be retried.
