# Contributing to drover

Thanks for your interest. Bug reports, docs fixes and pull requests are all
welcome.

## Before you start

For anything bigger than a small fix, open an issue first and describe the
problem and the change you have in mind, so we can agree on the approach
before you spend time on it.

## Development setup

Requirements: Go (version in `go.mod`). The web dashboard and the iOS/macOS app
live in [drover-ui](https://github.com/joaovescudero/drover-ui), with their own
setup.

```bash
go build ./...
go vet ./...
go run ./tools/comments check
go test ./...
go run ./cmd/drover validate examples/projects
```

To run a local control plane and worker against your own projects, see
`scripts/local.sh`, the Quickstart in the README and [docs/setup.md](docs/setup.md).

## Pull requests

- Keep each PR focused on one change, and explain why it is needed.
- Add or update tests for behavior changes.
- Run `gofmt`, `go vet`, `go run ./tools/comments check` and `go test ./...` before
  pushing; CI runs the same.
- Don't add code comments. Say it in code (names, types, tests); record important,
  non-obvious decisions as an ADR in [docs/adr/](docs/adr/). A ratchet in CI keeps
  the remaining legacy comments from growing; see
  [ADR 0001](docs/adr/0001-no-code-comments.md). After deleting comments, run
  `go run ./tools/comments baseline` to lock in the lower count.
- Update the README or `docs/` when you change config keys, CLI commands or workflow
  behavior.
- Never commit secrets, tokens or real project configs. Use the fictional
  examples (Acme, Globex, Initech) in tests and docs.

## Commit messages and releases

PRs are squash-merged, so the **PR title** becomes the commit on `main`. It must
follow [Conventional Commits](https://www.conventionalcommits.org/) (CI checks
it):

```
<type>[optional scope][!]: <description>
```

| Type | Use for | Release |
| --- | --- | --- |
| `feat` | new behavior | minor |
| `fix` | bug fix | patch |
| `perf` | performance | patch |
| `revert` | reverting an earlier commit | patch |
| `refactor`, `docs`, `test`, `build`, `ci`, `chore` | everything else | none |

A `!` after the type/scope (`feat!: ...`) or a `BREAKING CHANGE:` footer marks a
breaking change (major; minor while drover is below 1.0). Examples:
`feat(worker): report battery level`, `fix(vcs): retry on GitHub 502`,
`docs: explain projects_source`.

Releases are cut by [release-please](https://github.com/googleapis/release-please).
On every push to `main` it updates an open `chore(main): release X.Y.Z` PR with
the next version and `CHANGELOG.md`. Merging that PR tags `vX.Y.Z`, publishes
the GitHub release and attaches the darwin/linux amd64/arm64 binaries plus
`checksums.txt`.

## License

By contributing, you agree that your contributions are licensed under the
[MIT License](LICENSE).
