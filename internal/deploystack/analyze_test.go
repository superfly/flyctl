package deploystack

import (
	"encoding/json"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

func analyze(t *testing.T, in Input) summary {
	t.Helper()
	raw := Analyze(in)
	if len(raw) > maxSummary || strings.Contains(raw, "SENTINEL") {
		t.Fatalf("invalid summary: %s", raw)
	}
	var s summary
	if err := json.Unmarshal([]byte(raw), &s); err != nil || s.Schema != 1 || s.Rules != 4 {
		t.Fatalf("bad wire format: %s (%v)", raw, err)
	}

	return s
}

func fixture(files map[string]string) fstest.MapFS {
	f := fstest.MapFS{}
	for k, v := range files {
		f[k] = &fstest.MapFile{Data: []byte(v)}
	}
	return f
}

func checkTools(t *testing.T, s summary, want ...tool) {
	t.Helper()
	for _, v := range want {
		if !slices.Contains(s.Tools, v) {
			t.Errorf("missing %+v in %+v", v, s)
		}
	}
}

// Ensure only a selected executable can carry the builder language through
// a stage copy, including a numeric reference and an inherited filesystem.
func TestSelectedTarget(t *testing.T) {
	in := Input{Dockerfile: []byte(`ARG GO_VERSION=1.25
FROM golang:$GO_VERSION AS build
WORKDIR /code
COPY . .
RUN go build -o bin/service ./cmd
FROM build AS unused
RUN apt-get install chromium
FROM scratch AS product
COPY --from=0 /code/bin/service /srv
ENTRYPOINT ["/srv"]
FROM product AS release
FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /certs
COPY myapp /
CMD ["/myapp"]`)}
	s := analyze(t, in)
	if s.Language != "unknown" {
		t.Fatalf("certificate copy attributed to builder: %+v", s)
	}
	in.Target = "release"
	s = analyze(t, in)
	if s.Language != "go" || s.Confidence != "high" || !slices.Contains(s.Evidence, "compile_output") {
		t.Fatalf("lost artifact: %+v", s)
	}
	for _, v := range s.Tools {
		if v.ID == "chromium" {
			t.Fatal("included unreachable stage")
		}
	}
	in.Target = "nonexistent"
	if s = analyze(t, in); s.Analysis != "unavailable" || s.Language != "unknown" {
		t.Fatalf("fell back to last stage: %+v", s)
	}
}

// Ensure a script reached through a renamed stage copy can forward CMD to a
// package script and declare, request and use the same tool independently.
func TestScriptAndManifest(t *testing.T) {
	in := Input{Dockerfile: []byte(`FROM node:22 AS build
WORKDIR /app
COPY . .
RUN npm run build
FROM node:22-slim
WORKDIR /app
COPY --from=build /app/package.json .
COPY --from=build /app/dist ./dist
COPY --from=build /app/bin/start /entry
RUN npm install prisma@5
RUN apt-get install -y ffmpeg=6
HEALTHCHECK CMD curl -f http://SENTINEL
ENTRYPOINT ["/entry"]
CMD ["npm","start"]`),
		Context: fixture(map[string]string{
			"bin/start":     "#!/bin/bash -e\n# chromium\nunused() { chromium; }\nmigrate() { npx prisma migrate deploy; }\nif [ -n \"$SENTINEL\" ]; then migrate; fi\nexec \"$@\"\n",
			"package.json":  `{"name":"SENTINEL","dependencies":{"@nestjs/core":"10","@prisma/client":"5","@SENTINEL/private":"1"},"scripts":{"start":"node dist/main.js","build":"tsc","unused":"chromium"}}`,
			"tsconfig.json": `{"compilerOptions":{"outDir":"dist"}}`,
		}), Release: []string{"npx", "prisma", "migrate", "deploy"}}
	s := analyze(t, in)
	if s.Language != "typescript" || s.Runtime != "node" || s.Major != 22 || s.Confidence != "high" || !slices.Equal(s.Frameworks, []string{"nestjs"}) {
		t.Fatalf("inference: %+v", s)
	}
	checkTools(t, s, tool{"prisma", "project", "declared", false}, tool{"prisma", "final_stage", "install_requested", false},
		tool{"prisma", "startup", "migrate", true}, tool{"prisma", "release", "migrate", false}, tool{"ffmpeg", "final_stage", "install_requested", false}, tool{"curl", "healthcheck", "invoke", false})
	for _, v := range s.Tools {
		if v.ID == "chromium" {
			t.Fatalf("unused command: %+v", v)
		}
	}
}

// Ensure an asset build contributes tooling without determining the runtime
// of a static server or a Ruby service, including process overrides.
func TestAssetBuilder(t *testing.T) {
	in := Input{Dockerfile: []byte(`FROM node AS assets
WORKDIR /src
COPY . .
RUN npm run build
FROM nginx AS static
COPY --from=assets /src/build /usr/share/nginx/html
FROM ruby:3
WORKDIR /app
COPY --from=assets /src/build /app/public
COPY Gemfile .
CMD ["node","obsolete.js"]`),
		Context:   fixture(map[string]string{"package.json": `{"scripts":{"build":"vite build"},"dependencies":{"react":"1"}}`, "Gemfile": "gem 'rails'\n"}),
		Processes: [][]string{{"bundle", "exec", "puma"}}}
	s := analyze(t, in)
	if s.Language != "ruby" || !slices.Contains(s.Frameworks, "rails") {
		t.Fatalf("runtime: %+v", s)
	}
	checkTools(t, s, tool{"npm", "build", "invoke", false})
	in.Target, in.Processes = "static", nil
	s = analyze(t, in)
	if s.Language != "unknown" || s.Workload != "static" || s.Runtime == "node" {
		t.Fatalf("static: %+v", s)
	}
}

// Ensure command parsing respects the point of each COPY, a temporary mount,
// shell quoting, literal working directories and conditional control flow.
func TestBuildScript(t *testing.T) {
	in := Input{Dockerfile: []byte(`FROM alpine AS tools
COPY helper /opt/helper
FROM python
WORKDIR /app
RUN --mount=type=bind,from=tools,source=/opt,target=/tools bash /tools/helper
RUN <<EOF
echo "apt install chromium"
pip install -r requirements.txt
EOF
COPY . .
RUN cd ops && . ./setup
RUN python -m pip install -r requirements.txt
CMD ["uvicorn","main:app"]`), Context: fixture(map[string]string{
		"helper":           "apk add ffmpeg\n",
		"ops/setup":        "#!/bin/sh\nset -e\npip install numpy==1.2\n",
		"requirements.txt": "-r deps/app.txt\n-c constraints.txt\npandas==1.0\n",
		"deps/app.txt":     "fastapi[standard]\n",
		"constraints.txt":  "torch==1\n",
	})}
	s := analyze(t, in)
	if s.Language != "python" || !slices.Contains(s.Frameworks, "fastapi") || !slices.Contains(s.Reasons, "missing_file") {
		t.Fatalf("manifest or ordering: %+v", s)
	}
	checkTools(t, s, tool{"numpy", "final_stage", "install_requested", true}, tool{"ffmpeg", "final_stage", "install_requested", false}, tool{"pandas", "project", "declared", false})
	for _, v := range s.Tools {
		if v.ID == "torch" || v.ID == "chromium" {
			t.Errorf("spurious tool: %+v", v)
		}
	}
}

// Ensure a workspace path resolves to just that project. Script cycles must
// stop within the shared depth bound without executing unreferenced hooks.
func TestWorkspaceAndCycles(t *testing.T) {
	in := Input{Dockerfile: []byte("FROM node\nCOPY . .\nCMD npm --workspace ./api start"), Context: fixture(map[string]string{
		"api/package.json": `{"scripts":{"start":"./start"},"dependencies":{"express":"^4.0"}}`,
		"api/start":        "#!/bin/bash\nnpm start\n",
		"package.json":     `{"dependencies":{"next":"1"}}`,
	})}
	s := analyze(t, in)
	if !slices.Contains(s.Reasons, "limit") || !slices.Equal(s.Frameworks, []string{"express"}) {
		t.Fatalf("workspace: %+v", s)
	}
}

type observedFS struct {
	fstest.MapFS
	opened []string
}

func (f *observedFS) Open(name string) (fs.File, error) {
	f.opened = append(f.opened, name)
	return f.MapFS.Open(name)
}

// Ensure an unrestricted copy does not authorize ignored files, symlinks,
// special files, dynamic command names, unrelated files or oversized scripts.
func TestRestrictedFiles(t *testing.T) {
	files := &observedFS{MapFS: fixture(map[string]string{
		"private/run": "curl SENTINEL", "allowed": "echo SENTINEL", "big": strings.Repeat("x", maxFileSize+1),
		"unrelated": "curl SENTINEL", "skip.sh": "curl SENTINEL",
	})}
	files.MapFS["link"] = &fstest.MapFile{Mode: fs.ModeSymlink, Data: []byte("private")}
	files.MapFS["pipe"] = &fstest.MapFile{Mode: fs.ModeNamedPipe}
	in := Input{Dockerfile: []byte(`FROM alpine
WORKDIR /app
COPY --exclude=skip.sh . .
RUN sh private/run; sh link/run; sh pipe; sh $SENTINEL; sh big; sh skip.sh
RUN sh allowed`), Context: files, Excludes: []string{"private", "allowed", "!allowed"}}
	s := analyze(t, in)
	if s.Analysis != "partial" || !slices.Equal(files.opened, []string{"allowed"}) {
		t.Fatalf("opened %v, result %+v", files.opened, s)
	}
}

// Ensure bad input yields bounded evidence and no raw diagnostics. Repeated
// aliases are collapsed and excess observations are explicitly marked.
func TestBounds(t *testing.T) {
	for _, raw := range []string{"FROM\n# SENTINEL", strings.Repeat("x", 256<<10+1), "FROM node\nRUN echo 'SENTINEL"} {
		if s := analyze(t, Input{Dockerfile: []byte(raw)}); s.Analysis == "complete" {
			t.Fatalf("bad input marked complete: %+v", s)
		}
	}
	s := analyze(t, Input{Dockerfile: []byte("FROM registry.SENTINEL/private\nRUN apk add " + strings.Join(tools, " ") + " SENTINEL")})
	if len(s.Tools) != 16 || !slices.Contains(s.Reasons, "truncated") {
		t.Fatalf("limits: %+v", s)
	}
}

// Ensure manifest declarations stay separate from install requests and
// startup references, with no development or indirect dependencies counted.
func TestManifestEvidence(t *testing.T) {
	for _, tc := range []struct{ file, content, run, framework string }{
		{"pyproject.toml", "[project]\ndependencies=['Django>=4']\n[dependency-groups]\ndev=['torch']", "python app.py", "django"},
		{"go.mod", "module test\nrequire github.com/gin-gonic/gin v1.0.0\nrequire github.com/labstack/echo/v4 v4.1.1 // indirect\n", "go build -o app .", "gin"},
		{"Cargo.toml", "[package]\nname='example'\n[dependencies]\naxum='1'\n[dev-dependencies]\nactix-web='1'", "cargo build --release", "axum"},
		{"mix.exs", "defp deps do\n [\n  {:phoenix, \"~> 1.7\"}\n ]\nend", "mix deps.get", "phoenix"},
		{"composer.json", `{"require":{"laravel/framework":"*"},"require-dev":{"symfony/framework-bundle":"1"},"scripts":{"test":["SENTINEL"]}}`, "composer install", "laravel"},
		{"pom.xml", `<project><dependencies><dependency><groupId>org.springframework.boot</groupId></dependency></dependencies></project>`, "mvn package", "spring"},
		{"web.csproj", `<Project Sdk="Microsoft.NET.Sdk.Web"/>`, "dotnet publish web.csproj", "aspnet"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			cmd := "RUN " + tc.run
			if tc.file == "pyproject.toml" {
				cmd = "CMD " + tc.run
			}
			s := analyze(t, Input{Dockerfile: []byte("FROM alpine\nCOPY . .\n" + cmd), Context: fixture(map[string]string{tc.file: tc.content})})
			if !slices.Equal(s.Frameworks, []string{tc.framework}) {
				t.Fatalf("manifest inference: %+v", s)
			}
			for _, v := range s.Tools {
				if v.ID == "torch" {
					t.Fatal("included a development dependency")
				}
			}
		})
	}
}

