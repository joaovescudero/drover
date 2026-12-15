Your pull request {{.PR.URL}} for task {{.Task.Key}} received review feedback.

{{.Steps.review.comments_md}}

For each comment:
- If it is correct, fix it in the code.
- If it is wrong, not applicable, or out of scope, do not change the code;
  explain briefly why.
Run the relevant tests after your changes. Do not push.

End with a JSON block mapping every comment id to a short reply that will be
posted in the thread:
```json
{"replies": {"<id>": "Fixed: ... / Not changed because ..."}, "summary": "...", "blocked": false, "reason": ""}
```
