# Contributing to TypeDock

Thank you for your interest in contributing to TypeDock!

## Development Setup

### Prerequisites

- Go `1.27+`

### Running Locally

```bash
git clone https://github.com/typedock/typedock.git
cd typedock
go run . -http :8080
```

You can also skip the web installer during local development using environment variables:

```bash
TYPEDOCK_ADMIN_EMAIL=admin@example.com \
TYPEDOCK_ADMIN_PASSWORD=local-dev-password \
TYPEDOCK_SEED_DEMO=true \
go run . -http :8080
```

### Running Tests

```bash
go vet ./...
go test -race ./...
golangci-lint run ./...                                                        # strict (gofmt, staticcheck, unused)
golangci-lint run -c .golangci.new.yml --new-from-merge-base=origin/main ./... # errcheck/dupl on new code only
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
- **Test your changes**: Add unit or integration tests (`*_test.go`) covering new behavior and bug fixes.
- **Keep PRs focused**: One logical change per pull request makes review faster and keeps git history clean.

## Opening a Pull Request

1. Fork the repository and create a topic branch from `main`.
2. Make your changes and ensure `go vet ./...` and `go test -race ./...` pass.
3. Open a pull request describing the motivation, changes, and how you tested them.

By submitting a contribution, you agree that it will be licensed under the [Apache License, Version 2.0](LICENSE).
