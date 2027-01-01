package deploystack

import (
	"slices"
	"strings"
	"testing"
)

// Ensure generated JavaScript can be linked to the selected typed server.
// Excluding the supporting file must remove the inference in every case.
func TestTypedServerBuilds(t *testing.T) {
	for _, tc := range []struct {
		name, instructions, required string
		files                        map[string]string
	}{
		{"nuxt", `RUN nuxi build
FROM node
COPY --from=build /app/.output /srv
CMD ["/srv/server/index.mjs"]`, "src/server/tsconfig.json", map[string]string{
			"package.json":   `{"dependencies":{"nuxt":"3"},"devDependencies":{"typescript":"5"}}`,
			"nuxt.config.ts": "SENTINEL", "tsconfig.json": "{}", "src/server/tsconfig.json": "{}",
		}},
		{"analog", `RUN ng build
CMD node dist/analog/server/index.mjs`, "src/main.server.ts", map[string]string{
			"package.json":  `{"dependencies":{"@analogjs/platform":"1","typescript":"5"}}`,
			"tsconfig.json": "{}", "src/main.server.ts": "SENTINEL",
		}},
		{"vp", `RUN pnpm exec vp run --filter web --filter api bundle
FROM node
COPY --from=build /app/apps/api/dist /api
CMD node /api/index.mjs`, "apps/api/src/index.ts", map[string]string{
			"apps/api/package.json": `{"name":"api"}`, "apps/api/tsconfig.json": "{}", "apps/api/src/index.ts": "SENTINEL",
			"apps/web/src/index.ts": "SENTINEL", "apps/web/tsconfig.json": "{}",
		}},
		{"npm", `RUN npm run build --workspace=api
CMD node api/dist/index.js`, "api/src/index.ts", map[string]string{
			"package.json":     `{"workspaces":["api"]}`,
			"api/package.json": `{"name":"@org/api","main":"src/index.ts","devDependencies":{"typescript":"5"},"scripts":{"build":"node build.mjs","start":"node --require register dist/index.js"}}`,
			"api/src/index.ts": "SENTINEL", "api/tsconfig.json": "{}",
		}},
		{"nest", `RUN npm run build --ws
FROM node
COPY --from=build /app/dist /srv
CMD node /srv/api/main.js`, "backend/tsconfig.build.json", map[string]string{
			"package.json": `{"workspaces":["web","backend"]}`, "backend/package.json": `{"scripts":{"build":"nest build"}}`,
			"backend/tsconfig.json": "{}", "backend/tsconfig.build.json": `{"extends":"./tsconfig.json","compilerOptions":{"outDir":"../dist/api"}}`,
			"web/package.json": `{"scripts":{"build":"vite build"}}`,
		}},
		{"deploy", `RUN pnpm --filter backend run build && pnpm --filter backend deploy --prod --legacy /prod
FROM node
WORKDIR /run
COPY --from=build /prod .
CMD node --run start`, "backend/tsconfig.json", map[string]string{
			"backend/package.json":  `{"name":"backend","scripts":{"build":"nest build","start":"node dist/main"}}`,
			"backend/tsconfig.json": `{"compilerOptions":{"outDir":"dist"}}`,
		}},
		{"firebase", `RUN npm --prefix functions run build
CMD firebase emulators:start`, "firebase.json", map[string]string{
			"firebase.json":           `{"functions":{"source":"functions"}}`,
			"functions/package.json":  `{"main":"lib/index.js","scripts":{"build":"tsc"}}`,
			"functions/tsconfig.json": `{"compilerOptions":{"outDir":"lib"}}`,
		}},
		{"pm2", `CMD pm2 start dist/index.js`, "lib/index.ts", map[string]string{
			"package.json":  `{"devDependencies":{"typescript":"5"},"scripts":{"build":"tsc && npm run copy"}}`,
			"tsconfig.json": `{"compilerOptions":{"outDir":"dist"}}`,
			"lib/index.ts":  "SENTINEL",
		}},
		{"next", `RUN npm run build
CMD npx tsx server.js`, "src/app/layout.tsx", map[string]string{
			"package.json": `{"dependencies":{"next":"14"},"scripts":{"build":"next build"}}`,
			"server.js":    "SENTINEL", "tsconfig.json": "{}", "src/app/layout.tsx": "SENTINEL",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := &observedFS{MapFS: fixture(tc.files)}
			in := Input{Dockerfile: []byte("FROM node AS build\nWORKDIR /app\nCOPY . .\n" + tc.instructions), Context: files}
			if s := analyze(t, in); s.Language != "typescript" || s.Runtime != "node" {
				t.Fatalf("server: %+v", s)
			}
			for _, name := range files.opened {
				if typeScriptFile(name) {
					t.Fatalf("unexpected source read %s", name)
				}
			}
			in.Excludes = []string{tc.required}
			if s := analyze(t, in); s.Language == "typescript" {
				t.Fatalf("excluded %s: %+v", tc.required, s)
			}
		})
	}
}

