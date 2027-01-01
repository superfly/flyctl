package deploystack

import (
	"path"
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

// Ensure only the selected Go target, package or installed program can
// establish the language of the binary copied into the runtime stage.
func TestGoBuildPaths(t *testing.T) {
	for _, tc := range []struct{ build, src, want string }{
		{"make", "/src/server", "go"},
		{"make ui", "/src/server", "unknown"},
		{"make clean build", "/src/server", "go"},
		{"make build OUT=elsewhere", "/src/server", "unknown"},
		{"xx-go build -o /out/api", "/out/api", "go"},
		{"go build -o /out/ ./cmd/...", "/out/api", "go"},
		{"go build -o /out/ ./cmd/...", "/out/worker", "unknown"},
		{"go install .", "/go/bin/service", "go"},
	} {
		in := Input{Dockerfile: []byte("FROM golang AS b\nWORKDIR /src\nCOPY . .\nRUN " + tc.build + "\nFROM scratch\nRUN mkdir /app\nCOPY --from=b " + tc.src + " /app\nENTRYPOINT [\"/entry.sh\"]\nCOPY entry.sh /entry.sh"),
			Context: fixture(map[string]string{
				"entry.sh": "#!/bin/sh\nset -- /app/" + path.Base(tc.src) + " \"$@\"\nexec \"$@\"",
				"go.mod":   "module example.com/service\n", "cmd/api/main.go": "",
				"Makefile": "OUT := server\n.PHONY: build\nbuild: $(OUT) # package\n$(OUT): go.mod\n\tgo build -o $(OUT) .\nui:\n\tnpm run build\n",
			})}
		if s := analyze(t, in); s.Language != tc.want {
			t.Errorf("%s -> %s: %+v", tc.build, tc.src, s)
		}
	}
}

// Ensure cargo-chef transfers only metadata, a real compilation selects
// its named bin, and the target wildcard cannot match another profile.
func TestCargoRecipe(t *testing.T) {
	for _, tc := range []struct{ step, src, want string }{
		{"", "/app/target/*/release/web", "unknown"},
		{"RUN cargo build --release --target \"$(cat /platform)\"", "/app/target/*/release/web", "rust"},
		{"RUN cargo build --release --target \"$(cat /platform)\"", "/app/target/*/debug/web", "unknown"},
		{"RUN cargo build --release --target \"$(cat /platform)\"", "/app/target/*/release/unrelated", "unknown"},
		{"RUN cargo build --release --target=$ARCH-linux && cp /app/target/$ARCH-linux/release/web /bin/site", "/bin/site", "rust"},
	} {
		in := Input{Dockerfile: []byte("FROM rust AS plan\nCOPY Cargo.toml /Cargo.toml\nRUN cargo chef prepare --recipe-path plan.json\nFROM rust AS build\nWORKDIR /app\nCOPY --from=plan /plan.json plan.json\nRUN cargo chef cook --recipe-path plan.json\n" + tc.step + "\nFROM scratch\nCOPY --from=build " + tc.src + " /web\nCMD [\"/web\"]"),
			Context: fixture(map[string]string{"Cargo.toml": "[package]\nname='service'\n[[bin]]\nname='web'\npath='src/main.rs'"})}
		if s := analyze(t, in); s.Language != tc.want {
			t.Errorf("%s -> %s: %+v", tc.step, tc.src, s)
		}
	}
}

// Ensure a launched JAR inherits the packaged project's source language,
// while an unrelated archive or a mixed source tree remains ambiguous.
func TestJVMSource(t *testing.T) {
	for _, tc := range []struct{ file, extra, output, want string }{
		{"src/main/java/Main.java", "", "target/*.jar", "java"},
		{"src/main/kotlin/Main.kt", "", "target/*.jar", "kotlin"},
		{"src/main/java/Main.java", "src/main/kotlin/Main.kt", "target/*.jar", "unknown"},
		{"src/main/java/Main.java", "", "target/other.jar", "unknown"},
		{"src/test/java/Main.java", "", "target/*.jar", "unknown"},
	} {
		files := map[string]string{"pom.xml": "<project><artifactId>server</artifactId></project>", tc.file: ""}
		if tc.extra != "" {
			files[tc.extra] = ""
		}
		in := Input{Dockerfile: []byte("FROM maven AS build\nWORKDIR /app\nCOPY . .\nRUN mvn -B package\nFROM eclipse-temurin:21\nCOPY --from=build /app/" + tc.output + " /app.jar\nCMD java -jar /app.jar"), Context: fixture(files)}
		if s := analyze(t, in); s.Language != tc.want || s.Runtime != "jvm" {
			t.Errorf("%+v: %+v", tc, s)
		}
	}
}

// Ensure an extra Cargo binary doesn't hide the default main, and a
// renamed main or opt-out doesn't invent a second executable.
func TestCargoDefaultBin(t *testing.T) {
	for _, tc := range []struct{ manifest, want string }{
		{"[[bin]]\nname='migrate'", "rust"},
		{"[[bin]]\nname='service'\npath='src/main.rs'", "unknown"},
		{"autobins=false\n[[bin]]\nname='migrate'", "unknown"},
	} {
		in := Input{Dockerfile: []byte("FROM alpine AS b\nWORKDIR /src\nCOPY . .\nRUN cargo build --release\nFROM scratch\nCOPY --from=b /src/target/release/api /api\nCMD [\"/api\"]"),
			Context: fixture(map[string]string{"Cargo.toml": "[package]\nname='api'\n" + tc.manifest, "src/main.rs": ""})}
		if s := analyze(t, in); s.Language != tc.want {
			t.Fatalf("%s: %+v", tc.manifest, s)
		}
	}
}

// Ensure Make merges prerequisite-only declarations and never guesses a
// default recipe past an unresolved target or an explicit default goal.
func TestMakeSelectedTarget(t *testing.T) {
	for _, tc := range []struct{ prefix, want string }{
		{"", "go"}, {".DEFAULT_GOAL := ui\n", "unknown"}, {"$(TARGET):\n", "unknown"},
	} {
		in := Input{Dockerfile: []byte("FROM alpine\nCOPY . .\nRUN make\nCMD [\"/api\"]"), Context: fixture(map[string]string{"Makefile": tc.prefix + "build:\n\tgo build -o api .\nbuild: generate\nui:\n\techo ui\n"})}
		if s := analyze(t, in); s.Language != tc.want {
			t.Fatalf("%s: %+v", tc.prefix, s)
		}
	}
}

// Ensure directory destinations preserve the artifact basename without
// treating an opaque generated directory as a single file.
func TestArtifactDirectories(t *testing.T) {
	for _, tc := range []struct{ build, copy, launch, want string }{
		{"cargo build --release --bin api --target $TARGET", "/src/target/*/release/api /usr/local/bin", "api", "rust"},
		{"mvn package && cp target/app.jar /out/", "/out/app.jar /app.jar", "java -jar /app.jar", "java"},
		{"npm run build", "/src/build /srv/app", "node /srv/app/index.js", "unknown"},
	} {
		in := Input{Dockerfile: []byte("FROM alpine AS b\nWORKDIR /src\nCOPY . .\nRUN " + tc.build + "\nFROM alpine\nRUN mkdir -p /srv/app\nCOPY --from=b " + tc.copy + "\nCMD " + tc.launch), Context: fixture(map[string]string{
			"pom.xml": "<project><artifactId>app</artifactId></project>", "src/main/java/Main.java": "",
		})}
		if s := analyze(t, in); s.Language != tc.want {
			t.Fatalf("%+v: %+v", tc, s)
		}
	}
}

// Ensure a Maven reactor selector that can't identify one module still
// records root dependencies without attributing its sources to the JAR.
func TestMavenReactor(t *testing.T) {
	in := Input{Dockerfile: []byte("FROM alpine\nCOPY . .\nRUN mvn -pl api,shared package\nCMD java -jar target/api.jar"), Context: fixture(map[string]string{
		"pom.xml": "<project><artifactId>api</artifactId><dependencies><dependency><groupId>org.springframework.boot</groupId></dependency></dependencies></project>", "src/main/java/Main.java": "",
	})}
	if s := analyze(t, in); s.Language != "unknown" || !slices.Contains(s.Frameworks, "spring") {
		t.Fatalf("reactor: %+v", s)
	}
}
