Your fix for the review of task {{.Task.Key}} on branch `{{.Branch}}` did not pass
the gates that run before the push.

Step `{{.Failure.Step}}` failed: {{.Failure.Error}}
{{with .Failure.Output}}
Output (tail):
```
{{.}}
```
{{end}}
If the step is a push (`push_*`), the error above is the rejection by the
repo's pre-push hook. If the output points at the environment (missing
`node_modules` link, stale install after a merge from the base), repair it
(e.g. reinstall dependencies) instead of changing code.

Fix the root cause in the code (or the tests, if they are wrong because of an
intended behavior change). Re-run the failing command until it passes. Do not
disable, skip or delete tests or lint rules, and do not bypass the hook
(`--no-verify`). Do not push.

End with:
```json
{"summary": "what was wrong and how you fixed it", "blocked": false, "reason": ""}
```
