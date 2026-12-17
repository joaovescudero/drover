# 30. Worker pairing, E2E credential transfer and remote Claude login

- Status: accepted (pairing); credential transfer and remote login pending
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

Pending (#62).

### Remote login

Pending (#63).

## Consequences

- A new worker connects without editing `server.yaml` or restarting the
  control plane. The manual `server.yaml` flow still works unchanged.
- Neither the database, the logs, the change feed nor error messages contain a
  pairing code or a paired token.
- Pairing state lives in the store, so a paired worker survives restarts; the
  rate limiter does not, which only resets the budget.
