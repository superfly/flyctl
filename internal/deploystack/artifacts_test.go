package deploystack

import (
	"slices"
	"testing"
)

// Ensure compiled binaries follow their stage, output name and startup
// command, even when the output was renamed or installed on PATH.
func TestCompiledEntrypoints(t *testing.T) {
	for _, tc := range []struct {
		name, build, src, cmd, language string
	}{
		{"module", "go build -trimpath .", "/src/SENTINEL", "service", "go"},
		{"directory", "go build -o out/ ./cmd/server", "/src/out/server", "service", "go"},
		{"multiple", "go build ./...", "/src/SENTINEL", "service", "unknown"},
		{"make", "make build", "/src/out/daemon", "service", "go"},
		{"other recipe", "make ui", "/src/out/daemon", "service", "unknown"},
		{"dynamic make", "make dynamic", "/src/out/daemon", "service", "unknown"},
		{"workspace", "cargo build --bin=api -r", "/src/target/release/api", "service", "rust"},
		{"different binary", "cargo build --bin worker -r", "/src/target/release/api", "service", "unknown"},
		{"different process", "cargo build --bin api -r", "/src/target/release/api", "other", "unknown"},
		{"cross", "cargo build --target aarch64-linux --bin api --profile prod", "/src/target/aarch64-linux/prod/api", "service", "rust"},
		{"dynamic target", "cargo build --bin api --target $PLATFORM", "/src/target/debug/api", "service", "unknown"},
		{"cross wrapper", "xx-cargo build --release --bin api", "/src/target/link/api", "service", "rust"},
		{"unrelated copy", "xx-cargo build --release --bin api", "/opt/link/api", "service", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := Input{Dockerfile: []byte("FROM alpine AS build\nWORKDIR /src\nCOPY . .\nRUN " + tc.build +
				"\nFROM alpine\nCOPY --from=build " + tc.src + " /usr/local/bin/service\nCMD [\"" + tc.cmd + "\"]"),
				Context: fixture(map[string]string{
					"go.mod":     "module example.org/SENTINEL/v2\n",
					"Cargo.toml": "[workspace]\nmembers=['api']\n",
					"Makefile":   "build:\n\tCGO_ENABLED=0 go build -o out/daemon ./cmd/api\nui:\n\techo go build -o out/daemon\ndynamic:\n\tgo build -o $(OUT)\n",
				})}
			s := analyze(t, in)
			if s.Language != tc.language || (s.Language != "unknown") != slices.Contains(s.Evidence, "compile_output") {
				t.Fatalf("unexpected binary attribution: %+v", s)
			}
		})
	}
}

// Ensure single-level wildcard copies resolve the startup binary only and
// respect a replacement, exclusion or unrelated executable in the same tree.
func TestCompiledGlob(t *testing.T) {
	in := Input{Dockerfile: []byte(`FROM golang AS build
WORKDIR /src
RUN go build -o /out/server ./cmd/api
COPY bin/* /out/
FROM alpine
COPY --from=build /out/* /usr/local/bin/
CMD ["server"]`), Context: fixture(map[string]string{"bin/server": "#!/bin/sh\nexec python3 app.py"})}
	if s := analyze(t, in); s.Language != "python" {
		t.Fatalf("overwritten binary: %+v", s)
	}
	in.Excludes = []string{"bin/server"}
	if s := analyze(t, in); s.Language != "go" {
		t.Fatalf("excluded file replaced output: %+v", s)
	}
	in.Processes = [][]string{{"/usr/local/bin/subdir/server"}}
	if s := analyze(t, in); s.Language != "unknown" {
		t.Fatalf("glob walked subdirectories: %+v", s)
	}
}