// Ensure the same file can be revisited in distinct phases without reopening
// it, and new files beyond the per-build limit are never opened.
func TestReadBudget(t *testing.T) {
	files := &observedFS{MapFS: fixture(map[string]string{"run": "ffmpeg -version"})}
	dockerfile := "FROM alpine\nCOPY . .\nRUN sh run\n"
	for _, name := range strings.Fields("a b c d e f g h i j") {
		files.MapFS[name] = &fstest.MapFile{Data: []byte("echo ok")}
		dockerfile += "RUN sh " + name + "\n"
	}
	s := analyze(t, Input{Dockerfile: []byte(dockerfile + "CMD sh run && sh f && sh g && sh h"), Context: files})
	if len(files.opened) != maxFiles || !slices.Equal(files.opened[maxFiles-2:], []string{"f", "g"}) || !slices.Contains(s.Reasons, "limit") {
		t.Fatalf("opened %v: %+v", files.opened, s)
	}
	checkTools(t, s, tool{"ffmpeg", "final_stage", "invoke", false}, tool{"ffmpeg", "startup", "start", false})
}

// Ensure a stage directory is merged at its destination, including generated
// files, and a later copy preserves an earlier manifest unless it replaces it.
func TestMergedDirectories(t *testing.T) {
	in := Input{Dockerfile: []byte(`FROM node AS build
WORKDIR /app
COPY package.json tsconfig.json ./
COPY src/ ./
RUN npm run build
FROM node
WORKDIR /app
COPY --from=build /app .
COPY --from=build /app/dist ./dist/
CMD ["node","--enable-source-maps","dist/main.js"]`),
		Context: fixture(map[string]string{
			"package.json":  `{"scripts":{"build":"tsc"},"dependencies":{"express":"1"}}`,
			"tsconfig.json": "{ // generated\n \"compilerOptions\":{\"outDir\":\"dist\",},}",
			"src/index.ts":  "// app",
		})}
	s := analyze(t, in)
	if s.Language != "typescript" || !slices.Equal(s.Frameworks, []string{"express"}) {
		t.Fatalf("merged directory: %+v", s)
	}
	in.Context.(fstest.MapFS)["src/package.json"] = &fstest.MapFile{Data: []byte(`{"dependencies":{"next":"1"}}`)}
	s = analyze(t, in)
	// The replacement removes the build script. Only Node is known
	// from the generated dist/main.js path.
	if s.Language != "unknown" || s.Runtime != "node" || !slices.Equal(s.Frameworks, []string{"nextjs"}) {
		t.Fatalf("replacement: %+v", s)
	}
}

