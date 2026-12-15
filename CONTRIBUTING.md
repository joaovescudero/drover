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
go test ./...
go run ./cmd/drover validate examples/projects
```

To run a local control plane and worker against your own projects, see
`scripts/local.sh`, the Quickstart in the README and [docs/setup.md](docs/setup.md).

## Pull requests

- Keep each PR focused on one change, and explain why it is needed.
- Add or update tests for behavior changes.
- Run `gofmt`, `go vet` and `go test ./...` before pushing; CI runs the same.
- Update the README or `docs/` when you change config keys, CLI commands or workflow
  behavior.
- Never commit secrets, tokens or real project configs. Use the fictional
  examples (Acme, Globex, Initech) in tests and docs.

## License

By contributing, you agree that your contributions are licensed under the
[MIT License](LICENSE).
