package deploystack

import "testing"

// Ensure the script or executable selected at launch is linked to its
// own build, including when only the generated output survives a copy.
func TestTypedServerOutputs(t *testing.T) {
	for _, tc := range []struct{ name, build, copy, launch, lang, runtime string }{
		{"adapter", "vite build", "build", "node build", "typescript", "node"},
		{"other bundle", "vite build", "build", "node dist/start.js", "unknown", "node"},
		{"bun binary", "bun build --compile src/app.tsx --outfile dist/web", "dist", "./dist/web", "typescript", "bun"},
		{"browser", "bun build src/app.tsx --outfile dist/web", "dist", "./dist/web", "unknown", "unknown"},
		{"nest", "nest build", "dist", "bun run dist/main", "typescript", "bun"},
		{"typescript", "npm run build", "dist", "node dist/start.js", "typescript", "node"},
		{"javascript", "npm run build", "dist", "node dist/script.js", "javascript", "node"},
		{"missing", "npm run build", "dist", "node dist/other.js", "unknown", "node"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := Input{Dockerfile: []byte("FROM node AS b\nWORKDIR /app\nCOPY . .\nRUN " + tc.build + "\nFROM alpine\nWORKDIR /app\nCOPY --from=b /app/" + tc.copy + " ./" + tc.copy + "/\nCMD " + tc.launch), Context: fixture(map[string]string{
				"package.json":        `{"devDependencies":{"@sveltejs/kit":"1","@sveltejs/adapter-node":"1"},"scripts":{"build":"run-s clean compile","clean":"rm -rf dist","compile":"tsc -p server.json"}}`,
				"src/hooks.server.ts": "", "src/app.tsx": "", "src/main.ts": "", "src/start.ts": "", "src/script.js": "",
				"server.json":   `{"extends":"./base","compilerOptions":{"outDir":"dist"}}`,
				"base.json":     `{"compilerOptions":{"allowJs":true,"rootDir":"src"}}`,
				"tsconfig.json": `{"compilerOptions":{"outDir":"dist"}}`,
			})}
			if s := analyze(t, in); s.Language != tc.lang || s.Runtime != tc.runtime {
				t.Fatalf("unexpected server: %+v", s)
			}
		})
	}
}

// Ensure a distroless Node CMD uses the inherited interpreter only when
// neither the image nor the caller has overridden the entrypoint.
func TestInheritedNode(t *testing.T) {
	in := Input{Dockerfile: []byte("FROM gcr.io/distroless/nodejs24-debian13:nonroot\nCMD [\"/app/index.ts\"]")}
	if s := analyze(t, in); s.Language != "typescript" || s.Runtime != "node" {
		t.Fatalf("inherited: %+v", s)
	}
	in.Processes = [][]string{{"/app/index.ts"}}
	if s := analyze(t, in); s.Language != "unknown" {
		t.Fatalf("override: %+v", s)
	}
}

// Ensure an inherited FrankenPHP image and its actual entrypoint survive
// a later PHP config copy, while a forwarded process can override PHP.
func TestFrankenPHP(t *testing.T) {
	in := Input{Dockerfile: []byte("FROM dunglas/frankenphp:1 AS base\nCOPY entry.sh /usr/local/bin/entry\nENTRYPOINT [\"entry\"]\nFROM base\nCOPY custom.ini $PHP_INI_DIR/conf.d/custom.ini\nCMD [\"frankenphp\", \"run\"]"), Context: fixture(map[string]string{"entry.sh": "#!/bin/sh\ncomposer install\nexec \"$@\""})}
	s := analyze(t, in)
	if s.Language != "php" || s.Runtime != "php" || s.Major != 0 {
		t.Fatalf("inherited: %+v", s)
	}
	checkTools(t, s, tool{"composer", "startup", "start", false})
	in.Processes = [][]string{{"go", "run", "."}}
	if s = analyze(t, in); s.Language != "go" {
		t.Fatalf("override: %+v", s)
	}
}

// Ensure allowJs follows the source tree and output extension without
// attributing a same-named root launcher or an ambiguous pair of inputs.
func TestMixedCompilerTree(t *testing.T) {
	for _, tc := range []struct{ src, launch, want string }{
		{"main.ts", "main", "typescript"}, {"main.tsx", "main.js", "typescript"},
		{"main.cts", "main.cjs", "typescript"}, {"main.mts", "main.mjs", "typescript"},
		{"main.js", "main.js", "unknown"},
	} {
		in := Input{Dockerfile: []byte("FROM node\nCOPY . .\nRUN tsc\nCMD node dist/" + tc.launch), Context: fixture(map[string]string{
			"tsconfig.json": "{\"include\":[\"src/**/*\"],\"compilerOptions\":{\"allowJs\":true,\"outDir\":\"dist\"}}",
			"main.js":       "", "src/" + tc.src: "",
		})}
		if s := analyze(t, in); s.Language != tc.want {
			t.Fatalf("%+v: %+v", tc, s)
		}
	}
}
