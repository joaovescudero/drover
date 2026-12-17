# Setup

## Setup

```bash
make build                       # bin/drover
bin/drover version        # checks the binary's version
bin/drover token          # generate the admin token
```

**Control plane** (one machine reachable by the workers — use Tailscale or a
TLS proxy in front):

```bash
mkdir -p /srv/drover && cp -r examples/projects examples/server.yaml /srv/drover/
# edit projects/*/project.yaml (Jira sites, repos, hosts) and server.yaml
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

**Each worker host**: pair it with a single-use code. On a machine with the
admin token:

```bash
export DROVER_URL=http://control-plane.tailnet:7420 DROVER_TOKEN=<admin>
bin/drover workers pair acme-mac --projects acme      # prints XXXX-XXXX and the command below
```

On the new host (no restart of the control plane):

```bash
bin/drover pair http://control-plane.tailnet:7420 XXXX-XXXX
# writes ~/.drover/worker.yaml and ~/.drover/worker.token (0600); -c picks another path,
# --force overwrites existing files
```

The code expires in 10 minutes (`--ttl`, up to 1h), works once and dies after
5 wrong attempts on the server. If a project has `hosts:`, the new worker is
added to its `hosts` override. `drover workers pairings` lists pending codes and
`drover workers revoke <id>` cuts a paired worker off. The token travels in the
response, so use a tailnet or HTTPS. `/api/pair` allows 10 requests per minute
per client IP; behind a reverse proxy every client shares the proxy's IP. See
[ADR 0030](adr/0030-worker-pairing-e2e-credential-transfer-and-remote-claude-login.md).

Manual alternative (needs a control plane restart): generate a token with
`bin/drover token`, add it to `server.yaml` under `workers: <id>: file:...`,
restart the server and, on the worker host:

```bash
cp examples/worker.yaml ~/.drover/worker.yaml       # server, name, projects
echo '<worker token>' > ~/.drover/worker.token && chmod 600 ~/.drover/worker.token
```

Then, on either path:

```bash
# project secrets (only on this host)
cat > ~/.drover/secrets/acme.env <<'EOF'
JIRA_EMAIL=you@company.com
JIRA_TOKEN=...            # https://id.atlassian.com/manage-profile/security/api-tokens
GITHUB_TOKEN=ghp_...      # PAT with access to the repos
EOF
chmod 600 ~/.drover/secrets/acme.env
#   or copy it, end-to-end encrypted, from a worker that already has it (see below)

bin/drover worker -c ~/.drover/worker.yaml
```

Log the project in to THIS company's Claude subscription from your own machine,
with the admin token; nobody opens a shell on the worker:

```bash
export DROVER_URL=http://control-plane.tailnet:7420 DROVER_TOKEN=<admin>
bin/drover login acme --remote --worker acme-mac
# waiting for worker acme-mac…
# Open this URL, sign in and copy the code:
#   https://claude.ai/oauth/authorize?...
# Paste the code: ****            (no echo)
# ✓ logged in
```

The worker runs `claude setup-token` in a terminal of its own and, once you
paste the code, writes the long-lived token as `CLAUDE_OAUTH_TOKEN` into
`<data>/secrets/acme.env` (0600; the other lines stay). The project must use it:
`ai.oauth_token: secret:CLAUDE_OAUTH_TOKEN` (the result warns when it does not).
`--mode login` runs the interactive `/login` instead and keeps the credentials in
the project's `CLAUDE_CONFIG_DIR` (`<data>/projects/acme/claude` or
`ai.config_dir`); on macOS that is the Keychain, which a worker running as a
service without a graphical session may not reach, so prefer the default
`setup_token` there. The control plane relays the one-time code and never sees
the token. A login waits 2 minutes for the worker to pick it up (older or
offline workers never do) and lasts 10 minutes in total; Ctrl-C cancels it and
`drover logins` lists recent ones. See
[ADR 0030](adr/0030-worker-pairing-e2e-credential-transfer-and-remote-claude-login.md).

Local alternative, in a shell on the worker host:

```bash
# -c uses the worker's data_dir and the project's ai.config_dir/ai.binary; without it, ~/.drover
bin/drover login acme -c ~/.drover/worker.yaml
#   or, for a headless host: bin/drover login acme -c ~/.drover/worker.yaml --setup-token
#   and use ai.oauth_token: secret:CLAUDE_OAUTH_TOKEN
```

To copy a project's secrets from another worker instead of writing the file by
hand (both workers must be assigned to their project):

```bash
# on the new host (destination): prints the transfer id and a fingerprint XXXX-XXXX-XXXX, then waits
bin/drover secrets request acme --from old-host/acme -c ~/.drover/worker.yaml
# on old-host (source): list the requests, check that the fingerprint matches EXACTLY, answer y
bin/drover secrets pending -c ~/.drover/worker.yaml
bin/drover secrets send <transfer-id> -c ~/.drover/worker.yaml
```

The file arrives byte for byte, mode 0600; the control plane only relays
ciphertext. `--only K1,K2` copies some keys, `--from host/other-project` seeds
a different project (also on the same host), and an existing `.env` needs
`--force` (replace) or `--merge` (update only the received keys). `KEY=!cmd`
lines are copied as text and never run during the transfer. Compare the whole
fingerprint: it is what stops a compromised control plane from reading the
secrets. Requests expire after 10 minutes. A running worker uses the new file
after its next project config reload or a restart. See
[ADR 0030](adr/0030-worker-pairing-e2e-credential-transfer-and-remote-claude-login.md).

Globex uses `BITBUCKET_EMAIL` + `BITBUCKET_TOKEN` (Atlassian API token with
repository and pull request scopes); Initech uses `GITHUB_TOKEN`.
If the repository has `.github/workflows/`, the GitHub token needs the
`workflow` scope (gh token: `gh auth refresh -h github.com -s workflow`;
fine-grained: "Workflows: write"); without it the push is refused when the branch
changes a workflow.
