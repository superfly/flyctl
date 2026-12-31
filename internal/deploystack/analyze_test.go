package deploystack

import (
	"encoding/json"
	"io/fs"
	"slices"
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
	if err := json.Unmarshal([]byte(raw), &s); err != nil || s.Schema != 1 || s.Rules != 1 {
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
	s := analyze(t, Input{Dockerfile: []byte(dockerfile + "CMD sh run"), Context: files})
	if len(files.opened) != maxFiles || !slices.Contains(s.Reasons, "limit") {
		t.Fatalf("opened %v: %+v", files.opened, s)
	}
	checkTools(t, s, tool{"ffmpeg", "final_stage", "invoke", false}, tool{"ffmpeg", "startup", "start", false})
}
