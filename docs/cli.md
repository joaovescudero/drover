# CLI

## Usage

Tasks that match the tracker query become `pending` runs (or `queued` with
`intake.auto_start: true`). Each task is picked up once; re-run it from the
dashboard/CLI.

```bash
export DROVER_URL=http://127.0.0.1:7420 DROVER_TOKEN=<admin>
drover runs -s running,pending
drover run acme ACME-123 --repo api --now
drover logs <run> -f
drover approve <run> -m "ok, but use the existing client"
drover retry <run> --from checks
drover retry-failed -p acme --dry-run   # open failures; without --dry-run it retries all
drover cancel <run>
drover close <run> -m "duplicate of ACME-120" [--keep-pr]
drover autopilot <project> --status
```

Workers:

```bash
drover workers pair new-host --projects acme --ttl 10m   # single-use code XXXX-XXXX
drover workers pairings                                  # pending codes (never the code itself)
drover workers pairings cancel <pairing-id>
drover workers revoke new-host                           # paired token stops working (401)
drover pair http://cp:7420 XXXX-XXXX [-c ~/.drover/worker.yaml] [--force]   # on the new host
```

`drover pair` needs no admin token; it writes `worker.yaml` and `worker.token`
(0600) and refuses to overwrite them without `--force`, before using the code.

Secrets (on worker hosts, with the worker's token from `-c`, default
`~/.drover/worker.yaml`; no admin token):

```bash
drover secrets request acme --from old-host/acme [--only K1,K2] [--force|--merge] -c ~/.drover/worker.yaml
drover secrets pending -c ~/.drover/worker.yaml           # on the source: requests waiting for it
drover secrets send <transfer-id> [--yes] -c ~/.drover/worker.yaml
```

`request` runs on the destination: it prints the transfer id and a fingerprint
`XXXX-XXXX-XXXX` and waits (up to 10 minutes; Ctrl-C cancels the request).
`send` runs on the source, shows the same fingerprint computed on its side and
asks `Send? [y/N]`: answer yes only if both codes are identical; no rejects
the request. Without a terminal `send` needs `--yes`. With an existing
destination `.env`, `request` fails before contacting the server unless
`--force` (replace the file) or `--merge` (replace or append only the received
keys) is set; they cannot be combined. `--only` keys missing on the source make
`send` fail and list them. The admin API lists (`GET /api/secret-transfers`)
and cancels (`DELETE /api/secret-transfers/{id}`) transfers without seeing
keys or ciphertext.

Capacity: `agent_slots` limits agents running at the same time on the host;
runs waiting for CI/review/approval do not take a slot, and `intake.max_concurrent`
counts only runs actively working.
