# Local deploy stack analysis

`Analyze` accepts one selected Dockerfile, an optional target and overrides
for build arguments. It returns a versioned JSON string bounded to
2 KiB. No deploy path calls this package yet.

Pass the effective argument arrays for processes and the release command.
Process arrays replace the entire startup command, so include the entrypoint
when the caller retains it. Without an override the analyzer combines the
Dockerfile entrypoint and default command. Different languages across
explicit processes yield a mixed result.

A caller that can establish which files the builder receives may supply an
`os.Root.FS()` opened on the build context, together with the builder's
effective exclude patterns. Use a stable, eligible view for the entire call.
Case folding may conservatively exclude additional paths. Leave the
context nil for remote sources or uncertain exclusions. There is no fallback
to the current directory.

- BuildKit parses the instructions. Start at the selected stage and follow
  earlier stages through inheritance, copies and bind mounts. Copies add
  ordered mappings. A bind mount only applies to the associated run.
- Shell syntax is parsed without running scripts. Follow literal calls and
  package scripts, preserve their phase and conditional branches, and ignore
  uncalled functions. Manifest parsers read direct dependencies. Lockfiles
  supply presence evidence only.
- Keep declaration, installation request and command reference separate.
  Static analysis cannot confirm installation or execution. Prefer a compiler
  output linked to the startup command over a base image hint. Track the
  runtime separately when the language is uncertain.
- Limit Dockerfiles to 256 KiB, context opens to eight regular files,
  text inputs to 64 KiB each and nested calls to two. Reserve two file reads
  for runtime commands. Reject symlink traversal.
  The analyzer also bounds path probes, traversed steps and repeated parsing.
  It never walks a directory, contacts a registry or reads build secrets.
- The output uses catalog IDs, bounded numbers and booleans. It excludes
  raw paths, private names, file contents, arguments and error text. Inspect
  the encoded output in tests when adding a rule.

## Language inference

Rules revision 5 keeps schema 1 and uses the existing catalog. A Node, Bun or
Deno base identifies the runtime. The selected entrypoint, project and build
output determine whether there is evidence for JavaScript or TypeScript.
For SvelteKit, follow a Vite build with the Node adapter and a typed
server hook. Match an extensionless Nest output, a Bun executable built
from a single typed entry or an inherited distroless Node launch. When
TypeScript accepts JavaScript inputs, look for the corresponding source
file before attributing the selected output.
For Next.js, check the matched project’s manifest and conventional page or
layout filenames. A standalone server file is generated JavaScript and can
come from either source language. Ignore a TypeScript dependency on its own.

Track literal esbuild and tsup entries, along with conventional output
paths for selected Nx, Turbo and Vite+ builds. Match workspace files to the
project that supplied the launch file. Only check source filenames and
manifest metadata. Opaque generated JavaScript can yield a known runtime
with an unknown source language. The same applies to JVM and .NET images.

Follow literal npm workspaces and filtered pnpm builds and deployments.
A matching typed main and launch script can identify custom compiler output.
Nuxt and Analog require server-specific project evidence and the expected
launch path. Trace local Deno tasks, Firebase function entries and PM2
launches. A custom Next.js launcher is a lower-confidence signal.
An unrelated frontend, tsconfig or development dependency alone cannot
establish the language of a JavaScript server.

Follow forwarding commands such as cross-env, gosu and su-exec.
For Supervisor, inspect enabled programs and literal includes. Match a
`*.conf` include against explicit copy destinations. For s6-svscan, check
run files in explicitly copied and conventional service directories.
Do not enumerate the context. A down marker skips the associated service.
FrankenPHP supplies a PHP hint. Its own version is not the PHP major.

The tool list is limited to 16 observations. When space runs out, preserve
startup and release commands first. Drop implicit shells and repeated
observations before discarding distinct build tools where possible.

A literal absolute path from a stage ARG or ENV can supply the leading component of
a working directory, copy destination or stage source. Local COPY sources
accept literal paths, a supported basename pattern and declared Linux
platform selectors with known values. The caller must supply effective
automatic platform arguments. Never use the host architecture as a guess.
A local ADD of the context root follows the same checks as COPY.

When a startup executable resolves to a local file larger than 64 KiB,
check the Go linker metadata of little-endian ELF64 executables. This
covers ordinary Go 1.18+ Linux builds with an inline version and a
`.go.buildinfo` section. Require random access and bound reads to 512
section headers, 16 KiB of section names and a short version header.
The result uses the existing `compile_output` evidence ID. The binary,
version text, module names and build settings stay local. Missing files,
unsupported layouts and files generated by the remote builder cannot
supply this evidence.

Follow literal Go output names, named Cargo binaries, published .NET
assemblies, Gradle launchers and Mix releases to the selected process.
Check the default or named Make target and its direct prerequisites for
simple compiler recipes. Track xx-go, standard Go installation paths and
matching package names for builds of multiple commands. A cargo-chef
recipe can carry a binary name into a later build. One wildcard in a
Cargo target directory can match a computed target with a known profile
and binary. Maven and Gradle JARs require a packaging command and a
single recognized source language in the corresponding project.
A copy of certificates, frontend assets or an unused binary cannot
establish the server language.
A simple cp or mv can transfer compiler evidence to a renamed executable.
For cross builds, match named binaries and targets. Identical opaque Cargo
target expressions can match without executing them. A single wildcard in
a COPY basename is checked only against the requested name.
All context probes use the same ignore checks and shared limits as script and
manifest resolution. The analyzer never evaluates Make, Gradle or project code.

This is a static approximation. Dynamic dispatch, arbitrary shell expansion,
generated or downloaded files, ambiguous workspaces, external stage contents,
custom executable search paths and defaults from an image's metadata may
be unavailable. A successful parse can still yield an unknown language.
Run `go test -race ./internal/deploystack` to exercise the synthetic cases.
