# AGENTS.md

`flyctl` is the Fly.io CLI, written in Go. The Go version is in `go.mod`. Commands live under
`internal/command/`. [CONTRIBUTING.md](CONTRIBUTING.md) has the full development flow and
[building.md](building.md) covers versioning and releases.

## Build and run

```sh
make build          # runs go generate, then builds bin/flyctl
./bin/flyctl version
go run . <command>  # build and run in one step (slower startup)
```

## Test

```sh
make test                   # unit tests: go test ./...
make test T=TestName        # one test (passed to --run)
```

Unit tests sit next to the code they test (`foo_test.go` beside `foo.go`). CI runs `make test`
on Linux, macOS and Windows.

Preflight tests in `test/preflight` (`make preflight-test`) create real apps and Machines on
production and cost money. They need a test org and token in `.direnv/preflight` (copy
`.direnv/preflight-example`). Don't run them unless asked; CI runs them on pull requests.

## CLI rules

Tests in `internal/command/root` hold every command, and flyctl's source, to rules that keep the
CLI predictable for scripts and coding agents. `tree_test.go` checks the command tree: help text,
an example, `--json`, `--yes` on commands that change or destroy things, and uniform flags.
`source_rules_test.go` checks the code: prompts only through `internal/prompt`, output and color only
through iostreams, no `os.Stdin` or `os.Exit` in commands, and typed non-interactive errors.

When one fails, follow the rule. If it really doesn't fit (an interactive session has no JSON
result), add an exception with the reason in `tree_exceptions_test.go` or the rule's `exceptions`.
The allowlists are existing debt and only shrink: never add a new command or file to them.

## Generated code

```sh
go generate ./...   # help text and the GraphQL client (genqlient)
```

CI runs `go generate ./... && git diff --exit-code`, so commit whatever it changes.
`gql/schema.graphql` comes from Fly.io's internal `web` repo; don't edit it by hand.

## Lint

```sh
make lint   # golangci-lint run ./...
make pre    # pre-commit run --all-files (whitespace, go mod tidy, golangci-lint)
```

## Pull requests

- Fill in `.github/pull_request_template.md`, including the Documentation checkbox.
- PRs are squash merged, so the PR title becomes the commit message: make it descriptive.
- Keep commits small and say why the change is needed.
- When a change fixes a Sentry issue (project `flyctl` in the `flyio` org), add
  `Fixes FLYCTL-<id>` on its own line, one line per issue, to both the commit message body and
  the PR description's "Related to:" field. The squash commit's body is built from the branch's
  commit messages, not from the PR description, so the commit message is the only one that lands on master.
  Sentry links the issue to the PR and commit, and resolves it once a release that contains
  the commit is associated with commits in Sentry. Only use `Fixes` when the change removes the
  cause seen in the issue's stack trace for the current code. If the issue was fixed earlier,
  resolve it in Sentry instead.
