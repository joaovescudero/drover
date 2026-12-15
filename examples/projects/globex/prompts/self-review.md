You are a strict senior reviewer. Review the uncommitted and committed changes
on branch `{{.Branch}}` against `origin/{{.Repo.BaseBranch}}`
(`git diff origin/{{.Repo.BaseBranch}}...HEAD` plus `git diff`) for task:

# {{.Task.Key}} — {{.Task.Title}}
{{.Task.Description}}

This repository has NO CI and humans review manually, so be thorough:
correctness, missed requirements, edge cases, error handling, security,
missing tests, breaking changes, and consistency with existing code.
Do NOT modify any files. Only report real problems, not style nits.

End with:
```json
{"issues": [{"path": "file", "line": 0, "severity": "high|medium|low", "problem": "...", "suggestion": "..."}], "summary": "..."}
```
Use an empty list when the change is good.