// Ensure mounts mask older sources for just one instruction and a copied
// binary can be recognized by its installed name in the final search path.
func TestMountAndBinary(t *testing.T) {
	s := analyze(t, Input{Dockerfile: []byte(`FROM golang AS build
WORKDIR /app
COPY helper .
RUN --mount=type=bind,source=empty,target=/app sh helper
RUN go build -o /run-app .
FROM debian
COPY --from=build /run-app /usr/local/bin/
CMD ["run-app"]`), Context: fixture(map[string]string{"helper": "apt install chromium"})})
	if s.Language != "go" || s.Confidence != "high" || !slices.Contains(s.Reasons, "missing_file") {
		t.Fatalf("compiler output: %+v", s)
	}
	for _, v := range s.Tools {
		if v.ID == "chromium" {
			t.Fatal("read hidden script")
		}
	}
}

// Ensure shell option operands are skipped, chained cd changes the selected
// project, and trailing selectors cannot attribute the root to a workspace.
func TestProjectSelection(t *testing.T) {
	files := fixture(map[string]string{
		"package.json":     `{"scripts":{"start":"chromium"},"dependencies":{"next":"1"}}`,
		"web/package.json": `{"scripts":{"start":"node index.js"},"dependencies":{"express":"1"}}`,
	})
	for _, cmd := range []string{"true && cd web && npm start", "npm start --prefix web", "npm run start --workspace=./web", "pnpm --filter=./web start", "npm run start --workspace=web", "pnpm --filter=api start"} {
		s := analyze(t, Input{Dockerfile: []byte("FROM node\nCOPY . .\nSHELL [\"/bin/bash\",\"-euo\",\"pipefail\",\"-c\"]\nCMD " + cmd), Context: files})
		if strings.Contains(cmd, "=web") || strings.Contains(cmd, "=api") {
			if len(s.Frameworks) != 0 || !slices.Contains(s.Reasons, "dynamic_path") {
				t.Errorf("%s: %+v", cmd, s)
			}
		} else if !slices.Equal(s.Frameworks, []string{"express"}) {
			t.Errorf("%s: %+v", cmd, s)
		}
	}
}