// Ensure a publish operation is tied to a language-specific project and
// matching assembly. The CLR and the assembly suffix alone are ambiguous.
func TestPublishedAssemblies(t *testing.T) {
	for _, tc := range []struct{ project, cmd, lang string }{
		{"app.csproj", `"dotnet","public.dll"`, "csharp"},
		{"app.csproj", `"./public"`, "csharp"},
		{"app.csproj", `"dotnet","app.dll"`, "unknown"},
		{"service.fsproj", `"dotnet","service.dll"`, "fsharp"},
		{"", `"dotnet","service.dll"`, "fsharp"},
		{"", `"dotnet","shared.dll"`, "unknown"},
		{"", `"dotnet","other.dll"`, "unknown"},
	} {
		in := Input{Dockerfile: []byte("FROM scratch AS build\nWORKDIR /src\nCOPY . .\nRUN dotnet publish " + tc.project + " --output=/out\n" +
			"FROM scratch\nWORKDIR /app\nCOPY --from=build /out .\nCMD [" + tc.cmd + "]"), Context: fixture(map[string]string{
			"app.csproj":     `<Project><PropertyGroup><AssemblyName>public</AssemblyName></PropertyGroup></Project>`,
			"service.fsproj": "<Project/>", "shared.csproj": "<Project/>", "shared.fsproj": "<Project/>",
		})}
		if s := analyze(t, in); s.Language != tc.lang || s.Runtime != "dotnet" {
			t.Errorf("project %q command %q: %+v", tc.project, tc.cmd, s)
		}
	}
}

// Ensure generated launchers require evidence from the matching build,
// including a Java main class or an Elixir release with a server overlay.
func TestDistributionLaunchers(t *testing.T) {
	for _, tc := range []struct{ build, src, exe, language string }{
		{"mix release example", "/src/_build/$MIX_ENV/rel/example", "example", "elixir"},
		{"mix release", "/src/_build/prod/rel/example", "server", "elixir"},
		{"mix release other", "/src/_build/prod/rel/example", "example", "unknown"},
		{"mix compile", "/src/_build/prod/rel/example", "server", "unknown"},
		{"./gradlew installDist", "/src/build/install/app", "app", "java"},
		{"./gradlew installDist", "/src/build/install/app", "Other", "unknown"},
		{"./gradlew build", "/src/build/install/app", "Main", "unknown"},
	} {
		in := Input{Dockerfile: []byte("FROM scratch AS builder\nWORKDIR /src\nCOPY . .\nRUN " + tc.build +
			"\nFROM scratch\nWORKDIR \"/app\"\nCOPY --from=builder " + tc.src + " ./\nCMD [\"/app/bin/" + tc.exe + "\"]"),
			Context: fixture(map[string]string{"rel/overlays/bin/server": "#!/bin/sh", "build.gradle": "mainClass.set('demo.Main')", "src/main/java/demo/Main.java": "SENTINEL"})}
		if s := analyze(t, in); s.Language != tc.language {
			t.Errorf("%s %s: %+v", tc.build, tc.exe, s)
		}
		in.Excludes = []string{"src/main/java", "rel/overlays"}
		if s := analyze(t, in); tc.exe != "example" && s.Language != "unknown" {
			t.Errorf("excluded launcher: %+v", s)
		}
	}
}

// Ensure ordinary compiler flags do not discard an otherwise resolvable
// output or link the root binary when Cargo selected a different package.
func TestCompilerSelection(t *testing.T) {
	for _, tc := range []struct{ command, output, want string }{
		{"go build -installsuffix cgo ./", "api", "go"},
		{"cargo build -p api -r", "target/release/api", "rust"},
		{"cargo build --package=other -r", "target/release/api", "unknown"},
	} {
		in := Input{Dockerfile: []byte("FROM alpine\nWORKDIR /src\nCOPY . .\nRUN " + tc.command + "\nCMD [\"./" + tc.output + "\"]"),
			Context: fixture(map[string]string{"go.mod": "module example.org/api\n", "Cargo.toml": "[package]\nname='api'\n"})}
		if s := analyze(t, in); s.Language != tc.want {
			t.Errorf("%s: %+v", tc.command, s)
		}
	}
}

