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
- Limit Dockerfiles to 256 KiB, context reads to eight regular text files
  of at most 64 KiB each, and nested calls to two. Reserve two file reads
  for runtime commands. Reject symlink traversal.
  The analyzer also bounds path probes, traversed steps and repeated parsing.
  It never walks a directory, contacts a registry or reads build secrets.
- The output uses catalog IDs, bounded numbers and booleans. It excludes
  raw paths, private names, file contents, arguments and error text. Inspect
  the encoded output in tests when adding a rule.

## Language inference

Rules revision 3 keeps schema 1 and uses the existing catalog. A Node, Bun or
Deno base identifies the runtime. The selected entrypoint, project and build
output determine whether there is evidence for JavaScript or TypeScript.
For Next.js, check the matched project’s manifest and conventional page or
layout filenames. A standalone server file is generated JavaScript and can
come from either source language. Ignore a TypeScript dependency on its own.

Track literal esbuild and tsup entries, along with conventional output
paths for selected Nx and Turbo builds. Match workspace files to the
project that supplied the launch file. Only check source filenames and
manifest metadata. Opaque generated JavaScript can yield a known runtime
with an unknown source language. The same applies to JVM and .NET images.

Follow forwarding commands such as cross-env, gosu and su-exec. A literal
absolute path from a stage ARG or ENV can supply the leading component of
a working directory, copy destination or stage source. Local COPY sources
still require literal paths or a supported basename pattern.

Follow literal Go output names (including simple Go recipes on the selected
Make target), named Cargo binaries, published .NET assemblies, Gradle launchers
and Mix release paths to the process that uses them. A copy of certificates,
frontend assets or an unused binary cannot establish the server language.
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
