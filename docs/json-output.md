# flyctl JSON output contract

This is the contract for flyctl's machine-readable output. Scripts, CI jobs and
coding agents rely on it, so treat it like a public API. New `--json` output must
follow it. Existing output that predates it is listed under "Legacy output".

## Turning JSON on

- `--json` / `-j` (the shared `flag.JSONOutput()` flag) or `FLY_JSON=1`.
- A few commands have their own `--json` flag that selects a file format instead,
  such as `fly launch --json` and `fly config save --json`. These are not JSON
  output mode.

## Streams

- **stdout carries data only.** In JSON mode nothing but the result goes to
  stdout: no progress, no hints, no "Run --help" lines.
- **stderr carries everything else**: progress, warnings and, on failure, the
  error envelope below.
- A command that returns one result prints one JSON document.
- A command that streams results (`logs`, `machine wait`-style polling, event
  feeds) prints NDJSON: one compact JSON object per line, no pretty-printing.

## Result schema rules

1. **snake_case keys**, everywhere. No PascalCase or camelCase leaking from Go
   structs or backend APIs. Map keys that are user data (env var names, metadata
   keys, labels) are values, not schema, and keep their original spelling.
2. **Curated, not passthrough.** Define a dedicated output struct for the command.
   Don't encode API client structs directly: their shape changes when the backend
   changes, and they carry empty fields that waste agent context.
3. **Additive-only.** Within a major flyctl version you may add fields. Don't
   remove, rename or change the type or meaning of an existing field. A field
   that no longer applies stays with a zero value and is documented as deprecated.
4. **Stable types.** Timestamps are RFC 3339 strings in UTC. Durations are
   integer milliseconds in a field ending `_ms`. Sizes are integer bytes in a
   field ending `_bytes`, or a documented unit suffix such as `_mb`. IDs are strings.
5. **Absent vs empty.** Omit optional fields that have no value (`omitempty`).
   Lists are `[]`, never `null`.
6. **Mutations report what happened.** A command that changes something prints
   the resulting object(s) or a summary of the change (for example a release ID
   and per-machine outcome), not an empty success.
7. **No version field in each response.** The flyctl version is the schema
   version. Breaking changes need a major-version bump and a release note.

Tests should run the output through `internal/jsoncontract` (see below) to check
these rules.

## Error envelope

When a command fails in JSON mode, flyctl doesn't print the human error text.
It writes this envelope to stderr instead, as a single line:

```json
{"error":{"code":"needs_input","message":"app name must be specified when not running interactively","suggestion":"Pass --app or run from a directory with fly.toml","retryable":false}}
```

| Field         | Type    | Notes |
|---------------|---------|-------|
| `code`        | string  | Stable, from the table below. Branch on this, not on `message`. |
| `message`     | string  | The error text, with no ANSI escapes. May change between versions. |
| `description` | string  | Longer explanation, when there is one. |
| `suggestion`  | string  | What to do next, often a command or flag to try. |
| `doc_url`     | string  | Link to more information. |
| `request_id`  | string  | Fly API request ID, for support. |
| `trace_id`    | string  | Trace ID, for support. |
| `http_status` | integer | Status of the failed API call, when known. |
| `retryable`   | boolean | Always present. `true` when retrying the same command may succeed. |

Optional fields are omitted when empty. New fields may be added.

### Error codes

| Code              | Meaning | Retryable |
|-------------------|---------|-----------|
| `usage`           | Unknown command or bad flag. Wrong positional arguments are currently reported as `error`. | no |
| `needs_input`     | A prompt was needed but flyctl isn't interactive. Pass the flag the message names, or `--yes`. | no |
| `unauthenticated` | No token, an expired session, or a 401. Set `FLY_API_TOKEN` or run `fly auth login`. | no |
| `forbidden`       | The token isn't allowed to do this (403). | no |
| `not_found`       | The app, machine or other resource doesn't exist (404). | no |
| `conflict`        | The resource is in a conflicting state (409). | no |
| `rate_limited`    | Too many requests (429). | yes |
| `server_error`    | Fly API returned a 5xx. | yes |
| `timeout`         | A deadline was exceeded. | yes |
| `canceled`        | The command was canceled (Ctrl-C or context canceled). | no |
| `unchanged`       | Nothing to do, for example a deploy with no changes. Exits 0: this is the one envelope written on success, so an agent can tell a no-op from a real change. | no |
| `error`           | Anything not classified above. | no |

Code can set a code explicitly with `flyerr.WithCode(err, code)`; otherwise
flyctl classifies the error from its type and HTTP status. New codes may be
added; existing codes keep their meaning.

## Exit codes

Current behavior, unchanged by the error envelope:

| Exit | Meaning |
|------|---------|
| 0    | Success, including `unchanged`. |
| 1    | Any failure not listed below. |
| 126  | Timeout (`context.DeadlineExceeded`). |
| 127  | Canceled or interrupted. |

126 and 127 collide with the shell's "not executable" and "command not found".
The planned table, to ship as one breaking change with a release note, is:

| Exit | Meaning | Error code |
|------|---------|------------|
| 0    | Success | `unchanged` |
| 1    | General failure | `error`, `not_found`, `conflict`, `forbidden`, `server_error`, `rate_limited` |
| 2    | Usage error | `usage` |
| 3    | Input required | `needs_input` |
| 4    | Authentication required (as `gh`) | `unauthenticated` |
| 124  | Timeout (as `timeout(1)`) | `timeout` |
| 130  | Interrupted (128 + SIGINT) | `canceled` |

Until then, branch on the envelope's `code`, not on the exit status.

## Legacy output

Most `--json` output written before this contract encodes API structs directly,
so casing follows the backend (`fly apps list --json` is PascalCase,
`fly machine list --json` is snake_case) and `fly logs --json` is pretty-printed
rather than NDJSON. That output is frozen as-is so existing scripts keep working.
Moving a command onto the contract means adding a curated struct; if the shape
changes, that's a breaking change and follows rule 7.

## Testing

`internal/jsoncontract` checks output against the mechanical rules:

```go
out := runCommand(t, "status", "--json")
require.NoError(t, jsoncontract.Check(out))                 // one document or NDJSON
require.NoError(t, jsoncontract.Check(out, jsoncontract.UserKeys("env", "metadata")))
```

It fails on keys that aren't snake_case (outside the paths you mark as user
data) and on anything that isn't valid JSON or NDJSON. Rules it can't check
mechanically, such as additive-only changes and `[]` instead of `null`, are up
to review.