// Ensure multiple processes get equal weight and an explicit final exec
// supersedes helpers and image defaults even without a known source language.
func TestProcessLanguages(t *testing.T) {
	in := Input{Dockerfile: []byte("ARG BASE=python:3\nFROM $BASE\nCOPY . ."),
		Context:   fixture(map[string]string{"requirements.txt": "flask", "Gemfile": "group(:development, :test) do # dev gems\n gem 'sqlite3'\nend\ngem 'rails'\ngem 'redis', :group => :test"}),
		Processes: [][]string{{"python", "worker.py"}, {"bundle", "exec", "puma"}}}
	s := analyze(t, in)
	if s.Language != "mixed" || s.Runtime != "unknown" || !slices.Contains(s.Frameworks, "rails") {
		t.Fatalf("mixed: %+v", s)
	}
	for _, v := range s.Tools {
		if v.ID == "sqlite" || v.ID == "redis" {
			t.Fatal("development gem")
		}
	}
	for _, tc := range []struct{ cmd, lang, runtime string }{
		{"python migrate.py; exec bundle exec puma", "ruby", "ruby"},
		{"java -jar app.jar", "unknown", "jvm"}, {"dotnet app.dll", "unknown", "dotnet"},
		{"deno run --allow-net main.ts", "typescript", "deno"}, {"bun run app.ts", "typescript", "bun"},
		{"bun --smol run index.ts", "typescript", "bun"}, {"tini -g -- uv run --no-dev uvicorn main:app", "python", "python"},
	} {
		in.Processes = [][]string{{"sh", "-c", tc.cmd}}
		s = analyze(t, in)
		if s.Language != tc.lang || s.Runtime != tc.runtime || s.Major != map[string]uint8{"python": 3}[tc.runtime] {
			t.Errorf("%s: %+v", tc.cmd, s)
		}
	}
	in.Processes = nil
	in.BuildArgs = map[string]string{"BASE": "ruby:3.4"}
	if s = analyze(t, in); s.Language != "ruby" || s.Major != 3 {
		t.Fatalf("base override: %+v", s)
	}
}

