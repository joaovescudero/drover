# Devices and push notifications

## Devices (iOS/macOS push)

The native app registers with the control plane the APNs tokens that receive push. Both
routes use the admin token (401 without it).

- `POST /api/devices`: upserts by token and answers **204**. The app calls it on
  every launch, which renews `last_seen_at` and `last_registered_at` (the
  `created_at` is preserved). Registering the same token with a different `kind`
  overwrites the row.

  ```json
  {"token": "<hex>", "platform": "ios", "environment": "sandbox",
   "bundle_id": "com.example.app", "kind": "liveactivity", "run_id": "<run>"}
  ```

  - `token`: hex, up to 400 characters; stored in lowercase.
  - `platform`: `ios` | `macos`. `environment`: `sandbox` | `production`.
  - `bundle_id`: up to 255 characters of `[A-Za-z0-9.-]`.
  - `kind`: `device` (default) | `liveactivity` | `pushtostart`.
  - `run_id`: required with `kind=liveactivity` and forbidden on the others.
  - `previous_token` (optional, hex, only with `kind=liveactivity`; on the others
    **400**): the token this one replaces, when the Live Activity received a new
    token. In the same transaction the server deletes the previous one, only if it is
    `liveactivity` of the same `run_id`, and the new one inherits its `created_at`
    (basis of the 8 h limit).
  - `pushtostart`: the token is only stored. The server does **not** yet start
    Live Activities by push.
  - Responses: **400** for invalid JSON or field (the message names the field),
    **404** if a Live Activity's run does not exist and **409** if it has already
    finished.
- `DELETE /api/devices/{token}` (logout): **204**, also for a token that does not
  exist (idempotent).

Automatic cleanup (at most once an hour, in the server loop):

- tokens of any `kind` with no `last_seen_at` for more than 60 days;
- `liveactivity` tokens whose run finished (`succeeded`/`failed`/`cancelled`)
  more than 10 min ago, or whose run does not exist. The grace period lets the `end` push
  reach the Live Activity;
- when APNs answers 410, the token is deleted only if it was not registered
  again after the response's `timestamp`.

### Notifications (APNs)

The control plane sends a push (alert) to all `kind=device` tokens of the configured
`bundle_id` when a run:

| Event | When | `aps.category` | Body |
|---|---|---|---|
| `approval` | starts waiting for approval | `APPROVAL` | "Waiting for approval in <step>" |
| `input` | starts waiting for answers (`ask` step) | `INPUT` | "Waiting for answers in <step>" |
| `failed` | ends `failed` | `RUN_STATUS` | "Failed in <step>: <message>" |
| `succeeded` | ends `succeeded` | `RUN_STATUS` | "Completed successfully" (+ PR URL) |

`cancelled` does not notify. A run that keeps waiting for the same decision does not
notify again. Payload (up to 4 KB; the error message is truncated):

```json
{"aps": {"alert": {"title": "<project> · <task>", "body": "Waiting for approval in gate"},
         "sound": "default", "category": "APPROVAL"},
 "run_id": "<run>", "approval_key": "gate#1", "event": "approval"}
```

- `approval_key` only comes in `approval` and `input`. The app registers the actions
  **Aprovar** (Approve), **Pedir mudanças** (Request changes) (text becomes the comment) and **Rejeitar** (Reject) on
  `APPROVAL`; `INPUT` (the questions are answered in the app or in the dashboard) and
  `RUN_STATUS` only have **Abrir run** (Open run). The notification action sends
  `POST /api/runs/{run_id}/decision` with `{"key": "<approval_key>", ...}`; a
  second delivery of the same action gets **409** (decision already recorded or
  stale key), so it is safe to repeat.
- `apns-collapse-id` is the run's id: a run's new notification replaces the
  previous one. Approvals expire in APNs after 24h, status after 1h.
- Sandbox or production comes from the `environment` the token was registered with.

Configuration:

1. In [Apple Developer](https://developer.apple.com/account) → Certificates,
   IDs & Profiles → **Keys** → "+", check **Apple Push Notifications service
   (APNs)** and download the `AuthKey_<KEYID>.p8` key. The file can only be
   downloaded **once**; keep it.
2. The **Key ID** appears on the key's page (and in the file name); the **Team
   ID** is under Membership details (top right of the portal).
3. Copy the key to the server host with `chmod 600`.
4. In `server.yaml`:

   ```yaml
   push:
     apns:
       enabled: true
       team_id: ABCDE12345
       key_id: XYZ9876543
       key_file: AuthKey_XYZ9876543.p8   # relative to server.yaml, accepts ~/
       bundle_id: com.example.drover
   ```

Without the block (or with `enabled: false`) push is off. With
`enabled: true`, a missing field or an invalid `.p8` prevents the server from starting.
APNs responses: 410 (`Unregistered`/`ExpiredToken`) and 400
(`BadDeviceToken`/`DeviceTokenNotForTopic`) delete the token; 429/5xx and network
errors retry with backoff (up to 3 times); `ExpiredProviderToken` renews the
JWT once; the other errors (e.g. `InvalidProviderToken`) become an error
report. The queue is in memory: a pending push is lost if the server restarts.

#### Live Activities (`liveactivity`)

The iPhone app can follow a run in a Live Activity (Lock Screen and
Dynamic Island; on macOS 26 it shows up mirrored in the menu bar). The
server follows the change feed, meaning every run change counts (worker
update, cancellation, expired lease, retry). For each run with `kind=liveactivity`
tokens of the configured `bundle_id`, it compares (`status`,
`current_step`, `waiting_for`) with the last state sent and only pushes if
something changed:

| `aps.event` | When | `apns-priority` | `apns-expiration` |
|---|---|---|---|
| `update` | non-terminal run (includes `queued` after an expired lease) | 10 if `waiting_for` is `approval`/`input`, otherwise 5 | now + 1 h |
| `end` | `succeeded`/`failed`/`cancelled`, with `dismissal-date` = now + 30 min | 10 | now + 8 h |
| `end` | token older than 7 h 50 min (current state, `dismissal-date` = now); the token is deleted | 10 | now + 8 h |

Headers: `apns-push-type: liveactivity` and
`apns-topic: <bundle_id>.push-type.liveactivity`. Priority 5 does not spend the
activity's update budget; 10 is reserved for approval and end, which are
rare. Right after a `liveactivity` token is registered, the server sends an
`update` with the current state to that token. The Live Activity carries no alert:
the approval alert comes from the `kind=device` push.

```json
{"aps": {"timestamp": 1700000100, "event": "update",
         "content-state": {"step": "implement", "status": "running", "waiting_for": "approval",
                           "started_at": 1700000000, "message": "…"}}}
```

- `timestamp`, `started_at` and `dismissal-date` are Unix seconds (integers).
  `started_at` is the run's `created_at`, so the time includes time in the queue.
- The `content-state` keys are exactly the `CodingKeys` of the app's
  `RunActivityContent`. If they are not, iOS silently drops the push.
  `internal/push/testdata/liveactivity_*.json` is the shared golden: the Go
  test compares the payload against it and, in drover-ui, `swift test` decodes
  the copy in `apple/Packages/ControlPanelKit/Tests/LiveActivitySupportTests/Fixtures`
  (`make check-fixtures` there checks both copies match).
- Up to 4 KB: `message` is cut to ~200 bytes and, if it still does not fit, `message` and
  then `step` are truncated with "…". No tokens or URLs in the payload.
- ActivityKit's 8 h limit: every minute, the server loop ends the
  tokens with `created_at` older than 7 h 50 min. A token swap with
  `previous_token` inherits the `created_at`.
- The last state sent is kept in memory. After a restart, the first
  change of each run may resend an identical `update`, which causes no
  problem.
- Same queue, retries and token cleanup (410/400) as the alerts. Without
  `push.apns` enabled, nothing is sent or ended.
