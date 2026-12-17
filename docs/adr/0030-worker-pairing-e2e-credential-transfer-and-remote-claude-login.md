# 30. Worker pairing, E2E credential transfer and remote Claude login

- Status: accepted
- Date: 2026-12-17

## Context

Connecting a worker used to mean running `drover token`, adding
`workers: <id>: file:...` to `server.yaml` and restarting the control plane:
worker tokens are resolved only at boot. The umbrella issue #60 adds three
parts: pairing new workers without a restart (#61), end-to-end transfer of a
project's `.env` to a worker (#62) and a remote Claude login (#63). This ADR
grows with each part.

## Decision

### Pairing

- The admin creates a pairing (`POST /api/workers/pairings`, `drover workers
  pair <id>`) for a worker id and a list of projects. The server returns a code
  of 8 Base32 Crockford characters (`0123456789ABCDEFGHJKMNPQRSTVWXYZ`) from
  `crypto/rand`, shown as `XXXX-XXXX`. The input is normalized (upper case,
  `-` and spaces removed, `O→0`, `I/L→1`) before hashing.
- Only the SHA-256 of the normalized code is stored (`worker_pairings.code_hash`).
  The pairing id is random and never derived from the code. The TTL is 10
  minutes by default, 1 minute to 1 hour. A code works once.
- `POST /api/pair` (no auth) redeems the code. Every failure (unknown,
  expired, used, cancelled or exhausted code, malformed body, or a worker id
  that became a `server.yaml` id) answers `400 invalid or expired pairing code`,
  so the endpoint says nothing about which codes exist.
- A wrong code cannot be tied to the pairing it was meant for, so it adds one
  attempt to **every** pending pairing. A pairing with 5 attempts is dead, even
  if the right code comes later. Accepted side effect: anyone who can reach
  `/api/pair` can kill the pending pairings with 5 guesses; the admin creates a
  new code. Guessing is bounded by 32^8 ≈ 1.1e12 codes, the TTL, the 5
  attempts and the rate limit.
- `/api/pair` is rate limited in memory to 10 requests per minute per IP, the
  host of `r.RemoteAddr`. `X-Forwarded-For` is ignored because anyone can set
  it. Behind a reverse proxy every client shares the proxy's budget. The
  limiter's old entries are dropped by the 15 s server loop.
- Redeeming runs in one transaction: find the code hash, check the state, set
  `used_at` (guarded by `used_at IS NULL`, so two concurrent redeems give one
  winner) and the host's hostname/OS/arch, and upsert `worker_tokens`. The
  worker token is 24 random bytes in hex (like `drover token`); only its SHA-256
  is stored. After the commit the in-memory token cache is updated, the worker
  is added to the `hosts` override of each assigned project whose effective
  `hosts` is restricted (not empty, no `*`), through the same path as
  `PUT /api/projects/{id}/settings`, keeping the other settings. A failed
  override is logged and reported, never rolled back.
- `workerAuth` checks the `server.yaml` tokens first, unchanged, then the
  paired tokens: `sha256(token)` against the cached hashes with
  `subtle.ConstantTimeCompare`. The cache is loaded before the projects at boot,
  so a project whose `hosts` names a paired worker stays valid after a restart.
- `server.yaml` takes precedence: a worker id in `server.yaml` cannot be
  paired (409), and if one is added there later for a paired id, the boot logs
  a warning and ignores the paired token.
- `knownWorker(id)` is `server.yaml` ∪ `worker_tokens`, revoked rows included.
  It backs `hosts` validation, worker settings and forced updates. Revoking
  (`DELETE /api/workers/{id}/token`) makes the token fail with 401 on the next
  request but keeps the id known, so projects that list it stay valid; it is
  not removed from `hosts` overrides. A revoked id can be paired again, which
  replaces its `worker_tokens` row.
- Worker ids follow the project id pattern; `pair`, `pairings`, `revoke` and
  `update` are reserved because they are `drover workers` subcommands.
- Pairings are change-feed entries (`pairing` events: pending, used,
  cancelled, expired) without code or hash. The server loop marks overdue or
  exhausted pairings expired and deletes finished pairings after 24 hours.
- `drover pair <url> <code>` refuses to run when `worker.yaml` or
  `worker.token` exists (unless `--force`) before calling the API, so the code is
  not burned. It writes both files atomically with mode 0600 in a 0700
  directory and never prints the token. Over plain HTTP the token crosses the
  network in clear, so use a tailnet or HTTPS, as for the rest of the worker
  API.

### Credential transfer

Copies the `.env` of a (worker, project) to another (worker, project): the same
project on another host, or another project, also on the same host. It
complements [ADR 0027](0027-per-project-secret-isolation.md): secrets still
live only in `<data>/secrets/<project>.env` on workers, and the control plane
relays an end-to-end encrypted blob it cannot read.

Flow, always started by the destination:

1. `drover secrets request <dst-project> --from <src-worker>/<src-project>
   [--only K1,K2] [--force|--merge]` checks locally that `--force` and
   `--merge` are not both set and that the destination file does not exist
   (unless one of them is set), before any API call. It generates an ephemeral
   X25519 key (`crypto/ecdh`), keeps the private key only in memory, and sends
   `POST /api/worker/secret-transfers {src_worker, src_project, dst_project,
   keys, pubkey}`. The authenticated worker becomes `dst_worker`. It prints the
   transfer id and the fingerprint and polls `GET .../{id}` every 2 s. Ctrl-C
   or an error while waiting sends `DELETE .../{id}` (best effort).
2. `drover secrets pending` lists the pending requests whose `src_worker` is
   this worker.
3. `drover secrets send <id> [--yes]` prints source, destination, keys and the
   fingerprint computed locally from the `id` and `pubkey` the server returns,
   and asks `Send? [y/N]`; without a terminal it needs `--yes`. No calls
   `POST .../{id}/reject`. Yes reads the source `.env` as bytes (a missing file
   is a local error that does not change the status), keeps only the raw
   lines of the `--only` keys in file order (a missing key fails with the list
   of every missing key, nothing is sent), encrypts and sends
   `POST .../{id}/payload {ciphertext}`.
4. The destination decrypts, checks that the received keys are a subset of the
   requested ones (when filtered), writes the file and acknowledges with
   `POST .../{id}/ack {ok: true}`. A decryption or validation failure writes
   nothing, sends `{ok: false}` and fails with `decryption failed: payload was
   tampered with or not meant for this request`.

Writing: `<data>/secrets/` is created 0700 if missing and the file is written
atomically (temp file in the same directory, 0600, fsync, rename), also with
`--merge`, because `secrets.Load` refuses files readable by group/others.
Without `--only` the payload is the file's bytes, unchanged (CRLF, comments,
no trailing newline). `--force` replaces the file; `--merge` replaces the line
of each received key, or appends it, and keeps the other lines and comments.
The transfer parser (`secrets.Parse`) uses the key rules of `secrets.Load`
(trim, `export `, `#`, lines without `=` ignored, the last duplicate wins) but
**never runs** `KEY=!cmd` values: they travel as text and run only when the
destination worker loads the file. A running worker picks the new file up on
its next project reload or restart.

