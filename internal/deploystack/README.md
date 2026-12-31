# Local deploy stack analysis

`Analyze` accepts one selected Dockerfile, an optional target, and the effective
process and release commands as argument arrays. It returns a versioned JSON
string bounded to 2 KiB. No deploy path calls this package yet.

A caller that can establish which files the builder receives may supply an
`os.Root.FS()` opened on the build context, together with the builder's
effective exclude patterns. Keep the root open for the call. Leave the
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
  of at most 64 KiB each, and nested calls to two. Reject symlink traversal.
  The analyzer also bounds path probes, traversed steps and repeated parsing.
  It never walks a directory, contacts a registry or reads build secrets.
- The output uses catalog IDs, bounded numbers and booleans. It excludes
  raw paths, private names, file contents, arguments and error text. Inspect
  the encoded output in tests when adding a rule.

This is a static approximation. Dynamic dispatch, arbitrary shell expansion,
generated or downloaded files, ambiguous workspaces, external stage contents,
and defaults from an image's metadata may be unavailable. Treat missing
evidence as unknown. A successful parse can still yield an unknown language.
Run `go test -race ./internal/deploystack` to exercise the synthetic cases.