// Ensure a selector for a different project, an unverified build or an
// unrelated frontend cannot supply TypeScript evidence to a JS server.
func TestUnrelatedTypedSources(t *testing.T) {
	files := fixture(map[string]string{
		"package.json":  `{"workspaces":["api"],"dependencies":{"nuxt":"3","typescript":"5","next":"14"},"scripts":{"build":"tsc --noEmit"}}`,
		"tsconfig.json": `{"compilerOptions":{"outDir":"dist"}}`, "server.js": "SENTINEL", "src/main.ts": "SENTINEL", "src/app/page.tsx": "SENTINEL",
		"apps/api/package.json": `{"name":"web"}`, "apps/api/src/index.ts": "SENTINEL", "apps/api/tsconfig.json": "{}",
		"api/package.json": `{"name":"web","scripts":{"build":"nest build","start":"node dist/main"}}`, "api/tsconfig.json": "{}",
		"nuxt.config.ts": "SENTINEL", "lib/index.ts": "SENTINEL",
	})
	for _, cmd := range []string{
		"RUN pnpm exec vp run --filter api bundle\nCMD node apps/api/dist/index.mjs",
		"RUN pnpm --filter api run build\nCMD node api/dist/main.js",
		"RUN nuxt build\nCMD node .output/server/index.mjs",
		"CMD pm2 start dist/index.js", "CMD npx tsx server.js", "CMD node server.js",
	} {
		if s := analyze(t, Input{Dockerfile: []byte("FROM node\nCOPY . .\n" + cmd), Context: files}); s.Language == "typescript" {
			t.Errorf("%s: %+v", cmd, s)
		}
	}
}

// Ensure Deno task forwarding only identifies the selected local program,
// leaving dynamic tasks, cycles and ignored main modules unclassified.
func TestDenoTaskSelection(t *testing.T) {
	for _, task := range []string{"deno run main.ts", "deno task permissions ./main.ts", "deno task preview", "deno run $ENTRY", "deno run main.js main.ts", "deno run main.ts && echo ok"} {
		files := &observedFS{MapFS: fixture(map[string]string{"main.ts": "SENTINEL", "deno.json": `{"tasks":{"permissions":"deno run --allow-net","preview":"` + task + `"}}`})}
		in := Input{Dockerfile: []byte("FROM denoland/deno:2\nADD . /app\nWORKDIR /app\nCMD [\"task\",\"preview\"]"), Context: files}
		want := strings.HasSuffix(task, "main.ts") && !strings.Contains(task, "main.js")
		if s := analyze(t, in); (s.Language == "typescript") != want || s.Runtime != "deno" || !slices.Equal(files.opened, []string{"deno.json"}) {
			t.Fatalf("%s: %v %+v", task, files.opened, s)
		}
		in.Excludes = []string{"main.ts"}
		if s := analyze(t, in); s.Language != "unknown" {
			t.Fatal(s)
		}
	}
}

// Ensure a workspace-wide build cannot attribute frontend dependencies to a
// backend, and skipped globs and unrecognized scripts remain visible.
func TestWorkspaceDeclarations(t *testing.T) {
	in := Input{Dockerfile: []byte("FROM node\nCOPY . .\nRUN npm run build --workspaces\nCMD node api/dist/index.js"), Context: fixture(map[string]string{
		"package.json":      `{"workspaces":["ui","packages/*","api"]}`,
		"ui/package.json":   `{"dependencies":{"react":"1","playwright":"1"},"scripts":{"build":"vite build"}}`,
		"api/package.json":  `{"scripts":{"build":"tsc"}}`,
		"api/tsconfig.json": `{"compilerOptions":{"outDir":"dist"}}`,
	})}
	s := analyze(t, in)
	if s.Language != "typescript" || len(s.Frameworks) != 0 || !slices.Contains(s.Reasons, "dynamic_path") || !slices.Contains(s.Reasons, "dynamic_command") {
		t.Fatal(s)
	}
	for _, tool := range s.Tools {
		if tool.ID == "playwright" {
			t.Fatal(s)
		}
	}
}

// Ensure a PM2 launch can use the compiler output from a previous stage
// without requiring the build-time configuration in the runtime image.
func TestPM2CompiledStage(t *testing.T) {
	in := Input{Dockerfile: []byte(`FROM node AS builder
WORKDIR /src
COPY . .
RUN tsc
FROM node
COPY --from=builder /src/dist /dist
CMD pm2 start /dist/index.js`), Context: fixture(map[string]string{"tsconfig.json": `{"compilerOptions":{"outDir":"dist"}}`})}
	if s := analyze(t, in); s.Language != "typescript" || s.Analysis != "complete" {
		t.Fatal(s)
	}
}

// Ensure deferred config resolution checks the actual inherited output
// directory and respects noEmit after the build read reservation kicks in.
func TestDeferredNestConfig(t *testing.T) {
	files := fixture(map[string]string{
		"tsconfig.build.json": `{"extends":"./tsconfig.json"}`,
		"tsconfig.json":       `{"compilerOptions":{"outDir":"lib"}}`,
		"a":                   "true", "b": "true", "c": "true", "d": "true", "e": "true",
	})
	in := Input{Dockerfile: []byte("FROM node\nWORKDIR /app\nCOPY . .\nRUN sh a; sh b; sh c; sh d; sh e; nest build\nCMD node lib/main.js"), Context: files}
	if s := analyze(t, in); s.Language != "typescript" || !slices.Contains(s.Reasons, "limit") {
		t.Fatal(s)
	}
	files["tsconfig.json"].Data = []byte(`{"compilerOptions":{"noEmit":true,"outDir":"lib"}}`)
	if s := analyze(t, in); s.Language == "typescript" {
		t.Fatal(s)
	}
}