// Ensure startup survives a busy build, inherited installs retain their
// final image phase, and a local document root is classified as static.
func TestFinalImageEvidence(t *testing.T) {
	s := analyze(t, Input{Dockerfile: []byte("FROM alpine AS builder\nRUN apk add " + strings.Join(tools, " ") +
		"\nFROM nginx AS base\nRUN apk add ffmpeg\nFROM base\nCOPY --from=builder /data /data\nCOPY . /usr/share/nginx/html\nCMD [\"nginx\"]")})
	if s.Workload != "static" || len(s.Tools) > 16 || !slices.Contains(s.Reasons, "truncated") {
		t.Fatalf("workload and cap: %+v", s)
	}
	checkTools(t, s, tool{"ffmpeg", "final_stage", "install_requested", false}, tool{"nginx", "startup", "start", false})
}

// Ensure alternate spellings cannot open excluded files on a host that
// accepts mixed-case names or canonically equivalent Unicode forms.
func TestSpellingAliases(t *testing.T) {
	files := &observedFS{MapFS: fixture(map[string]string{"Private/run": "curl SENTINEL", "Public/run": "git version", "Cafe\u0301/run": "curl SENTINEL"})}
	analyze(t, Input{Dockerfile: []byte("FROM alpine\nCOPY --exclude=public . .\nRUN sh Private/run; sh Public/run; sh Cafe\u0301/run"), Context: files, Excludes: []string{"private", "Café"}})
	if len(files.opened) != 0 {
		t.Fatalf("opened %v", files.opened)
	}
}

// Ensure a copied tree keeps its directory identity after the builder
// changes its working directory. The runtime wrapper must resolve via PATH.
func TestCopiedTreeEntrypoint(t *testing.T) {
	s := analyze(t, Input{Dockerfile: []byte(`ARG BASE="node:22"
FROM $BASE AS source
COPY . /app
WORKDIR /app/web
FROM $BASE
WORKDIR /srv
COPY --from=source /app .
COPY launch.sh /usr/local/bin
ENTRYPOINT ["launch.sh"]
CMD ["npm","start"]`), Context: fixture(map[string]string{
		"launch.sh":    "#!/bin/sh\nnpx -y prisma migrate deploy\nexec \"$@\"",
		"package.json": `{"scripts":{"start":"node server.ts"}}`,
	})})
	if s.Language != "typescript" || s.Major != 22 || !slices.Contains(s.Flags, "shell_wrapper") {
		t.Fatalf("entrypoint: %+v", s)
	}
	checkTools(t, s, tool{"prisma", "startup", "migrate", false})
}

