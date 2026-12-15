# Inbox

## Inbox (ingest)

**Inbox** tab in the dashboard (or `drover ingest <project> -f briefing.md`,
or stdin): paste a loose briefing → the worker creates the task in the tracker (To Do,
labels from `tracker.create`) → opens the run → refinement turns the briefing
into a spec, asking about whatever is missing. Enable it per project:

```yaml
tracker:
  create: { labels: [ai-agent], assignee: "@me" }   # jira: + project_key, issue_type
ingest: { enabled: true, start_run: true }
```

### Images (ctrl/cmd+V)

In the Inbox briefing, in the answers to refinement questions and in "Extra
notes", paste one or more images (png, jpeg, gif or webp, up to 10 MB each):
each one is uploaded to the control plane (SQLite `attachments` table) and goes into the
text, at the cursor position, as `![imagem-1.png](attachment:att_…)`, with a
thumbnail below the field. Submitting is blocked until the uploads finish.

- **Agents**: before each `agent` step, the worker downloads the images
  referenced in the prompt to `<data>/projects/<id>/attachments/<run>/` (outside
  the git checkout) and appends to the prompt an "Attached images" section with the
  path of each one (also passed as `--add-dir` to Claude Code). `refine`
  keeps the references in the spec, so `implement` receives them too.
- **Jira**: when the task is created (ingest), each image in the briefing becomes an attachment
  on the issue (`image-N.ext`); the description keeps the textual reference.
- **GitHub Issues**: if `gh` (with support for `gh issue create --attach`)
  is on the worker's `PATH`, the issue is created through it and the images appear
  in the body; the tracker token goes only to that process (`GH_TOKEN`), with an
  isolated `HOME`. Requires push access to the repo. Without `gh` (or if it fails), the
  issue is created through the API with only the textual reference and the worker logs a warning.
- Spec/sync (`task.update`) and comments carry only the textual reference; with
  `external_writes.task_create: false` nothing is sent to the tracker.

API: `POST /api/attachments?project=<id>&name=<name>` (admin, raw body; type
detected from the bytes; 400/413/415), `GET /api/attachments/{id}` (admin) and
`GET /api/worker/attachments/{id}` (only attachments of the worker's projects).

Runs created by the Inbox have `{{.Task.Origin}}` = `ingest` (preserved across
task refreshes; `error_report` for [automatically reported
errors](error-reports.md#errors-become-issues); empty for tracker intake and manual
runs).

### Inbox spec review

Every Inbox run **stops after the refined spec is written** (the
`task.update`) and waits for your decision, in any project and workflow; no
step is needed in `workflow.yaml`. The run stays `running` with
`waiting_for=approval` and the "Spec refinada" (Refined spec) shows open in the dashboard, with
three buttons:

- **Aprovar** (Approve): proceeds to implementation. The (optional) comment is
  appended to the spec the agents receive in `{{.Task.Description}}`, in the
  `**User notes on approval:**` section.
- **Pedir ajustes** (Request changes) (feedback required): the run goes back to the refinement step with the feedback in the prompt, continuing its session. The spec is
  regenerated, rewritten/synced with the tracker and the run stops again (if the
  refinement comes back with questions, it goes through `ask` first). The loops count toward the
  refine's `max_visits`.
- **Rejeitar** (Reject): ends the run as `failed`.

Via the CLI: `drover approve <run> [-m comment]`,
`drover approve <run> --changes "feedback"` and
`drover reject <run> -m reason`. Via the API: `POST
/api/runs/{id}/decision` with `{"approved": true, "comment": "..."}`,
`{"changes": true, "comment": "feedback"}` (no comment → 400) or
`{"approved": false}`.

```yaml
# project.yaml
ingest:
  enabled: true
  review_spec: true      # default; false = proceeds straight to implementation
  refine_step: refine    # default; step that receives the "Request changes" feedback
```

With the gate on, the `refine_step` must exist in the workflow, otherwise the
config is rejected. Tracker intake, manual runs, `error_report` and
`autopilot` do not stop. If the workflow already has an `approval` step right after
the `task.update` (before the next `agent`) whose `when` holds for the run, the
built-in gate is skipped so it does not stop twice; that `approval` gets
**Request changes** if it declares `with.changes_to: <step>` (without it, requesting changes is
refused). Only approvals right after a `task.update` append the comment
to the spec; later gates (merge etc.) do not change `{{.Task.Description}}`.
While waiting, the run occupies one of the worker's `capacity` slots; if the worker
restarts, you may need to decide again. A retry requires review again.
