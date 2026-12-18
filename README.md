<p align="center">
  <img src="doc/images/fly-cli.png" alt="The Fly CLI" />
</p>

<h1 align="center">flyctl</h1>

<p align="center">
  Ship any app or agent to Fly.io in minutes.
</p>

<p align="center">
  <a href="https://github.com/superfly/flyctl/releases/latest"><img alt="Release" src="https://img.shields.io/github/v/release/superfly/flyctl?style=flat-square"></a>
  <a href="https://github.com/superfly/flyctl/actions/workflows/ci.yml"><img alt="CI" src="https://img.shields.io/github/actions/workflow/status/superfly/flyctl/ci.yml?branch=master&label=tests&style=flat-square"></a>
  <a href="https://community.fly.io"><img alt="Community" src="https://img.shields.io/badge/community-fly.io-7c3aed?style=flat-square"></a>
</p>

---

flyctl is the Fly.io CLI. Use the `fly` command to create and deploy apps, manage Machines and volumes, configure networking, and more.

## Installation

```sh
# macOS, Linux, WSL (installs flyctl and a fly alias)
curl -L https://fly.io/install.sh | sh
curl -L https://fly.io/install.sh | sh -s pre        # latest pre-release
curl -L https://fly.io/install.sh | sh -s <version>  # specific version

# Homebrew
brew install flyctl

# Windows (PowerShell)
iwr https://fly.io/install.ps1 -useb | iex
```

Binaries for every platform are on the [Releases](https://github.com/superfly/flyctl/releases) page. They ship as `flyctl`, so use that name or alias it to `fly`. Upgrade a script install with `fly version upgrade`, or a Homebrew install with `brew upgrade flyctl`.

## Launch an app

Sign up or log in, then run `fly launch` in your project's directory. It detects your framework, writes a `fly.toml`, and deploys:

```sh
fly auth signup    # or: fly auth login
fly launch
```

Already have a Docker image? Point a `fly.toml` at it, create the app, and run `fly deploy`:

```toml
app = "my-app"

[build]
  image = "ghcr.io/your-org/your-app:latest"

[http_service]
  internal_port = 8080  # the port your image listens on
```

```sh
fly apps create my-app
fly deploy
```

Run `fly deploy` again to ship changes. Without an image in `[build]`, it builds your app as `[build]` configures, by default from your Dockerfile:

```sh
fly deploy
fly status
fly open
```

For private GHCR base images, run `FLY_BUILD_DOCKER_AUTH=ghcr.io fly deploy` to enable local token exchange. Flyctl refuses login-equivalent tokens, so remote BuildKit builds remain unavailable while GHCR returns them.

Commands use the app named in `fly.toml` in the current directory. Pass `-a <app-name>` to act on a different app.

## Scale

Add Machines, add regions, or resize them:

```sh
fly scale count 3
fly scale count 2 --region ams,syd
fly scale vm shared-cpu-2x
fly platform regions
```

## Secrets and storage

Secrets are set as environment variables on your Machines. Volumes give a Machine persistent disk once you mount them with a `[mounts]` section in `fly.toml`. Each volume belongs to one Machine in one region, so create one per Machine:

```sh
fly secrets set API_KEY=...
fly volumes create data --size 10
```

## Databases

Create a Managed Postgres cluster and attach it to your app, which sets `DATABASE_URL`:

```sh
fly mpg create
fly mpg attach <cluster-id>
```

Create a Redis database, then set the URL it prints as a secret on your app:

```sh
fly redis create
fly secrets set REDIS_URL=redis://...
fly redis connect    # needs redis-cli
```

## Debug

```sh
fly logs
fly ssh console
fly doctor
```

## Run Machines directly

Start a Machine in an app from any image, outside of `fly deploy`:

```sh
fly machine run nginx -a my-app
fly machine list -a my-app
```

## Use with coding agents

Set up your local coding agents with Fly's skills and the hosted MCP server:

```sh
fly setup agent
```

`fly setup agent` and `fly skills install` separately ask before adding a Fly.io
rule to global agent instructions. They show the text and paths first and never
edit project files. For unattended installs, opt in with `--with-instructions`;
`--yes` alone skips the rule. `fly skills update` refreshes the marked block and
`fly skills remove` removes it. Both leave locally edited blocks alone.
For OpenCode, flyctl only updates an existing global `AGENTS.md` so it won't
disable OpenCode's fallback to `~/.claude/CLAUDE.md`. It skips OpenCode's rule
when `OPENCODE_CONFIG_DIR` is set. In shared profiles, flyctl skips creating
`AGENTS.md` if it would hide existing guidance.

## Reference

Every command has `--help` with flags and examples:

```sh
fly launch --help
fly scale count --help
```

- [flyctl reference](https://docs.fly.io/flyctl)
- [Launch guide](https://docs.fly.io/getting-started/launch)
- [Fly.io docs](https://docs.fly.io)
- [Community forum](https://community.fly.io)

## Developing

flyctl is written in Go. Build a binary into `bin/` and run the unit tests:

```sh
make build
./bin/flyctl version
make test
```

| Path               | Purpose                                              |
| ------------------ | ---------------------------------------------------- |
| `internal/command` | One package per command (`launch`, `deploy`, ...)    |
| `scanner`          | Framework detection for `fly launch`                 |
| `gql`              | GraphQL client for the Fly API                       |
| `test/preflight`   | Integration tests that run against production infra  |

See [CONTRIBUTING.md](./CONTRIBUTING.md) for preflight tests, the Windows build, and the release schedule.

## License

flyctl is released under the [Apache 2.0 license](./LICENSE).
