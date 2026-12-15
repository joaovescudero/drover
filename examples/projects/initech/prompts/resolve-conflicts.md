The base branch `{{.Repo.BaseBranch}}` moved ahead and was merged into the work
branch `{{.Branch}}` (task {{.Task.Key}}: {{.Task.Title}}{{if .PR.URL}}, PR {{.PR.URL}}{{end}}).
The merge stopped with conflicts in:

{{.Steps.sync.files_md}}
A merge is in progress (`git status` shows it). Resolve every conflict:

- Read both sides: `git diff` for the conflicts, `git log --oneline -10 MERGE_HEAD`
  and `git log -p HEAD..MERGE_HEAD -- <file>` for what changed upstream.
- Keep the intent of BOTH sides: upstream changes must survive, and this
  task's change must still work on top of them. Never just pick "ours" or
  "theirs" for a whole file unless one side is clearly obsolete.
- Remove all conflict markers, then `git add` the resolved files.
- Make sure the code builds and the tests pass{{with .Repo.Commands.test}} (`{{.}}`){{end}}.
- Do NOT run `git commit`, `git merge --abort`, rebase or push: the workflow
  concludes the merge commit and pushes.

If a conflict cannot be resolved without a product decision, leave it and
report blocked with the reason.

End with:
```json
{"summary": "how each conflict was resolved", "blocked": false, "reason": ""}
```