Crypto (standard library only):

- The source generates its own ephemeral X25519 key, `shared =
  ECDH(src_priv, dst_pub)`, `key = HKDF-SHA256(shared, salt = src_pub ||
  dst_pub, info = "drover secret-transfer v1", 32 bytes)`, AES-256-GCM with a
  random 12-byte nonce.
- `AAD = "drover-st-v1\0" + id + "\0" + src_worker + "\0" + src_project +
  "\0" + dst_worker + "\0" + dst_project + "\0" + join(sorted(keys), ",")`.
  A payload replayed into another request, or with changed metadata or key
  filter, fails to decrypt. The destination uses the values it asked for.
- Envelope, base64 in `ciphertext`: `0x01 || src_pub(32) || nonce(12) ||
  sealed`. The source's public key travels inside it; there is no column for it.

Fingerprint against a man in the middle: the server relays the destination's
public key, so a malicious server could swap it for its own and decrypt.
Both sides show `SHA-256("drover-st-fp-v1\0" || id || "\0" || pubkey)`,
whose first 60 bits become 12 Crockford Base32 symbols (the pairing alphabet,
by bit extraction, not `mod`), shown as `XXXX-XXXX-XXXX`. The destination
computes it from its own key, the source from the key it received; only
clients compute it, the server never sends one. The user must compare the
whole code before answering yes. Everything the fingerprint depends on is
visible to the server, so it can grind keys offline: with 6 digits (~20 bits)
a matching fake key takes milliseconds; with 60 bits it takes ~1.2e18
attempts, out of reach within the 10-minute TTL.