// Ensure project selection and relative inheritance take precedence over
// the root TypeScript configuration, without discarding a shared runtime.
func TestProjectOutput(t *testing.T) {
	in := Input{Dockerfile: []byte(`FROM node:22
WORKDIR /srv
COPY . .
SHELL ["/bin/bash","-ceuo","pipefail"]
RUN npm exec -- tsc -p web/tsconfig.build.json`), Context: fixture(map[string]string{
		"tsconfig.json":           `{"compilerOptions":{"noEmit":true}}`,
		"web/tsconfig.build.json": `{"extends":"../config/base","compilerOptions":{"noEmit":false}}`,
		"config/base.json":        `{"compilerOptions":{"outDir":"../dist","noEmit":true}}`,
	}), Processes: [][]string{{"node", "dist/main.js"}}}
	if s := analyze(t, in); s.Language != "typescript" {
		t.Fatalf("project output: %+v", s)
	}
	in.Processes = append(in.Processes, []string{"node", "other.js"})
	if s := analyze(t, in); s.Language != "mixed" || s.Runtime != "node" || s.Major != 22 {
		t.Fatalf("shared runtime: %+v", s)
	}
}

// Ensure a long list of build-time path probes cannot exhaust the startup
// reserve, and returning to the previous directory finds the Go artifact.
func TestProbeReserve(t *testing.T) {
	var dockerfile strings.Builder
	dockerfile.WriteString("FROM golang AS build\nWORKDIR /app\n")
	for i := 0; i < 60; i++ {
		dockerfile.WriteString("COPY packages/" + strconv.Itoa(i) + "/package.json ./\n")
	}
	dockerfile.WriteString(`RUN cd web && npm ci && cd - && go build -o app
FROM debian
COPY --from=build /app/app /usr/local/bin
COPY start.sh /start.sh
CMD ["/start.sh"]`)
	s := analyze(t, Input{Dockerfile: []byte(dockerfile.String()), Context: fixture(map[string]string{"start.sh": "#!/bin/sh\nexec app"})})
	if s.Language != "go" || !slices.Contains(s.Reasons, "limit") || !slices.Contains(s.Flags, "shell_wrapper") {
		t.Fatalf("startup reserve: %+v", s)
	}
}

// Ensure a negated ignore pattern cannot re-include a differently cased
// on-disk file even if this host resolves both names to the same inode.
func TestIgnoredAliasOnHost(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for actual, requested := range map[string]string{"public": "Public", "Start.sh": "start.sh", "Keep": "keep"} {
		if err := root.WriteFile(actual, []byte("curl SENTINEL"), 0600); err != nil {
			t.Fatal(err)
		}
		s := analyze(t, Input{Dockerfile: []byte("FROM alpine\nCOPY . .\nRUN sh " + requested), Context: root.FS(), Excludes: []string{"*", "!" + requested}})
		if slices.Contains(s.Evidence, "script") {
			t.Fatalf("opened excluded file %q", actual)
		}
		if _, err := root.Stat(requested); err == nil && !slices.Contains(s.Reasons, "ignored_file") {
			t.Fatalf("alias %q not identified: %+v", requested, s)
		}
	}
}

// Ensure copying emitted JavaScript into the workdir preserves its manifest
// and shell wrapper. Direct TS execution must not claim compiler evidence.
func TestEmittedFiles(t *testing.T) {
	in := Input{Dockerfile: []byte(`FROM node AS build
WORKDIR /app
COPY . .
RUN npx tsc
FROM node
WORKDIR /app
COPY package.json start.sh ./
COPY --from=build /app/dist ./
ENTRYPOINT ["./start.sh"]`), Context: fixture(map[string]string{
		"package.json":  `{"scripts":{"start":"node main.js"},"dependencies":{"express":"1"}}`,
		"tsconfig.json": `{"compilerOptions":{"outDir":"dist"}}`,
		"start.sh":      "#!/bin/sh\nif [ -f x ]; then :; fi\nexec npm start",
	})}
	s := analyze(t, in)
	if s.Analysis != "complete" || s.Language != "typescript" || !slices.Contains(s.Evidence, "ts_compile_output") || !slices.Contains(s.Frameworks, "express") {
		t.Errorf("copied output: %+v", s)
	}
	in.Processes = [][]string{{"deno", "run", "main.ts"}}
	if s := analyze(t, in); s.Language != "typescript" || slices.Contains(s.Evidence, "ts_compile_output") {
		t.Errorf("direct TypeScript: %+v", s)
	}
}

