# Sub-task queues

## Sub-task queues

An umbrella task becomes a **queue**: its sub-tasks run on their own,
in the order given by the tracker's dependencies. A sub-task only starts when
all the ones blocking it are **done**, meaning the run succeeded (PR
merged) or the issue was closed.

- **The order lives in the tracker.** On GitHub it comes from sub-issues plus
  "blocked by" dependencies. On Jira it comes from children (`parent = KEY`) plus
  "is blocked by" links. A dependency created by hand counts the same. On every intake
  poll, the worker that owns the tracker re-reads the parent, and the server adjusts the queue.
- **The server owns the state.** The state machine (`internal/queue`) is the
  only way to change a queue. A transition that makes no sense is refused,
  and every change is recorded in the history (`queue_events`).
  - Queue: `proposed → active ⇄ paused`, `active ⇄ stalled`, then `done` or
    `cancelled`.
  - Item: `waiting → ready → running → done`, `running → failed → running`
    (retry), plus `held`, `skipped` and `removed`.
- **Invariants:**
  - An item only starts with all blockers `done` or `skipped`.
  - Each item has at most one active run (a run opened by hand is adopted).
  - A circular dependency prevents approval.
  - A change in the tracker does not touch an item already started.
  - Closing the failed run does **not** release the dependents. Only "Pular" (Skip) releases.
  - A `running` item whose run can no longer be found moves to `failed` ("linked run X
    missing" or "no linked run"), so the queue stalls and the item can be retried or skipped.
- **How a queue is born:**
  - **By the agent:** in `implement`, it creates the sub-issues and the "blocked by" and
    answers `"no_code": true, "queue": true`. The `queue.propose` step checks
    in the tracker (requires sub-tasks and refuses a cycle) and opens the queue as
    `proposed`.
  - **Adopting a task that already exists:**
    `drover queue adopt <project> <task>`.
- **Approve once.** The queue shows up in "Precisa de você" (Needs you), on the dashboard and in
  `Filas` (Queues). Once approved, the server creates the runs for the free items,
  which respect `intake.max_concurrent`. Intake does not pick up a task from an
  open queue. When the queue gets stuck (`stalled`), it asks for you again: retry the run
  or skip the item.
- **`queues.hold_labels`** (`project.yaml`) holds the items with those
  labels (e.g. `needs-info`) until the label is removed.

```yaml
# workflow.yaml
  - id: implement
    type: agent
    with: { prompt_file: prompts/implement.md, output: json }
    on_no_code: queue
  - id: queue
    type: queue.propose
    when: "{{if .Steps.implement.queue}}true{{end}}"
    next: no_code
```

```
drover queues [-p initech] [--all]
drover queue adopt initech 2135
drover queue <id>                       # state, items, blockers, history
drover queue approve|pause|resume|cancel <id> [-m reason]
drover queue skip <id> <item> [-m reason]
```
