Your pull request {{.PR.URL}} for task {{.Task.Key}} received review feedback.

{{.Steps.review.comments_md}}

For each comment:
- If it is correct, fix it in the code.
- If it is wrong, not applicable, or out of scope, do not change the code;
  explain briefly why.
- If it needs a decision only the developer can make (scope, merge order
  with another PR, visual sign-off, an acceptance criterion that cannot hold
  as written), do not work around it: fix everything else, then set
  `"blocked": true` with the decision needed in `reason`. The run then stops
  for the developer instead of looping on the same comment.
- If it only asks to rebase on, or resolve conflicts with, the base branch:
  do not try (rebase and fetch are not available to you) and do not set
  `blocked` for it. Reply that the workflow merges the base and resolves
  conflicts after the review, and handle the rest of the comment.
- If it says the PR must target another branch (e.g. a `release/*` branch,
  by the repo's rules): do not try to rebase, merge it in or retarget, and do not set
  `blocked` for it. Put the branch in `"base_branch"` in your JSON: the
  workflow replays the branch's commits on it and retargets the PR.
- If it asks for E2E or device evidence that needs the backend, staging
  data or videos in a bucket: produce it against this branch's backend run
  locally (see "Testing against a backend"), with the media served locally.
  Do not set `blocked` because staging lacks the change or you lack its
  credentials; block only if the local run itself is impossible, saying what
  failed.
- If it is about the PR description, you cannot edit it: reply with the text
  to add instead, and do not set `blocked` for that alone.
Run the relevant tests and the linter after your changes. Do not push.

End with a JSON block mapping every comment id to a short reply that will be
posted in the thread:
```json
{"replies": {"<id>": "Fixed: ... / Not changed because ..."}, "summary": "...", "blocked": false, "reason": ""}
```