// Ensure a Next.js bundle is attributed to the app that produced it.
// A compiler dependency or config file alone cannot identify the language.
func TestNextStandalone(t *testing.T) {
	in := Input{Dockerfile: []byte(`FROM node AS build
WORKDIR /src
COPY . .
RUN npm run build
FROM node:22
WORKDIR /app
COPY --from=build /src/.next/standalone ./
CMD ["node","server.js"]`), Context: fixture(map[string]string{
		"package.json":       `{"dependencies":{"next":"1"},"devDependencies":{"typescript":"1"},"scripts":{"build":"next build"}}`,
		"tsconfig.json":      `{"compilerOptions":{"noEmit":true}}`,
		"src/app/layout.tsx": "SENTINEL",
	})}
	if s := analyze(t, in); s.Language != "typescript" || s.Major != 22 || !slices.Contains(s.Evidence, "ts_compile_output") {
		t.Fatalf("standalone app: %+v", s)
	}
	in.Processes = [][]string{{"node", "helper.js"}}
	if s := analyze(t, in); s.Language != "javascript" {
		t.Fatalf("unrelated startup: %+v", s)
	}
	in.Processes = nil
	in.Excludes = []string{"src/app"}
	if s := analyze(t, in); s.Language != "unknown" || slices.Contains(s.Evidence, "ts_compile_output") {
		t.Fatalf("excluded app: %+v", s)
	}
}

// Ensure runtime hints, launch arguments and explicit overrides remain
// distinct, including TypeScript loaders and independently started workers.
func TestRuntimeLanguageEvidence(t *testing.T) {
	for _, tc := range []struct{ dockerfile, lang, rt string }{
		{"FROM node:24", "unknown", "node"},
		{"FROM alpine\nCMD deno run --allow-net https://example.org/SENTINEL.ts", "typescript", "deno"},
		{"FROM node\nCMD ts-node -r paths/register main.ts", "typescript", "node"},
		{"FROM node\nCMD tsx --env-file=.env main.ts", "typescript", "node"},
		{"FROM denoland/deno:2\nCMD [\"run\",\"--allow-net\",\"main.ts\"]", "typescript", "deno"},
		{"FROM example.org/deno\nCMD [\"run\",\"main.ts\"]", "unknown", "deno"},
		{"FROM denoland/deno\nENTRYPOINT []\nCMD [\"run\",\"main.ts\"]", "unknown", "deno"},
		{"FROM node\nCMD node service.cts", "typescript", "node"},
		{"FROM oven/bun\nCMD bun run service.mts", "typescript", "bun"},
		{"FROM node\nCMD tsx worker.ts", "typescript", "node"},
		{"FROM node\nCMD concurrently -k -n web,worker 'node app.js' 'tsx worker.ts'", "mixed", "node"},
		{"FROM node\nCMD concurrently --unknown 'tsx worker.ts'", "unknown", "node"},
		{"FROM scratch\nENTRYPOINT [\"dumb-init\",\"--\"]\nCMD [\"node\",\"app.js\"]", "javascript", "node"},
	} {
		if s := analyze(t, Input{Dockerfile: []byte(tc.dockerfile)}); s.Language != tc.lang || s.Runtime != tc.rt {
			t.Errorf("%s: %+v", tc.dockerfile, s)
		}
	}
}

