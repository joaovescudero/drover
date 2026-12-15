# Refinement

## Refinement (before every task)

Every workflow starts by refining the task:

1. `confluence.search` (Acme) looks for related pages in Confluence.
2. `refine` — an agent in its own session reviews the task (goal, scope,
   acceptance criteria, affected modules, edge cases, tests), researches the
   repo, the web (WebSearch/WebFetch) and the Confluence pages, and returns
   `ready` + refined spec + at most 5 questions (with options and a recommendation).
3. `ask` — if it is not ready, the run stays `❓ input`: the questions show up in the
   dashboard (and as a comment on the task). You answer, proceed without answering
   (the agent decides and records its assumptions) or reject the task.
4. Back to `refine` with the answers (same session) until it is ready.
5. `task.update` writes the spec to the task (`sync: comment` in Jira, `description`
   in GitHub, with the original text preserved) and it becomes the description the
   implementation agents receive.

```bash
drover answer <run>                      # shows the questions
drover answer <run> -a "postgres" -a "until Friday" -m "notes"
drover answer <run> --proceed            # proceeds with assumptions
```

## What goes to the tracker and what stays internal

Each project defines what can be written to the company's system
(Jira, GitHub, Bitbucket). Whatever is blocked **never leaves drover**:
it stays in the run state and in the dashboard ("🔒 Mantido interno" (Kept internal) section), and the refined
spec still reaches the agents normally.

```yaml
external_writes:
  mode: internal        # all (default) | internal = everything blocked...
  task_status: true     # ...except what is allowed here
```

| Type | Covers |
|---|---|
| `task_create` | inbox creating a task in the tracker (blocked: becomes an internal task `IN-xxxx`) |
| `task_comments` | refinement questions, spec as a comment, `tracker.comment` |
| `task_fields` | title/description (`task.update sync: description`) |
| `task_labels` | labels (`label:`/`-label:` actions in GitHub, creation labels) |
| `task_status` | Jira transitions, close/reopen/assign/project in GitHub |
| `pr_comments` | comments and replies on the PR, posted AI review |

Opening and merging the PR always happens (and so does closing the PR when the operator
closes a failure, see [Closing failed runs](closing-runs.md#closing-failed-runs)). As configured: Acme and Globex
only move status; Initech and drover write everything. It applies to any step,
including in custom workflows (the block is enforced in the
tracker/code host client, not in the YAML).
