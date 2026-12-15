The local verification for task {{.Task.Key}} failed on branch `{{.Branch}}`.

Command output (tail):
```
{{.Steps.test.output}}
```

Fix the root cause in the code (or the tests, if the tests are wrong because of
an intended behavior change). Re-run the command until it passes. Do not
disable, skip or delete tests to make them pass. Do not push.

End with:
```json
{"summary": "what was wrong and how you fixed it", "blocked": false, "reason": ""}
```
