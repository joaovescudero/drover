# Docker

## Docker (VPS)

Only the **control plane** runs in a container (`Dockerfile` + `deploy/docker/`); the
workers stay outside it (they need git, gh, Claude Code and per-project logins).
Requirements: a Linux amd64/arm64 VPS with Docker Engine + compose v2 and a
checkout of this repo (the configs come from `projects/`, mounted read-only; use
`PROJECTS_DIR` in `.env` for another directory, or bring the configs from a git
repo/HTTPS archive with `projects_source` — see
[Projects from an external source](project-sources.md#projects-from-an-external-source); the image already has `git`
and `ssh`).

```bash
git clone https://github.com/joaovescudero/drover && cd drover/deploy/docker
cp .env.example .env && chmod 600 .env
docker compose pull                                   # ghcr.io/joaovescudero/drover:latest
docker compose run --rm --no-deps server token        # generate the admin token -> DROVER_ADMIN_TOKEN in .env
docker compose run --rm --no-deps server token        # 1 per worker -> DROVER_WORKER_MAC_TOKEN in .env
# another worker: `workers.<id>: osenv:DROVER_WORKER_<ID>_TOKEN` in server.yaml
# and the same variable in `environment:` in compose.yaml
docker compose run --rm --no-deps server validate /projects
docker compose up -d
docker compose ps                                     # server ... (healthy)
curl http://127.0.0.1:7420/healthz                    # ok
docker compose logs -f server                         # config errors (short token, unreadable file) show up here
```

- **Data**: SQLite + attachments in the named volume `drover-data` (`/data`);
  `docker compose down && docker compose up -d` preserves everything (only `down -v`
  deletes it). Use the VPS's local disk (SQLite on NFS/a network volume can corrupt)
  and **a single replica** (SQLite + leases do not support two servers on the same
  volume). Backup: `docker compose stop server` and copy the volume.
- **Configs**: edits to `projects/*/project.yaml` on the host are re-read within
  15s, with no restart. With `projects_source`, a push to the configs repo arrives within
  `interval` + 15s (or immediately with "Atualizar agora" (Refresh now)); the checkout lives in
  `/data/projects-source`. Token in `DROVER_PROJECTS_TOKEN` in `.env`;
  ssh key and `known_hosts` mounted in `/config` (commented example in
  `compose.yaml`). If `server.yaml` or tokens changed: `docker compose restart server`.
- **Stopping**: `docker compose stop` sends SIGTERM; the server closes SQLite
  within the `stop_grace_period` (30s).
- **Time zone** of the logs: `TZ` in `.env`.
- **Version**: compose pulls `ghcr.io/joaovescudero/drover:latest`, published by
  CI on every release (also tagged `<version>` and `<major>.<minor>`). Pin one
  with `DROVER_VERSION=0.1.0` in `.env`; update with `docker compose pull && docker compose up -d`.
  Check with `docker compose run --rm --no-deps server version`.
- **Build from source** instead of the released image:
  `docker compose -f compose.yaml -f compose.build.yaml up -d --build`
  (`VERSION=$(git describe --tags --always)` to stamp the version).
- **Workers**: the image includes the workers' binaries, and online workers
  update themselves after the deploy (see
  [Worker updates](running-locally.md#worker-updates)). The image is about
  4 × 16 MB larger.

**Access.** By default the port is only published on the VPS's `127.0.0.1:7420` —
never expose 7420 on `0.0.0.0` without TLS: tokens go in the `Authorization`
header in plain text. Pick one:

- **SSH tunnel** (occasional dashboard / worker on the Mac): `ssh -N -L 7420:127.0.0.1:7420 vps`
  and use `http://127.0.0.1:7420` (dashboard and `server:` in `worker.yaml`).
- **Tailscale/WireGuard** on the host: `BIND_ADDR=<the VPS's tailnet ip>` in `.env`
  and `server: http://<tailnet-name>:7420` on the workers.
- **HTTPS with Caddy** (automatic certificate): point `DOMAIN`'s DNS at
  the VPS, set `DOMAIN=` in `.env` and `docker compose --profile tls up -d`;
  workers use `server: https://<DOMAIN>`. Port 7420 stays on localhost only.

### Dokploy

The same `compose.yaml` runs on Dokploy (Traefik does the HTTPS). It pulls the
latest released image; the repo only provides the compose file and `server.yaml`.

1. **Create Service → Compose**, GitHub/Git provider pointing at this repo,
   branch `main`, **Compose Path** `./deploy/docker/compose.yaml`.
2. **Environment**: `DROVER_ADMIN_TOKEN`, `DROVER_WORKER_MAC_TOKEN`
   (generate each one with `openssl rand -hex 24` or `drover token`), `TZ`,
   and `DROVER_VERSION` to pin a release instead of `latest`. Do not use files in `deploy/docker/workers/`:
   Dokploy re-clones the repo on every deploy and deletes what is not in git.
3. **Domains**: service `server`, port `7420`, HTTPS on (Let's Encrypt).
   Do not turn on the `tls` profile (Caddy) — Dokploy's Traefik already takes 80/443.
4. **Projects**: they come from the private configs repo (`projects_source` in
   `deploy/docker/server.yaml`, `DROVER_PROJECTS_TOKEN` in the
   Environment). Without it, the projects live in a host directory:
   `PROJECTS_DIR=/srv/drover/projects` in the Environment and copy the
   `projects/<id>/` there (re-read within 15s, no redeploy; an id that exists
   in both uses the host's). A push to the configs repo reaches the server
   on its own (see [Projects from an external source](project-sources.md#projects-from-an-external-source)).
5. Deploy. Data lives in the `drover-data` volume, which survives
   redeploys. Do not increase replicas (SQLite).
6. **Deploy on release**: turn **Autodeploy** off (a push to `main` is not a
   release; the release PR merge would redeploy before the new image exists).
   Instead, CI redeploys after publishing the image: create an API key in
   Dokploy (**Settings → Profile → API/CLI**), copy the compose id from the
   service URL (`.../services/compose/<composeId>`) and add the repo secrets
   `DOKPLOY_URL` (e.g. `https://dokploy.example.com`), `DOKPLOY_API_KEY` and
   `DOKPLOY_COMPOSE_ID`. Without them the image is still published; redeploy by
   hand to pick it up.

On the workers: `server: https://<domain>` and `token:` equal to
`DROVER_WORKER_<ID>_TOKEN`; dashboard/CLI with the admin token.

**Firewall** (OVH panel and/or ufw): open only SSH and, if using Caddy, 80/443.

```bash
sudo ufw default deny incoming && sudo ufw allow OpenSSH
sudo ufw allow 80/tcp && sudo ufw allow 443/tcp && sudo ufw allow 443/udp   # only with the tls profile
sudo ufw enable
```

Note: ports published by Docker do not go through ufw's rules — that is why
the default is to publish on `127.0.0.1`/the tailnet IP, never `0.0.0.0:7420`.

### Live stream (SSE) behind a proxy

`GET /api/stream` is an SSE stream (`text/event-stream`) authenticated with the admin
token. It delivers changes to runs (`event: run`), queues (`event: queue`) and
workers (`event: worker`). With `?run=<id>`, it also delivers that run's
events (`event: event`). Each message carries `id: <change_seq>.<event_seq>`. To
resume, the client reconnects with `Last-Event-ID` (or `?after=`) and receives
exactly what was written after that id. Without a cursor, the stream starts
"now" (`event: hello`) and the state comes from the GETs. If the cursor is too old
(changes retained for 24 h, at most 10 000), invalid or from another database, the
server sends `event: reset` and closes: the client redoes the GETs and reconnects without a
cursor. Every 25 s the server sends a `: ping` comment.

```bash
curl -N -H 'Authorization: Bearer …' https://<domain>/api/stream
curl -N -H 'Authorization: Bearer …' -H 'Last-Event-ID: 1532.88210' 'https://<domain>/api/stream?run=<id>'
```

The token goes only in the `Authorization` header (there is no `?token=`), so the browser's
`EventSource` does not work: use `fetch` reading the body.

- **nginx**: turn off buffering only on that route. The 25 s heartbeat stays
  below the default `proxy_read_timeout` (60 s), but a larger value does no harm:

  ```nginx
  location /api/stream {
      proxy_pass http://127.0.0.1:7420;
      proxy_buffering off;
      proxy_cache off;
      proxy_read_timeout 1h;
      proxy_http_version 1.1;
      proxy_set_header Connection "";
  }
  ```

  The server also sends `X-Accel-Buffering: no`, which already turns off
  nginx buffering on that response.
- **Caddy** (`tls` profile) and **Traefik** (Dokploy): work without configuration.
- **Cloudflare**: cuts idle connections at 100–125 s and sometimes ends long
  streams. Reconnecting with `Last-Event-ID` is the normal behavior and
  does not lose messages.

The dashboard opens **one** stream per tab (with `?run=<id>` while a run is
open) and closes the stream when the tab is hidden. Each tab takes one of the 6
HTTP/1.1 connections per domain of the browser; behind HTTP/2 the limit does not
apply. If the stream fails 5 times in a row, the dashboard falls back to polling every
3 s, warns next to the Refresh button and tries the stream again every minute.
