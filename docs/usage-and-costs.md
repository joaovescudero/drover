# Usage and costs

## Usage and costs

The dashboard's **Uso e custos** (Usage and costs) tab (or `drover usage`): how much each
project, worker, provider/model, step and task consumed in a period, in US$ and
in tokens (input, output, cache read and written). Filters by period (today, 7
days, 30 days, this month or dates), project, worker and provider/model; days
follow the browser's time zone.

The US$ value is the `total_cost_usd` that Claude Code reports on each call:
an **estimate at API list price**. On a subscription nothing is charged per
call, so enter how much the plan costs and the page compares the two over the
period (e.g. "US$ 67 pagos · 6,1× em valor de API", i.e. $67 paid · 6.1x in API value):

```yaml
# project.yaml
ai:
  subscription: { id: acme-max, monthly_usd: 200 }  # id: projects on the same login share it (default: the project id)
```

All projects sharing an `ai.subscription.id` must declare the same
`monthly_usd`, or set it in just one of them (0/absent means "not set" and
takes the others' value). When they declare different values, drover logs a
warning, shows it on each affected project (`subscription_warning` in
`GET /api/projects`), sends one `subscription_fee` error report per project
after `config_grace`, and the usage report uses the largest value, listing the
declared values in `fee_conflict`. The projects keep running normally.

The worker records each agent call (per step and per model) and sends it with
the run update or the autopilot cycle result. Runs and cycles
prior to this show up with only the total cost, without tokens, step or model.
`command` providers do not report usage: the call shows up as "sem dados de
uso" (no usage data), never as US$ 0.

### Subscription ping (5h window)

The Claude subscription's 5h window starts at the first message and resets 5h
later. So that it resets at a predictable time (e.g. 11:00, in the middle of the
workday), the project's owning worker can send a minimal prompt (`haiku`,
"Reply with OK.") at fixed times:

```yaml
# project.yaml (only ai.provider: claude-code with a subscription login, without ai.api_key)
ai:
  ping:
    enabled: true
    times: ["06:00", "11:05"]   # HH:MM in the time zone below
    tz: America/Sao_Paulo        # IANA; default UTC
    skip_if_active: true         # default: does not ping if the 5h window is already open
```

- Projects with the same `ai.subscription.id` do a single ping per time.
- The time has a 30 min tolerance; with no worker online in that interval,
  it is recorded as missed and not recovered. The state lives in the server's
  database: restarting the server or worker does not repeat a time.
- A failure (timeout, invalid login, `rejected` limit) is recorded with the
  message and not retried until the next time.
- The ping uses an agent slot like the quota probe, does not become a run and the cost
  stays only in the worker log.
- Manual ping: "Pingar assinatura agora" (Ping subscription now) button on the project page or
  `drover projects ping <id>` (runs on the owner's next heartbeat,
  even with the window open; with no worker online it answers 409).
- The project page shows the last ping, the next one and when the 5h window
  resets. `ai.ping.*` can also be edited from the dashboard (override).

### Maximum quota per subscription (`ai.quota`)

To leave some of the subscription for manual use or for other projects on the
same login, set usage ceilings. When any is reached, drover
**does not start new runs** of that subscription (they stay `na fila` (queued), without losing their
position) and **holds the next `agent` step** of runs in progress until the
window that blocked resets (`running` · `aguardando cota` (waiting for quota), with the message
"configured 7-day quota (70%) reached: 72% used, resumes at …"). On
reset, everything comes back on its own; cancelling during the wait works.

```yaml
# project.yaml
ai:
  quota:
    max_5h_pct: 90         # 5h window; 0/absent = no ceiling
    max_7d_pct: 70         # 7-day window (the highest among seven_day and seven_day_opus/sonnet… applies)
    budget_usd_per_day: 0  # fallback for logins without % (api_key, provider: command); 0 = off
```

- Projects with the same `ai.subscription.id` share the quota: each field's ceiling
  is the **lowest value > 0** among them (set in just one, it applies to
  all), the reading is the newest among them and the budget sums the spend of
  all over the last 24h.
- The ceiling is soft: it prevents *starting* steps above the limit. An agent
  call already in progress is not interrupted and may go a little over the ceiling.
  Non-agent steps (commands, git, PR, CI, review) carry on.
- Waiting on the configured ceiling does not have the 8h limit of exhausted quota: a
  7-day window can take days. With no known reset, it re-evaluates every 30s.
- The US$/day budget only applies when the login does not report %: it holds until the
  oldest spend leaves the rolling 24h window. If the 24h spend cannot be read, the budget holds.
- `status: rejected` on a window is still a real exhaustion; with
  `ai.quota` configured it also holds leases. `allowed_warning` does not
  hold normal runs (only the autopilot).
- Unknown quota (no reading and no budget) does not block runs. Without
  `ai.quota`, nothing changes. Scheduled pings and quota probes do not go through the lock.
- The project page shows, per window, the usage, the ceiling, the reset and whether it is
  blocking, plus the budget and the source; the fields can also be
  edited from the dashboard (override, with "usar yaml" (use yaml) to clear) or with
  `drover projects <id> --set ai.quota.max_7d_pct=70`. The same state
  comes out in `drover projects <id>` and in the `quota` field of `GET /api/projects`.

```bash
drover usage                                   # last 30 days, by project
drover usage --from 2026-11-01 --to 2026-11-30 --by task
drover usage -p acme --by step               # --by project|worker|provider|step|task
```
