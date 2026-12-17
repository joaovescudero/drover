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

Capacity: `agent_slots` limits agents running at the same time on the host;
runs waiting for CI/review/approval do not take a slot, and `intake.max_concurrent`
counts only runs actively working.
