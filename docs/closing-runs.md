# Closing failed runs

## Closing failed runs

A `failed` run keeps asking for attention (overview, the `falharam` (failed) counter, the
"Falhas" (Failures) tab) until someone retries or **closes the failure**: in the failure's panel,
**Fechar falha** (Close failure) asks for an optional reason and the "Fechar o PR" (Close the PR) checkbox (checked
when there is a PR) and shows what will happen before you confirm.

- **Immediately** (without depending on a worker): the run stays `failed`, gets
  `closed_at`, leaves the attention areas and goes to the "Fechadas" (Closed) tab
  (and "Todas" (All)). The `closed by operator` event records the reason.
- **Then**, a worker of the project (the one that has the secrets):
  1. comments on the task (`Run <id> do drover falhou em <etapa> e foi
     fechada pelo operador.` (Run <id> of drover failed at <step> and was closed by the operator.), reason, redacted error and PR link);
     steps 1 and 2 are skipped, with a warning on the run, when the run's task
     URL is not in the project's current tracker (its repo or Jira site
     changed after the run was created), because the same key there names a
     different task;
  2. applies the logical `closed` transition, if configured in
     `tracker.transitions` (without it, only the comment);
  3. if requested and the PR is still open, comments on the PR and closes it (GitHub:
     `closed`; Bitbucket: `declined`). A PR already closed/merged is not touched.

```yaml
tracker:
  transitions:
    closed: "Won't Do"                     # Jira
    # closed: "close,-label:in-progress"   # GitHub Issues
```

Each write follows `external_writes` (`task_comments`, `task_status`,
`pr_comments`): whatever is blocked becomes a note in "🔒 Mantido interno" (Kept internal).
Closing the PR follows the open/merge rule (always allowed), but only
happens when the operator asks. An internal task (`IN-xxxx`) or tracker `none`
with no PR: nothing external to do (`sem escrita externa` (no external write)).

The state of the external part shows up on the run (`atualizando tracker…` (updating tracker…),
`tracker atualizado` (tracker updated), `sem escrita externa` (no external write) or the error). If a call to the
tracker/code host fails, the run stays closed and **Tentar de novo no
tracker** (Retry on the tracker) (or `close` again via the CLI/API) redoes only the external part.
"Tentar de novo" (Retry) (the run's retry) is still available and puts the run back to normal,
without undoing what was written to the tracker.

CLI: `drover close <run> [-m reason] [--keep-pr]`. API: `POST
/api/runs/{id}/close` with an optional body `{"comment": "reason",
"close_pr": true}` (`close_pr` default: `true` when the run has a PR). Answers
204; 404 for a nonexistent run; 409 `run not failed` or `run already closed`
(except when the external part failed: then it redoes only that).