// Ensure the release tree merges with a previously copied wrapper and
// a custom output path cannot establish the default release location.
func TestReleaseWrapper(t *testing.T) {
	for _, tc := range []struct{ options, lang string }{{"--overwrite", "elixir"}, {"app --path /custom", "unknown"}} {
		in := Input{Dockerfile: []byte("FROM alpine AS build\nWORKDIR /src\nCOPY . .\nRUN mix release " + tc.options +
			"\nFROM alpine\nCOPY start.sh /app/\nCOPY --from=build /src/_build/prod/rel/app /app/\nCMD [\"/app/start.sh\"]"),
			Context: fixture(map[string]string{"start.sh": "exec /app/bin/app start"})}
		if s := analyze(t, in); s.Language != tc.lang || !slices.Contains(s.Evidence, "script") {
			t.Errorf("%s: %+v", tc.options, s)
		}
	}
}

// Ensure staging copies, renamed binaries and cross-target releases follow
// only selected compiler outputs through the final stage.
func TestStagedArtifacts(t *testing.T) {
	for _, tc := range []struct{ build, src, want string }{
		{"go build -o svc && cp svc /out/", "/out/svc", "go"},
		{"go build -o svc && cp replacement svc", "/src/svc", "unknown"},
		{"dotnet publish src/api.csproj -c Release -f net9.0", "/src/src/bin/Release/net9.0/publish/api", "csharp"},
		{"go build -o svc && mv svc /out/api", "/src/svc", "unknown"},
		{"go build -o svc && cp other /out/api", "/out/api", "unknown"},
		{"cargo zigbuild --bin server --bin worker --target t1 --target t2 --release", "/src/target/t2/release/worker", "rust"},
		{"cargo zigbuild --bin server --target t1 --release", "/src/target/t2/release/server", "unknown"},
		{"cargo auditable zigbuild --bin server --release --target $(cat target.txt) && cp target/$(cat target.txt)/release/server /out/api", "/out/api", "rust"},
		{"cargo build --bin server --release --target $ARCH && cp target/$OTHER/release/server /out/api", "/out/api", "unknown"},
		{"cargo build --bin server --release --target $ARCH && cp target/$ARCH/release/worker /out/api", "/out/api", "unknown"},
		{"make server", "/src/api", "go"},
		{"dotnet publish src/api.csproj -c Release -f net9.0", "/src/src/bin/Release/net9.0/api", "csharp"},
	} {
		in := Input{Dockerfile: []byte("FROM alpine AS build\nWORKDIR /src\nCOPY . .\nRUN " + tc.build +
			"\nFROM scratch\nARG ROOT=/app\nCOPY --from=build " + tc.src + " ${ROOT}/bin\nCMD [\"/app/bin\"]"),
			Context: fixture(map[string]string{"Makefile": "server:\n\tGOOS=$(OS) go build -ldflags \"$(FLAGS)\" -o api .\n"})}
		if s := analyze(t, in); s.Language != tc.want {
			t.Errorf("%s: %+v", tc.build, s)
		}
	}
}

// Ensure later copies and effective build arguments win over declarations
// made when the compiler output was staged.
func TestArtifactReplacement(t *testing.T) {
	in := Input{Dockerfile: []byte(`FROM alpine AS build
WORKDIR /src
RUN go build -o api ./cmd/api && cp api /out/
FROM alpine
ARG PREFIX=/usr/bin
COPY --from=build /out/api ${PREFIX}/web
COPY replacement /usr/bin/web
CMD ["/usr/bin/web"]`), Context: fixture(map[string]string{"replacement": "#!/bin/sh\nexec python app.py"})}
	if s := analyze(t, in); s.Language != "python" {
		t.Fatal(s)
	}
	in.Excludes = []string{"replacement"}
	if s := analyze(t, in); s.Language != "go" {
		t.Fatal(s)
	}
	in.BuildArgs = map[string]string{"PREFIX": "/opt"}
	if s := analyze(t, in); s.Language != "unknown" {
		t.Fatal(s)
	}
}

// Ensure a missing executable in a generated directory does not hide an
// actual compiler output later on PATH.
func TestGeneratedDirectoryOnPath(t *testing.T) {
	in := Input{Dockerfile: []byte(`FROM alpine AS build
RUN go build -o /build/usr/local/bin/web ./cmd/server
FROM scratch
COPY --from=build /build/ /
CMD ["web"]`)}
	if s := analyze(t, in); s.Language != "go" {
		t.Fatal(s)
	}
}