// Ensure only a project with a TypeScript route and matching package
// start script can supply a weak hint behind an opaque JS wrapper.
func TestWrappedNextStart(t *testing.T) {
	ctx := fixture(map[string]string{
		"package.json":  `{"dependencies":{"next":"1"},"scripts":{"start":"next start"}}`,
		"tsconfig.json": "{}", "app/page.tsx": "SENTINEL",
		"entry.js": "#!/usr/bin/env node\nprocess.exit(0)",
	})
	in := Input{Dockerfile: []byte(`FROM oven/bun
WORKDIR /app
COPY . .
ENTRYPOINT ["./entry.js"]
CMD ["bun","run","start"]`), Context: ctx}
	if s := analyze(t, in); s.Language != "typescript" || s.Confidence != "low" || s.Runtime != "bun" {
		t.Fatalf("missing weak hint: %+v", s)
	}
	ctx["package.json"].Data = []byte(`{"dependencies":{"next":"1"},"scripts":{"start":"node helper.js"}}`)
	if s := analyze(t, in); s.Language != "unknown" {
		t.Fatalf("unrelated package command: %+v", s)
	}
}

// Ensure a wrapper's fallback process is reachable only if some branch
// can fall through the dispatcher.
func TestExhaustiveDispatch(t *testing.T) {
	in := Input{Dockerfile: []byte("FROM alpine\nCOPY entry.sh /\nCMD [\"/entry.sh\"]")}
	for _, tc := range []struct{ other, lang string }{{"else exit 1;", "typescript"}, {"", "python"}} {
		in.Context = fixture(map[string]string{"entry.sh": "if test -f config; then exec tsx server.ts; " + tc.other + " fi\nexec python app.py"})
		if s := analyze(t, in); s.Language != tc.lang {
			t.Errorf("dispatch %q: %+v", tc.other, s)
		}
	}
}

// Ensure inline command lists preserve sibling evidence and allow one
// nested package script while still bounding recursive command lists.
func TestConcurrentLaunchers(t *testing.T) {
	in := Input{Dockerfile: []byte("FROM node\nCOPY package.json .\nCMD npm start"), Context: fixture(map[string]string{
		"package.json": `{"scripts":{"start":"concurrently 'npm run web' 'python app.py'","web":"tsx index.ts"}}`,
	})}
	if s := analyze(t, in); s.Language != "mixed" || slices.Contains(s.Reasons, "limit") {
		t.Fatalf("nested launch: %+v", s)
	}
	in.Processes = [][]string{{"sh", "-c", "if check; then node app.js; else concurrently vite tailwind; fi"}}
	if s := analyze(t, in); s.Language != "javascript" {
		t.Fatalf("lost alternate command: %+v", s)
	}
	in.Processes = [][]string{{"concurrently", "concurrently vite"}}
	if s := analyze(t, in); !slices.Contains(s.Reasons, "limit") {
		t.Fatalf("nested command lists: %+v", s)
	}
}

// Ensure a known CLR assembly plus an unrecognized one cannot establish
// multiple source languages.
func TestPartiallyRecognizedProcesses(t *testing.T) {
	in := Input{Dockerfile: []byte("FROM scratch\nRUN dotnet publish Server.csproj -o /app"),
		Processes: [][]string{{"dotnet", "/app/Server.dll"}, {"dotnet", "/other/Jobs.dll"}}}
	if s := analyze(t, in); s.Language != "csharp" || s.Runtime != "dotnet" || s.Confidence == "high" {
		t.Fatalf("unresolved sibling: %+v", s)
	}
}

// Ensure a project-relative standalone server and a Bun start script
// with Next.js flags both use the app's own source language.
func TestNestedNextApp(t *testing.T) {
	in := Input{Dockerfile: []byte(`FROM node AS build
WORKDIR /src
COPY . .
FROM node
WORKDIR /srv
COPY --from=build /src/apps/web/.next/standalone ./
CMD ["node","apps/web/server.js"]`), Context: fixture(map[string]string{
		"apps/web/package.json":  `{"dependencies":{"next":"1"},"scripts":{"start":"next start -p 3000"}}`,
		"apps/web/tsconfig.json": "{}", "apps/web/pages/index.tsx": "SENTINEL",
	})}
	if s := analyze(t, in); s.Language != "typescript" || s.Runtime != "node" {
		t.Fatalf("nested standalone server: %+v", s)
	}
	in.Dockerfile = []byte("FROM oven/bun:1\nWORKDIR /srv\nCOPY apps/web .\nCMD bun run start")
	if s := analyze(t, in); s.Language != "typescript" || s.Runtime != "bun" || s.Major != 1 {
		t.Fatalf("Next on Bun: %+v", s)
	}
}
