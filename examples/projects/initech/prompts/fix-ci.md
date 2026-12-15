CI failed on pull request {{.PR.URL}} (task {{.Task.Key}}, branch `{{.Branch}}`).

Failed checks: {{default "(unknown)" (join ", " .Steps.checks.failed)}}
{{with .Steps.checks.error}}
Check step error: {{.}}
{{end}}
{{.Steps.checks.summary}}

Reproduce the failure locally when possible, find the root cause and fix it.
Do not disable checks or skip tests. If the failure is unrelated to this
change (flaky test, infrastructure outage), make no changes and report it as
blocked with the reason. Do not push.

End with:
```json
{"summary": "root cause and fix", "blocked": false, "reason": ""}
```
