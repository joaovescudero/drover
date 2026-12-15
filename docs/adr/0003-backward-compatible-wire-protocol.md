# 3. Backward-compatible wire protocol

- Status: accepted
- Date: 2026-12-15

## Context

Workers, the dashboard and the Apple apps of different versions talk to the same
control plane. A worker is upgraded only when it updates itself, and the apps
decode responses strictly. A field an older peer doesn't know about, or a
default that changes meaning, must not make that peer do something unsafe.

## Decision

New fields in `protocol` and `model` are designed so that an older peer, which
ignores or omits them, gets the safe behaviour:

- `Decision.Changes` (request changes) implies `Approved=false`, so a client
  that ignores it sees "not approved".
- An empty `RunUpdate.FailureKind`, a nil `Worker.Stats` and empty
  `OS`/`Arch`/`BinarySHA256` mean an older worker. The server files error
  reports only for `FailureInternal`, so an old worker that sends no failure
  kind never triggers one, and `updateFor` offers no binary to a worker that
  does not report `BinarySHA256`.
- `LeaseRequest.OS` omitted means the worker only leases runs without an OS
  requirement.
- `closer` keeps step names it does not know in `CloseJob.Done`, so steps a
  newer peer finished are not lost.

Nil and empty are different values on the wire, and pointer types encode that:

- In `WorkerSettings`, a nil field keeps the `worker.yaml` value.
  `Projects *[]string` nil keeps the YAML list; `[]` means every project
  assigned to the worker.
- `RequeueOSRequest.Requeue` nil means true; false only records the OS
  requirement.
- `CloseRequest.ClosePR` nil means "close the PR if the run has one".

Lists in API responses encode as `[]`, never `null`; the apps fail to decode
`null`.

## Consequences

- Do not turn these pointer fields into plain values, and keep the defaults of
  nil or omitted fields the safe ones.
- Changing list encoding breaks the apps; tests check raw response bodies.
