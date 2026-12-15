# 1. No code comments

- Status: accepted
- Date: 2026-12-15

## Context

Most of drover's code was written with AI agents, and the Go sources had
accumulated about 2,800 comment groups (4,550 lines). An audit sorted them into
four kinds:

- **Tautologies** repeat what the code, its names or its types already say.
- **Stale comments** describe code or plans that have since changed, so they
  mislead.
- **Excuses** justify a shortcut ("for now", "best effort", "good enough") instead
  of fixing it. An agent reading one treats the shortcut as approved and copies
  the pattern elsewhere.
- **Decision records** explain an important, non-obvious choice. They are worth
  keeping, but a comment is a poor home for them: it can't be found from outside
  the file, and nobody reviews it when the code around it changes.

## Decision

Go code in this repository has no comments.

- Say it in code where you can: names, types, small functions, tests.
- Record important, non-obvious decisions as an ADR in `docs/adr/`.
- File an issue for a known shortcut instead of explaining it in a comment.
- Compiler and tool directives (`//go:build`, `//go:embed`, `//nolint`, ...) and
  `// Code generated ... DO NOT EDIT.` headers are not comments and stay allowed.

`go run ./tools/comments check` (also `make lint-comments`, and a CI step)
enforces this as a **ratchet**. `.comment-baseline` lists the comment lines
each file may still have. A file over its allowance fails, so a new file allows
zero. A file under its allowance also fails until the baseline is lowered
with `go run ./tools/comments baseline`, which refuses to raise any entry. The
allowance can only go down.

The `/delete-comment` skill (`.claude/skills/delete-comment/`) repeats the audit
on the comments that are left.

## Consequences

- Reviews no longer need to judge whether a comment is accurate. The code and the
  ADRs are the documentation.
- Exported identifiers have no godoc text. drover is an application, not a
  library, so `go doc` output is not a product.
- Moving code to a new file moves its comments too, and the new file has no
  allowance. Delete those comments as part of the move.
