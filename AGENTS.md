# Working on TypeDock

Make the smallest change that solves the user's problem. Follow local
patterns and reuse existing helpers. Introduce an abstraction only if it
simplifies the current change. Leave unrelated cleanup for later.

Use English for code comments, documentation, and GitHub discussions.
For user-facing text, follow the surrounding localization pattern. The public
site language and the admin locale can differ.

## TypeDock conventions

Apply only the guidance relevant to the change.

- **Runtime & limits.** Keep the binary pure Go (`CGO_ENABLED=0`) with minimal
  dependencies. Bound in-memory maps and caches so untrusted traffic cannot
  grow memory without limit.
- **Saving data.** Keep SQL and migrations portable across SQLite, MySQL,
  PostgreSQL, and libSQL. Some libSQL/Hrana deployments, including D1 adapters,
  lack interactive transactions. Prefer a single atomic write where practical.
  If a later step fails, report what was saved and make retries safe.
  A failed read is different from an empty result, especially in migrations.
- **Editing existing content.** Opening and saving without changes should
  preserve IDs, relationships, settings, and unchanged secrets or passcodes,
  even when a dropdown only shows the first page of results. Draft previews
  should leave saved state alone.
- **Public output.** Use URL helpers such as `core.URL` so redirects and links
  work under `/blog` as well as `/`. Keep credentials and internal errors out
  of public responses, and mark personalized or gated responses
  `Cache-Control: private, no-store` (with `Vary: Cookie` where relevant).
  Content visibility also affects feeds, search, and Markdown.
- **Plugins.** Carry the caller's context through nested calls and events.
  The self-updater only replaces an installed bundled plugin when its
  `plugin.json` version increases.

## Verification

Choose a check that exercises the behavior you changed. For a bug fix, a
small regression test in the affected package is often enough. For a form
bug, submitting the rendered form and reloading can catch issues that HTML
assertions miss. When changing `admin/src/editor/`, rebuild
the tracked bundle with `npm run build:editor`. CI lints new Go code strictly
(`errcheck` with `check-blank`, `staticcheck`, `dupl`), so handle errors
instead of `_ =` and avoid deprecated stdlib APIs.

See [CONTRIBUTING.md](CONTRIBUTING.md) for full PR checks and the
[authoring guide](docs/ai/agent-guide.md) for themes, plugins, and migrations.

CI only runs on pushes to `main` and pull requests targeting `main`; stacked PRs
against other branches report no checks. Run `go vet ./...`, `go test -race
-count=1 ./...`, and the local `golangci-lint` commands from CONTRIBUTING.md
before opening or updating a PR. A bare `defer rows.Close()` fails `errcheck`;
check the close error, for example with `defer func() { err = errors.Join(err,
rows.Close()) }()`.
