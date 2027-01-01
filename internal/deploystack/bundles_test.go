package deploystack

import (
	"slices"
	"testing"
)

// Ensure bundlers and workspace builds link the specific server to its
// source project. A different output or a frontend build cannot do so.
func TestBundleSelection(t *testing.T) {
	for _, tc := range []struct{ build, output, entry, want string }{
		{"esbuild apps/api/src/main.ts --bundle --outfile=out/api.js", "out", "api.js", "typescript"},
		{"esbuild apps/api/src/main.ts --outfile=out/api.js", "out", "other.js", "javascript"},
		{"tsup apps/api/src/main.ts", "dist", "main.js", "typescript"},
		{"tsup apps/api/src/main.ts apps/web/src/main.js", "dist", "main.js", "unknown"},
		{"npx nx run api:build:production", "dist/apps/api", "main.js", "typescript"},
		{"npx nx run web:build", "dist/apps/api", "main.js", "unknown"},
		{"nx run-many -t build", "apps/api/dist", "main", "typescript"},
		{"yarn turbo build", "apps/api/dist", "main.js", "typescript"},
		{"yarn turbo build --filter=web", "apps/api/dist", "main.js", "unknown"},
	} {
		t.Run(tc.build, func(t *testing.T) {
			in := Input{Dockerfile: []byte("FROM node AS builder\nWORKDIR /src\nCOPY . .\nRUN " + tc.build +
				"\nFROM node:22\nWORKDIR /srv\nCOPY --from=builder /src/" + tc.output + "/ ./\nCMD [\"node\",\"" + tc.entry + "\"]"),
				Context: fixture(map[string]string{"apps/api/src/main.ts": "SENTINEL", "apps/api/tsconfig.json": "{}", "apps/web/src/main.js": "SENTINEL"})}
			s := analyze(t, in)
			if s.Language != tc.want || s.Runtime != "node" || slices.Contains(s.Evidence, "ts_compile_output") != (tc.want == "typescript") {
				t.Fatalf("bundle: %+v", s)
			}
			in.Excludes = []string{"apps/api/src"}
			if s = analyze(t, in); s.Language == "typescript" {
				t.Fatalf("excluded source: %+v", s)
			}
		})
	}
}

// Ensure unresolved generated files and JVM packages identify only their
// runtime. Preloads and shell wrapper operands must not become entrypoints.
func TestLauncherOperands(t *testing.T) {
	for _, tc := range []struct {
		image, command, language, runtime string
		major                             uint8
	}{
		{"node:20", "node dist/server.js", "unknown", "node", 20},
		{"node:22", "node --run start", "unknown", "node", 22},
		{"node:18", "cross-env MODE=prod node server.js", "javascript", "node", 18},
		{"oven/bun:1", "bun --preload hook.js api.ts", "typescript", "bun", 1},
		{"oven/bun:1", "bun --preload helper.ts server.js", "javascript", "bun", 1},
		{"alpine", "setpriv --reuid=1000 -- python3 app.py", "python", "python", 0},
		{"alpine", "setpriv --reuid python3 other", "unknown", "unknown", 0},
		{"tomcat:10-jre21", "catalina.sh run", "unknown", "jvm", 21},
		{"tomcat:10", "catalina.sh run", "unknown", "jvm", 0},
		{"mcr.microsoft.com/dotnet/runtime-deps:9.0", "./server", "unknown", "dotnet", 9},
	} {
		s := analyze(t, Input{Dockerfile: []byte("FROM " + tc.image + "\nCMD " + tc.command)})
		if s.Language != tc.language || s.Runtime != tc.runtime || s.Major != tc.major {
			t.Errorf("%s: %+v", tc.command, s)
		}
	}
}

// Ensure a privilege switch preserves argv, a helper cannot override an
// exhaustive exec dispatcher, and package globs honor ignore rules.
func TestForwardedPackageStart(t *testing.T) {
	in := Input{Dockerfile: []byte(`FROM node
ENV ROOT="/srv"
WORKDIR $ROOT
COPY package*.json ./
COPY launch.sh /launch.sh
ENTRYPOINT ["/launch.sh"]
CMD ["npm","start"]`), Context: fixture(map[string]string{
		"package.json": `{"scripts":{"start":"cross-env PORT=80 node index.ts"}}`,
		"launch.sh": `#!/bin/sh
node helpers.js
if check; then exec gosu "$USER" "$@"; else exec su-exec app "$@"; fi`,
	})}
	if s := analyze(t, in); s.Language != "typescript" || !slices.Contains(s.Evidence, "package_start") {
		t.Fatal(s)
	}
	in.Excludes = []string{"package.json"}
	if s := analyze(t, in); s.Language != "unknown" || slices.Contains(s.Evidence, "package_start") {
		t.Fatal(s)
	}
}
