# Project configs from an external source

## Projects from an external source

The `projects/<id>/` directories (project.yaml, workflow.yaml, prompts/) can live outside
this repo and the host: in a **git repository** or in a **.tar.gz/.zip file
served over HTTPS**. One source per server, in `server.yaml`, added to the local
`projects_dir`:

```yaml
# server.yaml
projects_source:
  type: git                  # git | archive
  url: https://github.com/<owner>/<configs>.git   # https://, ssh:// or git@host:org/repo.git
  ref: main                  # git only: branch or tag (default main)
  path: projects             # subdirectory with one dir per project (default ".")
  interval: 1m               # default 1m, minimum 15s
  timeout: 60s               # per sync (default 60s)
  auth:                      # optional (public repo / pre-signed URL)
    token: osenv:DROVER_PROJECTS_TOKEN   # osenv:/file: ref, like admin_token
    username: x-access-token                    # git https (default)
```

- The server syncs every `interval` into `<data_dir>/projects-source/`
  (it only writes to `data_dir`; `/projects` can stay read-only) and the 15s
  loop re-reads the projects as usual. Workers receive the new bundle on the next
  heartbeat — they never access the source.
- **Refresh now**: a button on the "Origem dos projetos" (Projects source) card of the
  **Projetos** (Projects) page, `drover projects --refresh` or
  `POST /api/projects/refresh` (admin). It syncs and reloads immediately and
  returns the status; `GET /api/projects/source` shows the same status (type,
  URL without credential or query, ref, version, last sync, last change,
  last error). `drover projects` has the ORIGEM (origin) column
  (`local`/`git`/`archive`) and the dashboard has a badge on each project.
- **Same id in both places**: the local one wins; the conflict shows up on the card,
  on the project and in the CLI (and becomes an error report if it persists for
  `config_grace`).
- **Failures** (network, 401/403, nonexistent ref, corrupted file, missing `path`,
  limit exceeded): the last good version stays in use, the error
  shows up on the card and in the CLI and becomes a report (`error_reports`, operation
  `projects_source`) if it persists for `config_grace`. If the first sync
  fails, the server comes up with only the local projects. An invalid project in a
  commit stays on its last good version on its own; the others update.
- **git**: shallow clone of the `ref` (`--depth 1`) and then `fetch` + `reset --hard`
  (force-push works). If `url`/`ref` changed in server.yaml: it clones again on
  restart. Corrupted checkout: it clones again.
- **archive**: `GET` with `If-None-Match`/`If-Modified-Since` (a 304 does
  nothing), format detected from the bytes (gzip or zip), a single top-level
  directory (the `owner-repo-sha/` of the GitHub tarball) is stripped on its own. It refuses
  absolute paths or paths with `..`, ignores symlinks, hard links and devices, and
  has limits of 50 MB downloaded, 100 MB extracted and 10,000 entries. The version
  is the ETag or the short sha256 of the file.

**Authentication**

| Source | How | Fields |
|---|---|---|
| git https | in-memory `GIT_ASKPASS` (the binary itself) | `token`; `username` (default `x-access-token`, works for GitHub PATs; Bitbucket: `x-token-auth` or the app password user) |
| git ssh | `ssh -i <ssh_key> -o IdentitiesOnly=yes -o UserKnownHostsFile=<known_hosts> -o StrictHostKeyChecking=yes` | `ssh_key` (chmod 600) and `known_hosts`, both required; no `token`/`username` |
| archive | header `<header>: <scheme> <token>` (default `Authorization: Bearer`); with `username`, Basic `username:token` | `token`, `header`, `scheme` (`""` = raw token), `username` |
| no auth | public repo or pre-signed URL (S3) | — |

The credential belongs to the server (like `admin_token`), not to a project: the control
plane still does not see project secrets. It is re-read from the ref on every sync
(token rotation in a `file:` without restart) and never goes into a remote URL,
`.git/config`, argv, logs, errors, API or events; git/HTTP errors go through
a mask. Git runs with a clean env (its own `HOME`, no system/global config,
no prompt). The credential only goes over `https://` (`http://` only without
auth and on loopback), and a redirect to another host drops the auth
header (the GitHub tarball redirects to `codeload.github.com` with a signed
URL). A ref that does not resolve, an unreadable or too-open ssh key and
incoherent fields make startup fail with a message that omits the value.

**Examples**

```yaml
# GitHub, private repo over https (fine-grained PAT with only Contents: read)
projects_source: {type: git, url: https://github.com/acme/configs.git, path: projects,
  auth: {token: osenv:DROVER_PROJECTS_TOKEN}}

# Bitbucket (repo access token)
projects_source: {type: git, url: https://bitbucket.org/acme/configs.git,
  auth: {token: osenv:DROVER_PROJECTS_TOKEN, username: x-token-auth}}

# git over ssh with a deploy key
projects_source: {type: git, url: git@github.com:acme/configs.git, ref: v3,
  auth: {ssh_key: /config/projects_deploy_key, known_hosts: /config/known_hosts}}

# GitHub API tarball
projects_source: {type: archive, url: https://api.github.com/repos/acme/configs/tarball/main, path: projects,
  auth: {token: osenv:DROVER_PROJECTS_TOKEN}}

# GitLab (API archive with PRIVATE-TOKEN)
projects_source: {type: archive, url: "https://gitlab.com/api/v4/projects/123/repository/archive.tar.gz?sha=main",
  auth: {token: osenv:DROVER_PROJECTS_TOKEN, header: PRIVATE-TOKEN, scheme: ""}}

# S3 / any host with a pre-signed URL (renew the URL before it expires: an expired one becomes a visible 403)
projects_source: {type: archive, url: "https://bucket.s3.amazonaws.com/configs.zip?X-Amz-Signature=..."}
```

**Deploy key and known_hosts** (git ssh):

```bash
ssh-keygen -t ed25519 -N '' -C drover-configs -f projects_deploy_key
# GitHub: Settings → Deploy keys → Add (paste projects_deploy_key.pub, without write access)
ssh-keyscan -t ed25519 github.com > known_hosts     # check the fingerprint against the one published by the host
chmod 600 projects_deploy_key
# Docker: mount both in /config (see deploy/docker/compose.yaml) owned by uid 10001
```

**Configs repo CI**: run `drover validate <dir>` on every PR
so an invalid config never reaches the synced `ref`.

**Security.** Whoever publishes to the source controls the agents' prompts and
commands — the same power as whoever commits to `projects/` today. Use a protected
branch (mandatory review) on the `ref` and a read-only token.

**Rate limit.** The GitHub API tarball with ETag saves requests (304), but each
200 counts toward the REST API limit: with `interval: 1m` that is up to 60 per hour. `git
fetch` does not use the REST API.
