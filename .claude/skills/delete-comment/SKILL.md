---
name: delete-comment
description: Audit the code comments left in drover, delete them, file issues for hacks they excuse, move decisions into ADRs, and ratchet the comment baseline down.
argument-hint: "[optional paths, default: whole repo]"
---

Delete the comments in the Go code, keeping only what is worth keeping, and keep it in the right place. The rule and the reasons for it are in `docs/adr/0001-no-code-comments.md`.

**1. List what's left**

```bash
go run ./tools/comments count                 # totals
go run ./tools/comments list [paths...] > /tmp/comments.json
```

`list` prints each comment group as `{file, start, end, lines, text}`. Directives such as `//go:build` and `//go:embed` are not comments, so they are not listed. If the user gave paths, limit the run to those paths.

**2. Classify each group by reading the code around it**

Judge each comment against the code, not its wording alone. Pick one category:

- **Tautology**: repeats what the code, names, signature or types already say. Most godoc lands here ("Foo returns the foo"), and so does narration of the next line.
- **Stale**: describes code, names, behaviour or plans that no longer match. Check with `git log -S`.
- **Excuse**: justifies a shortcut instead of fixing it. Signs: TODO, "for now", "best effort", "good enough", "workaround", "ignore the error because", an accepted race or leak, logic duplicated and "kept in sync", or a magic sleep or retry.
- **Decision record**: an important, non-obvious decision. Without it, someone would plausibly "fix" the code into a bug: a protocol or compatibility constraint, a lock-ordering invariant, a security choice, a quirk of GitHub, Jira, APNs, SQLite or git that the code relies on, or an alternative that was rejected. Be strict. A "why" you can see from ten lines of code is a tautology.
- **Defer** (rare): real information that belongs in code rather than an ADR, such as a better name, an extracted function, a test or a typed constant. It stays under the ratchet for a later change.

With hundreds of comments, split them by package across parallel subagents. Each subagent only classifies and drafts the issues and ADRs, then writes JSON. None of them edits the repo.

**3. Act on each category**

- **Tautology / Stale**: delete.
- **Excuse**: delete, and file one issue per distinct hack:
  `gh issue create --title "<imperative>" --label tech-debt --body-file <file>`.
  The body says what the shortcut is, why it's a problem and what fixing it looks like. Quote the deleted comment in a blockquote and give the `path/file.go:LINE`. Search the open issues first (`gh issue list --label tech-debt --search ...`) so you don't file a duplicate.
- **Decision record**: delete, and move the decision into `docs/adr/NNNN-title.md`, using the next free number and the sections Context, Decision and Consequences. Group related comments into one topical ADR. If an ADR on the topic exists, extend it. Name the types and functions involved, so the ADR stands alone without the comment. Add it to the index in `docs/adr/README.md`.
- **Defer**: leave in place.

**4. Delete mechanically, not by hand**

Write a JSON array `[{"file": "...", "start": <line>}]` with every group to delete. Use the `start` lines from step 1, before any edits. Then run:

```bash
go run ./tools/comments delete /tmp/delete.json   # removes the groups, then gofmt
go run ./tools/comments baseline                  # ratchet .comment-baseline down
```

**5. Verify**

```bash
gofmt -l cmd internal tools
go vet ./...
go run ./tools/comments check
go test ./...
go run ./cmd/drover validate examples/projects
```

**What done looks like**

- Every comment group in scope was classified. Only Defer comments are left.
- Every Excuse has an open issue, and every Decision record is in an ADR that reads on its own.
- `.comment-baseline` went down and no entry went up.
- The build, vet, tests and the comment check pass.
