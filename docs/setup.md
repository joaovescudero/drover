# Setup

## Setup

```bash
make build                       # bin/drover
bin/drover version        # checks the binary's version
bin/drover token          # generate: admin + 1 per worker
```

**Control plane** (one machine reachable by the workers — use Tailscale or a
TLS proxy in front):

```bash
mkdir -p /srv/drover && cp -r examples/projects examples/server.yaml /srv/drover/
# edit projects/*/project.yaml (Jira sites, repos, hosts) and server.yaml (worker tokens)
export DROVER_ADMIN_TOKEN=...
bin/drover validate /srv/drover/projects
bin/drover server -c /srv/drover/server.yaml
```

The server alone is API-only. For the web dashboard, clone
[drover-ui](https://github.com/joaovescudero/drover-ui) and point `web_dir` in
`server.yaml` at its `web/` folder (relative paths are resolved from
`server.yaml`); then open http://127.0.0.1:7420 and paste the admin token. With
Docker, mount that folder at `/web` (see `deploy/docker/compose.yaml`) and set
`web_dir: /web`.

**Each worker host**:

```bash
cp examples/worker.yaml ~/.drover/worker.yaml       # server, name, projects
echo '<worker token>' > ~/.drover/worker.token && chmod 600 ~/.drover/worker.token

# project secrets (only on this host)
cat > ~/.drover/secrets/acme.env <<'EOF'
JIRA_EMAIL=you@company.com
JIRA_TOKEN=...            # https://id.atlassian.com/manage-profile/security/api-tokens
GITHUB_TOKEN=ghp_...      # PAT with access to the repos
EOF
chmod 600 ~/.drover/secrets/acme.env

# login for THIS company's Claude subscription (stays isolated in <data>/projects/acme/claude)
# -c uses the worker's data_dir and the project's ai.config_dir/ai.binary; without it, ~/.drover
bin/drover login acme -c ~/.drover/worker.yaml
#   or, for a headless host: bin/drover login acme -c ~/.drover/worker.yaml --setup-token
#   and use ai.oauth_token: secret:CLAUDE_OAUTH_TOKEN

bin/drover worker -c ~/.drover/worker.yaml
```

Globex uses `BITBUCKET_EMAIL` + `BITBUCKET_TOKEN` (Atlassian API token with
repository and pull request scopes); Initech uses `GITHUB_TOKEN`.
If the repository has `.github/workflows/`, the GitHub token needs the
`workflow` scope (gh token: `gh auth refresh -h github.com -s workflow`;
fine-grained: "Workflows: write"); without it the push is refused when the branch
changes a workflow.