States and storage: `secret_transfers` keeps `id` (random, from the server),
`src_worker`, `src_project`, `dst_worker`, `dst_project`, `keys_filter`
(JSON list), `pubkey`, `ciphertext`, `status`, `created_at`, `updated_at`,
`expires_at`. Status: `pending → sent → delivered`, or `rejected` (the source
said no, or the destination's ack failed), `cancelled` (destination or admin)
and `expired`. Transitions are guarded `UPDATE ... WHERE status=...`, so two
`send`s of the same request give one winner and a 409. `ciphertext` is
`NULL` in every state but `sent`. The TTL is 10 minutes from creation and is
enforced only by the server clock; the 15 s server loop marks overdue requests
`expired` (clearing the ciphertext) and deletes finished ones after 24 hours.

Authorization (`workerAuth`, the worker comes from its token):

| Route | Who | Effect |
|---|---|---|
| `POST /api/worker/secret-transfers` | any worker, becomes `dst_worker` | create |
| `GET /api/worker/secret-transfers` | worker | pending requests where it is `src_worker`, no ciphertext |
| `GET /api/worker/secret-transfers/{id}` | `src_worker` or `dst_worker` | `pubkey` for both; `ciphertext` only for `dst_worker` in `sent` |
| `POST .../{id}/payload` | `src_worker` | `pending → sent`, else 409 |
| `POST .../{id}/reject` | `src_worker` | `pending → rejected` |
| `POST .../{id}/ack` | `dst_worker` | `sent → delivered` (ok) or `rejected` |
| `DELETE .../{id}` | `dst_worker` | `pending`/`sent → cancelled` |

- Each side must be assigned to its project (`hosts`; a project without
  `hosts` accepts every worker): the creator to `dst_project` and
  `src_worker` to `src_project`, and `src_worker` must be known and not
  revoked. Otherwise 403. Assignment is checked again on every `{id}` call,
  so a worker removed from the project loses access to the request.
- A third worker, or an id that does not exist, gets 403 (not 404), so ids are
  not revealed.
- The same worker **and** project on both sides is 400. `pubkey` must be 32
  bytes (400); keys must be unique env names `[A-Za-z_][A-Za-z0-9_]*` (400);
  the ciphertext is at most 256 KiB (413); a destination has at most 10
  pending requests (429).
- Admin: `GET /api/secret-transfers` lists requests without `pubkey` or
  `ciphertext`; `DELETE /api/secret-transfers/{id}` cancels one (404 unknown,
  409 already finished).

Change feed and logs: `secret_transfer` events carry the same view as the
admin list, never `pubkey` or `ciphertext`. Logs carry only the id, workers,
projects and status: never the ciphertext, the public key, the filtered key
names or any value ([ADR 0028](0028-credentials-out-of-urls-logs-and-errors.md)).

The pairing code and the fingerprint share `textutil.Crockford` and
`textutil.GroupCode` (groups of 4 joined by `-`).

### Remote login

The admin logs a project in to Claude on a worker without a shell on the host.
The worker runs the Claude CLI in a pseudo-terminal, the control plane relays
the authorization URL to the admin and the one-time code back to the worker.

Flow and routes:

| Route | Auth | Effect |
|---|---|---|
| `POST /api/workers/{id}/projects/{project}/login` `{mode?}` | admin | `201 {login_id, status: pending, expires_at}` |
| `GET /api/logins[?worker=&project=]`, `GET /api/logins/{id}` | admin | view `{id, worker, project, mode, status, url?, error?, warning?, expires_at, created_at, updated_at}`, newest first, `[]` when empty |
| `POST /api/logins/{id}/code` `{code}` | admin | stores the code while `awaiting_code` (a second POST before the worker reads it replaces it) |
| `DELETE /api/logins/{id}` | admin | `cancelled` |
| `HeartbeatResponse.logins` | worker | `[{id, project, mode}]`: its `pending` logins for projects still assigned to it |
| `POST /api/worker/logins/{id}/start` | owner | `pending → starting`; 409 otherwise. The worker starts `claude` only after a 200, so a job delivered by two heartbeats runs once |
| `POST /api/worker/logins/{id}/url` `{url}` | owner | `starting → awaiting_code`; `https`, at most 2048 bytes |
| `GET /api/worker/logins/{id}` | owner | long-poll (up to `LeaseLongPoll`, 20 s) → `{status, code?}`; woken by the code and by the cancel |
| `POST /api/worker/logins/{id}/result` `{ok, error_redacted?, warning?}` | owner | `starting/awaiting_code/verifying → succeeded/failed`; 409 when already final, which the worker ignores |

- `mode` is `setup_token` (default: `claude setup-token`, a one-year token
  stored as `CLAUDE_OAUTH_TOKEN` in `<data>/secrets/<project>.env`) or
  `login` (the interactive `/login`, credentials in the project's
  `CLAUDE_CONFIG_DIR`). The command is built by `agent.LoginCommand`, exactly
  like `drover login`, and runs with the config dir as working directory.
- Create: unknown or revoked worker 404, unknown project 404, `ai.provider`
  other than `claude-code` 400, bad mode 400, worker not assigned to the
  project 403, another active login for the same (worker, project) 409 with
  its `login_id`. A partial unique index on `(worker_id, project)` for active
  statuses backs the check. A login for an offline worker is allowed; it
  expires.
- Worker routes answer 403 for another worker, an unknown id or a project no
  longer assigned to the worker, like the transfers.
- States: `pending → starting → awaiting_code → verifying → succeeded|failed`,
  plus `expired` and `cancelled` from any active state; every transition is a
  guarded `UPDATE ... WHERE status IN (...)`. A `pending` login not started in
  2 minutes (older worker that ignores `logins`, or offline) expires, and every
  login expires 10 minutes after creation. Reads already show overdue logins
  as `expired`; the 15 s server loop writes it, clears `code` and deletes
  final logins after 24 hours. Each transition is a `remote_login` change-feed
  event carrying the admin view (with `url`, never `code`).
- The worker kills the process group (TERM, then KILL after a grace) on
  success, failure, its own 10-minute timeout, a `cancelled`/`expired` answer
  from the long-poll and worker shutdown. It long-polls from `starting` until
  the end, so a cancel reaches it within one long-poll. Windows has no PTY
  support here; the worker reports `remote login not supported on windows`.

What the control plane sees:

- The OAuth authorization code, for a few seconds: it is stored in
  `remote_logins.code` only while `awaiting_code` and, in the same transaction
  that hands it to the worker, set to `NULL` with the status moved to
  `verifying`. It is never logged, never in a view, event or error message,
  and is `NULL` in every other state. The code is single-use and useless
  without the PKCE verifier, which stays inside the `claude` process on the
  worker. A database backup taken in those seconds can contain it; accepted.
- Never the token: the worker writes it to the project's `.env`
  (`secrets.Merge` + atomic `secrets.WriteFile`, 0600, other lines and comments
  kept), reloads its secret resolver and wipes its output buffer. Requests,
  logs and events carry the login id, project, mode and status only.
- Errors come from a fixed set (no login URL from claude, authorization code
  rejected or expired, no token in claude output, login not confirmed by
  claude, timed out, cancelled, could not write the project .env, claude exited
  with status N, ...), never the CLI output, and pass through the project's
  redaction plus a mask of the code and the token
  ([ADR 0028](0028-credentials-out-of-urls-logs-and-errors.md)).
- A concurrent `secrets request --merge` and a login may both rewrite the
  `.env`; both writes are atomic and the last one wins. Accepted.

Spike (claude 2.1.351, Linux):

- With stdin/stdout/stderr on pipes `setup-token` prints nothing and hangs, so
  the worker uses a PTY (`github.com/creack/pty`), 4096 columns wide so that
  the URL and the token stay on one line. The CLI queries the terminal
  (`ESC]11;?`, `ESC]7501;?`) and works without answers.
- Output is drawn with cursor positioning instead of spaces and redraws only
  what changed. The worker turns `ESC[nG`/`ESC[nC` into a space, vertical
  moves into a newline, drops every other CSI/OSC sequence, `\r` and control
  bytes, and keeps the targets of OSC 8 hyperlinks. The URL
  (`https://claude.ai/oauth/authorize?...`) is printed both as an OSC 8
  hyperlink and as text after "Browser didn't open? Use the URL below to sign
  in"; the first `https://claude.ai/...` wins, else the first `https://` URL
  containing `oauth`. Any `https://` URL would be wrong: the folder-trust
  dialog links to the security docs first.
- The prompt is "Paste code here if prompted" and `> `. Enter is `\r`
  (raw mode), which the worker writes after the code. The code has the form
  `<code>#<state>`.
- A code without `#` gets "That doesn't look like the full code"; a wrong or
  expired code gets "OAuth error: That code wasn't accepted ... Press Enter to
  retry". In both cases the CLI does **not** exit, it waits for another code,
  so the worker treats these texts as a failure (one attempt per login) and
  kills it.
- `/login` in a fresh config dir first shows the folder-trust dialog
  (default "No, exit") and then "Select login method"; the worker answers
  down + Enter (trust: the directory is the project's config dir, which only
  holds Claude's own files) and Enter (Claude subscription), then the same URL
  and prompt appear.
- Not verifiable without a real account and recorded as assumptions, kept in
  one place (`internal/worker/loginterm.go`) and covered by tests with a fake
  CLI: the token matches `sk-ant-oat01-[A-Za-z0-9_-]+`; `/login` succeeds when
  the output says "Login successful" or `<CLAUDE_CONFIG_DIR>/.credentials.json`
  appears or changes after the code, and the worker then sends `/exit`. When the
  CLI changes, the login fails with a clear fixed message (no URL in 60 s, no
  token) instead of hanging; the 10-minute timeout covers anything else.
- macOS keeps `/login` credentials in the Keychain, which a worker running as
  a service without a graphical session may not reach: use `setup_token`
  there.

## Consequences

- A new worker connects without editing `server.yaml` or restarting the
  control plane. The manual `server.yaml` flow still works unchanged.
- Neither the database, the logs, the change feed nor error messages contain a
  pairing code or a paired token.
- Pairing state lives in the store, so a paired worker survives restarts; the
  rate limiter does not, which only resets the budget.
- A project's `.env` can be copied to a new host, or seeded from another
  project, without the control plane ever holding a secret: the database,
  logs, change feed and requests carry only metadata, the destination's public
  key and, until delivery, an AES-GCM ciphertext.
- Protection against a malicious control plane rests on a human comparing the
  12-character fingerprint on both hosts; `send --yes` skips the prompt, so the
  user must have compared the codes before using it.
- Requests live 10 minutes and are started by the destination only; there is
  no push from the source or the admin, and only the `.env` file is copied
  (not the Claude config dir or other files).
- A project's Claude login no longer needs a shell on the worker: the admin
  starts it from the API or `drover login --remote`, opens the URL and pastes
  the code. The control plane holds the single-use code for seconds and never
  the resulting token. The flow depends on the text the Claude CLI prints;
  when that changes, logins fail with a fixed message until the patterns in
  the worker are updated.
