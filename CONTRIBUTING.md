# Contributing to TypeDock

Thank you for your interest in contributing to TypeDock!

To keep maintenance sustainable and reviews fast, we follow a lightweight, issue-first workflow.

## Before Opening a Pull Request

- **Discuss non-trivial changes first**: For new features, behavioral changes, or refactors, please **open an issue first** and wait for maintainer alignment before writing code. Unsolicited feature or large refactor pull requests may be closed without review so maintainer time stays focused on agreed work.
- **Small fixes are welcome directly**: Clear bug fixes with a reproduction/regression test, typo fixes, and targeted documentation improvements do not need prior discussion.
- **One change per PR**: Keep pull requests small, focused, and easy to review.

## AI-Assisted Contributions

TypeDock is built for the agent era, and using AI coding tools is welcome. However, **you are responsible for every line you submit**:

- Read, understand, and verify the entire diff yourself before opening a PR.
- Keep changes minimal and consistent with existing patterns — do not include unrelated cleanups or speculative abstractions.
- Run the local checks below and be ready to explain your design choices during review.
- Unverified, bulk-generated, or drive-by AI pull requests will be closed without review.

## Development Setup

### Prerequisites

- Go `1.27+`
- Node.js `22+` (only required if modifying `admin/src/editor/` or running JS unit tests)

### Running Locally

```bash
git clone https://github.com/typedock/typedock.git
cd typedock
go run . -http :8080
```

You can skip the web installer during local development using environment variables:

```bash
TYPEDOCK_ADMIN_EMAIL=admin@example.com \
TYPEDOCK_ADMIN_PASSWORD=local-dev-password \
TYPEDOCK_SEED_DEMO=true \
go run . -http :8080
```

### Running Checks

```bash
go vet ./...
go test -race -count=1 ./...
golangci-lint run ./...                                                        # strict (gofmt, staticcheck, unused)
golangci-lint run -c .golangci.new.yml --new-from-merge-base=origin/main ./... # errcheck/dupl on new code only
```

If you modify JavaScript assets or `admin/src/editor/`:

```bash
npm ci
npm run build:editor   # rebuilds tracked public/admin/dist/ bundle
npm run test:js
```

### Verifying Static Cross-Builds

TypeDock is built with `CGO_ENABLED=0` so it runs cleanly on shared hosting and minimal containers:

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build .
CGO_ENABLED=0 GOOS=freebsd GOARCH=amd64 go build .
```

## Guidelines

- **Keep dependencies minimal and pure Go**: Avoid introducing `cgo` dependencies so single-binary cross-compilation remains reliable across Linux, macOS, Windows, and FreeBSD.
- **Preserve security boundaries**: Themes must never gain arbitrary code execution; plugin APIs must remain explicitly scoped and sandboxed.
- **Keep SQL portable**: Schema changes and queries must work across SQLite, MySQL, PostgreSQL, and libSQL.
- **Test your changes**: Add unit or regression tests (`*_test.go`) covering new behavior and bug fixes.

## Opening a Pull Request

1. Fork the repository and create a topic branch from `main`.
2. Make your changes and ensure `go vet ./...`, `go test -race -count=1 ./...`, and the `golangci-lint` commands pass.
3. Open a pull request referencing the agreed issue (for non-trivial changes), describing the motivation, changes, and verification steps.

By submitting a contribution, you agree that it will be licensed under the [Apache License, Version 2.0](LICENSE) and abide by our [Code of Conduct](CODE_OF_CONDUCT.md).
