package scanner

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scanFiles writes files into a fresh directory and scans it as fly launch
// does, from inside that directory.
func scanFiles(t *testing.T, files map[string]string) *SourceInfo {
	t.Helper()

	si, err := scanFilesErr(t, files)
	require.NoError(t, err)

	return si
}

func scanFilesErr(t *testing.T, files map[string]string) (*SourceInfo, error) {
	t.Helper()
	t.Setenv("OPT_OUT_GITHUB_ACTIONS", "1")

	dir := t.TempDir()
	for name, contents := range files {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(contents), 0o644))
	}
	previousDir, err := os.Getwd()
	require.NoError(t, err)
	t.Chdir(dir)
	defer func() { require.NoError(t, os.Chdir(previousDir)) }()

	return Scan(dir, &ScannerConfig{Mode: "launch"})
}

// Scan picks the first scanner that recognizes the source, so the order of
// the scanners decides what kind of app a directory is. These cases pin down
// the families and the order. Scanners that run a toolchain while scanning
// (Rails, Phoenix, Laravel, JavaScript) have their own tests.
func TestScanDetectsFamily(t *testing.T) {
	const (
		goMod      = "module example.com/app\n\ngo 1.22\n"
		dockerfile = "FROM alpine\nEXPOSE 3000\n"
		django     = "Django==5.0\n"
	)
	cargo := func(dep string) string {
		return "[package]\nname = \"hello\"\nversion = \"0.1.0\"\n\n[dependencies]\n" + dep + " = \"1\"\n"
	}

	t.Run("nothing", func(t *testing.T) {
		t.Chdir(filepath.Join("testdata", "readme-only"))
		dir, err := os.Getwd()
		require.NoError(t, err)
		si, err := Scan(dir, &ScannerConfig{Mode: "launch"})
		require.NoError(t, err)
		assert.Nil(t, si)
	})

	for _, tc := range []struct {
		name       string
		files      map[string]string
		wantFamily string
		wantPort   int
	}{
		{name: "Dockerfile", files: map[string]string{"Dockerfile": dockerfile}, wantFamily: "Dockerfile", wantPort: 3000},
		{name: "Containerfile", files: map[string]string{"Containerfile": dockerfile}, wantFamily: "Dockerfile", wantPort: 3000},
		{name: "Go", files: map[string]string{"go.mod": goMod, "go.sum": ""}, wantFamily: "Go", wantPort: 8080},
		{name: "Rust", files: map[string]string{"Cargo.toml": cargo("serde")}, wantFamily: "Rust", wantPort: 8080},
		{name: "Rocket", files: map[string]string{"Cargo.toml": cargo("rocket")}, wantFamily: "Rocket", wantPort: 8080},
		{name: "Actix Web", files: map[string]string{"Cargo.toml": cargo("actix-web")}, wantFamily: "Actix Web", wantPort: 8080},
		{name: "Axum", files: map[string]string{"Cargo.toml": cargo("axum")}, wantFamily: "Axum", wantPort: 8080},
		{name: "Deno", files: map[string]string{"deno.json": "{}\n"}, wantFamily: "Deno", wantPort: 8080},
		{name: "static", files: map[string]string{"index.html": "<h1>hi</h1>\n"}, wantFamily: "Static", wantPort: 8080},
		{name: "Django", files: map[string]string{"requirements.txt": django}, wantFamily: "Django", wantPort: 8000},
		{name: "ignored Django input beside compiled requirements", files: map[string]string{"requirements.txt": "fastapi[standard]\n", "requirements.in": django}, wantFamily: "FastAPI", wantPort: 8000},
		{name: "Windows-only Django in requirements.in", files: map[string]string{"requirements.in": "fastapi[standard]\nDjango; sys_platform == 'win32'\n"}, wantFamily: "FastAPI", wantPort: 8000},
		{name: "Django addon alone in requirements.in", files: map[string]string{"requirements.in": "fastapi[standard]\ndjango-environ\n"}, wantFamily: "FastAPI", wantPort: 8000},
		{name: "Bridgetown", files: map[string]string{"Gemfile": "gem 'bridgetown'\n"}, wantFamily: "Bridgetown"},
		{name: "Lucky", files: map[string]string{"shard.yml": "dependencies:\n  lucky:\n"}, wantFamily: "Lucky"},

		// A framework scanner beats a Dockerfile: the framework knows how
		// to deploy and may bring a better Dockerfile.
		{
			name:       "Django with a Dockerfile",
			files:      map[string]string{"requirements.txt": django, "Dockerfile": dockerfile},
			wantFamily: "Django", wantPort: 8000,
		},
		// A Dockerfile beats a language scanner: it says how to build.
		{
			name:       "Go with a Dockerfile",
			files:      map[string]string{"go.mod": goMod, "go.sum": "", "Dockerfile": dockerfile},
			wantFamily: "Dockerfile", wantPort: 3000,
		},
		{
			name:       "static site with a Dockerfile",
			files:      map[string]string{"index.html": "<h1>hi</h1>\n", "Dockerfile": dockerfile},
			wantFamily: "Dockerfile", wantPort: 3000,
		},
		// An index.html in a Go repo (docs, templates) doesn't make it static.
		{
			name:       "Go with an index.html",
			files:      map[string]string{"go.mod": goMod, "go.sum": "", "index.html": "<h1>hi</h1>\n"},
			wantFamily: "Go", wantPort: 8080,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			si := scanFiles(t, tc.files)

			require.NotNil(t, si)
			assert.Equal(t, tc.wantFamily, si.Family)
			if tc.wantPort != 0 {
				assert.Equal(t, tc.wantPort, si.Port)
			}
		})
	}
}

func TestScanDockerfilePort(t *testing.T) {
	for _, tc := range []struct {
		name       string
		dockerfile string
		want       int
	}{
		{name: "EXPOSE", dockerfile: "FROM alpine\nEXPOSE 3000\n", want: 3000},
		{name: "first EXPOSE wins", dockerfile: "FROM alpine\nEXPOSE 4000\nEXPOSE 5000\n", want: 4000},
		{name: "no EXPOSE", dockerfile: "FROM alpine\n", want: 8080},
		{name: "commented out", dockerfile: "FROM alpine\n# EXPOSE 3000\n", want: 8080},
		{name: "lowercase", dockerfile: "from alpine\nexpose 3000\n", want: 3000},
		{name: "mixed case", dockerfile: "FROM alpine\nExpose 3000\n", want: 3000},
		{name: "indented", dockerfile: "FROM alpine\n \tEXPOSE\t3000 \n", want: 3000},
		{name: "CRLF", dockerfile: "FROM alpine\r\n  expose 3000\r\n", want: 3000},
		{name: "continuation", dockerfile: "FROM alpine\nEXPOSE \\\n  3000\n", want: 3000},
		{name: "protocol", dockerfile: "FROM alpine\nEXPOSE 3000/tcp\n", want: 3000},
		{name: "several ports", dockerfile: "FROM alpine\nEXPOSE 3000 4000\n", want: 3000},
		{name: "variable", dockerfile: "FROM alpine\nEXPOSE $PORT\n", want: 8080},
		{name: "variable before a number", dockerfile: "FROM alpine\nEXPOSE $PORT\nEXPOSE 3000\n", want: 3000},
		{name: "inside a RUN", dockerfile: "FROM alpine\nRUN tool \\\n  expose 3000\n", want: 8080},
		{name: "inside a heredoc", dockerfile: "FROM alpine\nRUN <<EOF\n  expose 3000\nEOF\n", want: 8080},
		{name: "port range", dockerfile: "FROM alpine\nexpose 3000-3005\n", want: 3000},
		{name: "UDP port", dockerfile: "FROM alpine\nexpose 5353/udp 3000\n", want: 3000},
		{name: "backtick escape", dockerfile: "# escape=`\nFROM alpine\nexpose `\n  3000\n", want: 3000},
		{name: "byte order mark", dockerfile: "\ufeffFROM alpine\nexpose 3000\n", want: 3000},
		{name: "uppercase after lowercase", dockerfile: "FROM alpine\nexpose 4000\nEXPOSE 3000\n", want: 3000},
		{name: "uppercase in a Dockerfile that doesn't parse", dockerfile: "FROM alpine\nENV broken\nEXPOSE 3000\n", want: 3000},
		{name: "discarded stage", dockerfile: "FROM node AS build\nexpose 5173\nFROM nginxinc/nginx-unprivileged\n", want: 8080},
		{name: "discarded stage with the same image", dockerfile: "FROM node\nexpose 5173\nFROM node\n", want: 8080},
		{name: "inherited stage", dockerfile: "FROM node AS base\nexpose 3000\nFROM node AS build\nexpose 5173\nFROM Base\n", want: 3000},
		{name: "empty Dockerfile", dockerfile: "", want: 8080},
	} {
		t.Run(tc.name, func(t *testing.T) {
			si := scanFiles(t, map[string]string{"Dockerfile": tc.dockerfile})
			require.NotNil(t, si)
			assert.Equal(t, tc.want, si.Port)
		})
	}
}

func TestScanDockerfileVolume(t *testing.T) {
	for _, tc := range []struct {
		name       string
		dockerfile string
		wantName   string
		wantPath   string
	}{
		{name: "plain", dockerfile: "VOLUME /var/data", wantName: "data", wantPath: "/var/data"},
		{name: "JSON", dockerfile: `VOLUME [ "/data" ]`, wantName: "data", wantPath: "/data"},
		{name: "first VOLUME wins", dockerfile: "VOLUME /one\nVOLUME /two", wantName: "one", wantPath: "/one"},
		{name: "lowercase", dockerfile: "volume /data", wantName: "data", wantPath: "/data"},
		{name: "indented", dockerfile: " \tVOLUME\t/data \t", wantName: "data", wantPath: "/data"},
		{name: "CRLF", dockerfile: "  volume /data\r", wantName: "data", wantPath: "/data"},
		{name: "continuation", dockerfile: "VOLUME \\\n  /data", wantName: "data", wantPath: "/data"},
		{name: "hyphen", dockerfile: "VOLUME /var/lib/my-data", wantName: "my_data", wantPath: "/var/lib/my-data"},
		{name: "hyphen in JSON", dockerfile: `VOLUME ["/var/lib/my-data"]`, wantName: "my_data", wantPath: "/var/lib/my-data"},
		{name: "hyphen in a parent", dockerfile: "VOLUME /my-app/data", wantName: "data", wantPath: "/my-app/data"},
		{name: "dots", dockerfile: "VOLUME /app/.data.d", wantName: "data_d", wantPath: "/app/.data.d"},
		{name: "trailing slash", dockerfile: "VOLUME /data/", wantName: "data", wantPath: "/data"},
		{name: "uppercase path", dockerfile: "VOLUME /My-Data", wantName: "my_data", wantPath: "/My-Data"},
		{name: "long name", dockerfile: "VOLUME /a-23456789b123456789c123456789d", wantName: "a_23456789b123456789c123456789", wantPath: "/a-23456789b123456789c123456789d"},
		{name: "name starts with a number", dockerfile: "VOLUME /pg/16-main", wantName: "16_main", wantPath: "/pg/16-main"},
		{name: "plain path after another", dockerfile: "VOLUME /app/.cache\nVOLUME /data", wantName: "data", wantPath: "/data"},
		{name: "uppercase after lowercase", dockerfile: "volume /one\nVOLUME /two", wantName: "two", wantPath: "/two"},
		{name: "inherited stage", dockerfile: "VOLUME /tmp/.cache\nFROM alpine AS base\nvolume /data\nFROM base", wantName: "data", wantPath: "/data"},
		{name: "discarded stage", dockerfile: "VOLUME /tmp/.cache\nFROM alpine"},
		{name: "no usable name", dockerfile: "VOLUME /app/-_"},
		{name: "commented out", dockerfile: "# VOLUME /data"},
		{name: "root", dockerfile: "VOLUME /"},
		{name: "relative path", dockerfile: "VOLUME data"},
		{name: "variable", dockerfile: "VOLUME /app/$DATA_DIR"},
		{name: "host path", dockerfile: "VOLUME /host:/data"},
		{name: "two paths", dockerfile: "VOLUME /one /two"},
		{name: "two paths in JSON", dockerfile: `VOLUME ["/one", "/two"]`},
		{name: "inside a RUN", dockerfile: "RUN tool \\\n  volume /data"},
		{name: "inside a heredoc", dockerfile: "RUN <<EOF\n  volume /data\nEOF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			si := scanFiles(t, map[string]string{"Dockerfile": "FROM alpine\n" + tc.dockerfile + "\n"})
			require.NotNil(t, si)
			if tc.wantPath == "" {
				assert.Empty(t, si.Volumes)

				return
			}
			assert.Equal(t, []Volume{{Source: tc.wantName, Destination: tc.wantPath}}, si.Volumes)
		})
	}
}

func TestScanGo(t *testing.T) {
	t.Run("version from go.mod", func(t *testing.T) {
		si := scanFiles(t, map[string]string{"go.mod": "module x\n\ngo 1.23.4\n", "go.sum": ""})
		require.NotNil(t, si)

		assert.Equal(t, "1.23.4", si.BuildArgs["GO_VERSION"])
		assert.Equal(t, "go", si.Runtime.Language)
		assert.False(t, si.SkipDeploy)
	})

	// The generated Dockerfile runs go mod download, which needs go.sum.
	t.Run("no go.sum skips the deploy", func(t *testing.T) {
		si := scanFiles(t, map[string]string{"go.mod": "module x\n\ngo 1.22\n"})
		require.NotNil(t, si)

		assert.True(t, si.SkipDeploy)
	})

	t.Run("go.mod without go directive uses default version", func(t *testing.T) {
		si := scanFiles(t, map[string]string{"go.mod": "module example.com/app\n", "go.sum": ""})
		require.NotNil(t, si)

		assert.Equal(t, "1", si.BuildArgs["GO_VERSION"])
		assert.Equal(t, "1", si.Runtime.Version)
		assert.False(t, si.SkipDeploy)
	})

	t.Run("invalid go.mod still launches", func(t *testing.T) {
		si := scanFiles(t, map[string]string{"go.mod": "not a go.mod\n", "go.sum": ""})
		require.NotNil(t, si)

		assert.Equal(t, "1", si.BuildArgs["GO_VERSION"])
	})
}

func TestScanRustNeedsAPackage(t *testing.T) {
	t.Run("no [package]", func(t *testing.T) {
		_, err := scanFilesErr(t, map[string]string{"Cargo.toml": "[workspace]\nmembers = [\"a\"]\n"})
		assert.ErrorContains(t, err, "does not contain a valid package section")
	})
}

// The image comes from the python3 on PATH, which is often the system one
// rather than the one the project uses. macOS still ships Python 3.9, which
// Django 5 and later cannot be installed on.
func TestScanDjangoLocalPythonTooOldForDjango(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stubs python3 with a shell script")
	}

	for _, tc := range []struct {
		name     string
		local    string
		files    map[string]string
		wantFrom string
		wantWarn bool
	}{
		{name: "Django 6 on 3.9", local: "3.9.6", files: map[string]string{"requirements.txt": "Django==6.0\n"}, wantFrom: "3.12", wantWarn: true},
		{name: "Django 6 on 3.11", local: "3.11.9", files: map[string]string{"requirements.txt": "Django==6.1.4\n"}, wantFrom: "3.12", wantWarn: true},
		{name: "Django 6 in requirements.in", local: "3.11.9", files: map[string]string{"requirements.in": "Django==6.0\n"}, wantFrom: "3.12", wantWarn: true},
		{name: "Django 6 on 3.13", local: "3.13.1", files: map[string]string{"requirements.txt": "Django==6.0\n"}, wantFrom: "3.13"},
		{name: "Django 5 on 3.9", local: "3.9.6", files: map[string]string{"requirements.txt": "asgiref==3.8.1\ndjango~=5.1\n"}, wantFrom: "3.12", wantWarn: true},
		{name: "Django 5 on 3.10", local: "3.10.12", files: map[string]string{"requirements.txt": "Django==5.2\n"}, wantFrom: "3.10"},
		{name: "Django 5 or later in pyproject on 3.9", local: "3.9.6", files: map[string]string{"pyproject.toml": "[project]\nname = \"x\"\ndependencies = [\"django>=5.2,<6\"]\n"}, wantFrom: "3.12", wantWarn: true},
		{name: "Django 6 in a Pipfile on 3.11", local: "3.11.9", files: map[string]string{"Pipfile": "[packages]\ndjango = \"==6.0\"\n"}, wantFrom: "3.12", wantWarn: true},
		{name: "extras", local: "3.9.6", files: map[string]string{"requirements.txt": "Django[argon2]==6.0\n"}, wantFrom: "3.12", wantWarn: true},
		{name: "greater than", local: "3.9.6", files: map[string]string{"requirements.txt": "Django>5\n"}, wantFrom: "3.12", wantWarn: true},
		{name: "upper bound first", local: "3.9.6", files: map[string]string{"requirements.txt": "Django<6,>=5.2\n"}, wantFrom: "3.12", wantWarn: true},
		{name: "hashes", local: "3.9.6", files: map[string]string{"requirements.txt": "django==6.0 \\\n    --hash=sha256:abc\n"}, wantFrom: "3.12", wantWarn: true},
		{name: "parentheses in pyproject", local: "3.9.6", files: map[string]string{"pyproject.toml": "[project]\nname = \"x\"\ndependencies = [\"x @ git+https://h/x#egg=x\", \"django (>=6.0,<7.0)\"]\n"}, wantFrom: "3.12", wantWarn: true},
		{name: "Poetry bare version", local: "3.9.6", files: map[string]string{"pyproject.toml": "[tool.poetry]\nname = \"x\"\n[tool.poetry.dependencies]\npython = \"^3.12\"\ndjango = \"6.0\"\n"}, wantFrom: "3.12", wantWarn: true},
		{name: "Poetry table", local: "3.9.6", files: map[string]string{"pyproject.toml": "[tool.poetry]\nname = \"x\"\n[tool.poetry.dependencies]\nDjango = {version = \"^6.0\"}\n"}, wantFrom: "3.12", wantWarn: true},
		// The image installs from poetry.lock, so pyproject.toml is what counts.
		{name: "stale requirements.txt beside poetry.lock", local: "3.9.6", files: map[string]string{
			"requirements.txt": "Django==4.2\n", "poetry.lock": "",
			"pyproject.toml": "[tool.poetry]\nname = \"x\"\n[tool.poetry.dependencies]\ndjango = \"^6.0\"\n",
		}, wantFrom: "3.12", wantWarn: true},
		{name: "Windows-only pin beside Django 5", local: "3.9.6", files: map[string]string{"requirements.txt": "Django==5.2\nDjango==4.2; sys_platform == 'win32'\n"}, wantFrom: "3.12", wantWarn: true},
		// Projects that run on the local Python keep its image.
		{name: "one line per Python", local: "3.9.6", files: map[string]string{"requirements.txt": "Django==5.2; python_version >= \"3.10\"\nDjango==4.2; python_version < \"3.10\"\n"}, wantFrom: "3.9"},
		{name: "only an upper bound", local: "3.9.6", files: map[string]string{"pyproject.toml": "[project]\nname = \"x\"\ndescription = \"built with django ~ 5 in mind\"\ndependencies = [\"Django<4\"]\n[dependency-groups]\nnext = [\"django>=6.0a1\"]\n"}, wantFrom: "3.9"},
		{name: "Poetry alternatives", local: "3.9.6", files: map[string]string{"pyproject.toml": "[tool.poetry]\nname = \"x\"\n[tool.poetry.dependencies]\ndjango = \"^5.0 || ^4.2\"\n"}, wantFrom: "3.9"},
		{name: "any version in a Pipfile", local: "3.9.6", files: map[string]string{"Pipfile": "[packages]\ndjango = \"*\"\n"}, wantFrom: "3.9"},
		{name: "Django 4.2 on 3.9", local: "3.9.18", files: map[string]string{"requirements.txt": "Django==4.2.16\n"}, wantFrom: "3.9"},
		{name: "unversioned Django on 3.9", local: "3.9.6", files: map[string]string{"requirements.txt": "Django\n"}, wantFrom: "3.9"},
		{name: "another django package's version", local: "3.9.6", files: map[string]string{"requirements.txt": "Django==4.2\ndjango-environ==6.0\n"}, wantFrom: "3.9"},
		{name: "commented out", local: "3.9.6", files: map[string]string{"requirements.txt": "# Django==6.0\nDjango==4.2\n"}, wantFrom: "3.9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			stub := "#!/bin/sh\necho Python " + tc.local + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(bin, "python3"), []byte(stub), 0o755))
			t.Setenv("PATH", bin)

			si := scanFiles(t, tc.files)
			require.NotNil(t, si)

			assert.Contains(t, string(sourceFile(t, si, "Dockerfile")), "ARG PYTHON_VERSION="+tc.wantFrom+"-slim")
			if tc.wantWarn {
				assert.Contains(t, si.Notice, "Using Python 3.12 to build your image instead")
			} else {
				assert.NotContains(t, si.Notice, "instead")
			}
		})
	}
}

func TestScanDjango(t *testing.T) {
	t.Run("plain", func(t *testing.T) {
		si := scanFiles(t, map[string]string{"requirements.txt": "Django==5.0\n"})
		require.NotNil(t, si)

		assert.Equal(t, DatabaseKindNone, si.DatabaseDesired)
		assert.False(t, si.RedisDesired)
		assert.False(t, si.ObjectStorageDesired)
		require.Len(t, si.Secrets, 1)
		assert.Equal(t, "SECRET_KEY", si.Secrets[0].Key)
		assert.NotNil(t, si.Secrets[0].Generate, "the secret is generated, not asked for")
	})

	t.Run("postgres, redis and S3 from dependencies", func(t *testing.T) {
		si := scanFiles(t, map[string]string{
			"requirements.txt": "Django==5.0\npsycopg2-binary\ndj-database-url\nredis\nboto3\n",
		})
		require.NotNil(t, si)

		assert.Equal(t, DatabaseKindPostgres, si.DatabaseDesired)
		assert.True(t, si.RedisDesired)
		assert.True(t, si.ObjectStorageDesired)
		assert.Equal(t, "python manage.py migrate --noinput", si.ReleaseCmd)
		assert.False(t, si.SkipDeploy)
	})

	t.Run("services and commands use only active requirements", func(t *testing.T) {
		const win = "; sys_platform == 'win32'\n"
		si := scanFiles(t, map[string]string{
			"requirements.txt": "Django\ngunicorn\n# boto3\nredis" + win + "psycopg2-binary" + win +
				"celery" + win + "uvicorn" + win + "daphne" + win,
			"site/settings.py": "", "site/wsgi.py": "", "site/asgi.py": "",
		})
		require.NotNil(t, si)
		assert.Equal(t, DatabaseKindNone, si.DatabaseDesired)
		assert.Empty(t, si.ReleaseCmd)
		assert.False(t, si.RedisDesired)
		assert.False(t, si.ObjectStorageDesired)
		assert.Empty(t, si.Processes)
		assert.Contains(t, string(sourceFile(t, si, "Dockerfile")), "site.wsgi")
	})

	t.Run("an inactive database URL reader cannot enable deployment", func(t *testing.T) {
		si := scanFiles(t, map[string]string{
			"requirements.txt": "Django\npsycopg[binary]\ndj-database-url; os_name == 'nt'\n",
		})
		require.NotNil(t, si)
		assert.Equal(t, DatabaseKindPostgres, si.DatabaseDesired)
		assert.True(t, si.SkipDeploy)
	})

	t.Run("active dependency extras", func(t *testing.T) {
		for filename, contents := range map[string]string{
			"requirements.txt": "Django\ncelery[redis]; sys_platform == 'linux'\n",
			"pyproject.toml":   "[tool.poetry.dependencies]\ndjango='*'\ncelery={extras=['auth','redis'], platform='linux'}\n",
		} {
			si := scanFiles(t, map[string]string{filename: contents})
			require.NotNil(t, si)
			assert.True(t, si.RedisDesired, filename)
		}
	})

	// Without a way to read DATABASE_URL, the settings still point at
	// SQLite, so deploying would fail.
	t.Run("postgres without a DATABASE_URL reader skips the deploy", func(t *testing.T) {
		si := scanFiles(t, map[string]string{"requirements.txt": "Django==5.0\npsycopg2-binary\n"})
		require.NotNil(t, si)

		assert.Equal(t, DatabaseKindPostgres, si.DatabaseDesired)
		assert.True(t, si.SkipDeploy)
	})

	t.Run("Pipfile", func(t *testing.T) {
		si := scanFiles(t, map[string]string{"Pipfile": "[packages]\ndjango = \"*\"\n"})
		require.NotNil(t, si)

		assert.Equal(t, "Django", si.Family)
	})
}

// The cases where the image's Python was already decided before the scanner
// started reading the Django requirement. They must come out the same
// whatever Django the project asks for.
func TestScanDjangoPythonImageUnchanged(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stubs python3 with a shell script")
	}

	const pipfileLock = `{"_meta": {"requires": {"python_version": "3.11"}}}`

	for _, tc := range []struct {
		name       string
		local      string // empty: no python3 or python on PATH
		files      map[string]string
		wantFrom   string
		wantNotice string
	}{
		{
			name: "end-of-life Python with Django 4.2", local: "3.8.10",
			files:    map[string]string{"requirements.txt": "Django==4.2.16\n"},
			wantFrom: "3.12", wantNotice: "It looks like you have Python 3.8.10 installed, but it has reached its end of support. Using Python 3.12 to build your image instead.",
		},
		{
			name: "end-of-life Python with Django 6", local: "3.8.10",
			files:    map[string]string{"requirements.txt": "Django==6.0\n"},
			wantFrom: "3.12", wantNotice: "It looks like you have Python 3.8.10 installed, but it has reached its end of support. Using Python 3.12 to build your image instead.",
		},
		{
			name: "Python 3.9 with Django 4.2", local: "3.9.6",
			files:    map[string]string{"requirements.txt": "Django==4.2.16\n"},
			wantFrom: "3.9", wantNotice: "Python 3.9.6 was detected. 'python:3.9-slim' image will be set in the Dockerfile.",
		},
		{
			name: "Python 3.11 with Django 5", local: "3.11.9",
			files:    map[string]string{"requirements.txt": "Django==5.2\n"},
			wantFrom: "3.11", wantNotice: "Python 3.11.9 was detected. 'python:3.11-slim' image will be set in the Dockerfile.",
		},
		{
			name: "Python 3.13 with Django 6 in a Poetry project", local: "3.13.1",
			files: map[string]string{
				"poetry.lock":    "",
				"pyproject.toml": "[tool.poetry]\nname = \"x\"\n[tool.poetry.dependencies]\ndjango = \"^6.0\"\n",
			},
			wantFrom: "3.13", wantNotice: "Python 3.13.1 was detected. 'python:3.13-slim' image will be set in the Dockerfile.",
		},
		{
			name: "pre-release Python with Django 6", local: "3.15.0b4",
			files:    map[string]string{"requirements.txt": "Django==6.0\n"},
			wantFrom: "3.15.0b4", wantNotice: "It looks like you have Python 3.15.0b4 installed, which is not an official release.",
		},
		{
			name: "Python from Pipfile.lock wins over an old local Python", local: "3.9.6",
			files: map[string]string{
				"Pipfile":      "[packages]\ndjango = \"==6.0\"\n",
				"Pipfile.lock": pipfileLock,
			},
			wantFrom: "3.11", wantNotice: "It looks like you have Python 3.11 installed, which is not an official release.",
		},
		{
			name:     "no Python installed with Django 6",
			files:    map[string]string{"requirements.txt": "Django==6.0\n"},
			wantFrom: "3.12", wantNotice: "Python 3.12.0 was detected. 'python:3.12-slim' image will be set in the Dockerfile.",
		},
		{
			name:     "no Python installed with Django 4.2",
			files:    map[string]string{"requirements.txt": "Django==4.2.16\n"},
			wantFrom: "3.12", wantNotice: "Python 3.12.0 was detected. 'python:3.12-slim' image will be set in the Dockerfile.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			if tc.local != "" {
				stub := "#!/bin/sh\necho Python " + tc.local + "\n"
				require.NoError(t, os.WriteFile(filepath.Join(bin, "python3"), []byte(stub), 0o755))
			}
			t.Setenv("PATH", bin)

			si := scanFiles(t, tc.files)
			require.NotNil(t, si)

			assert.Equal(t, "Django", si.Family)
			assert.False(t, si.SkipDeploy)
			assert.Contains(t, string(sourceFile(t, si, "Dockerfile")), "ARG PYTHON_VERSION="+tc.wantFrom+"-slim\n")
			assert.Contains(t, si.Notice, tc.wantNotice)
			assert.NotContains(t, si.Notice, "needs Python")
		})
	}
}

func TestScanDotnet(t *testing.T) {
	csproj := func(framework string) map[string]string {
		return map[string]string{"app.csproj": `<Project Sdk="Microsoft.NET.Sdk.Web">
  <PropertyGroup>
    <TargetFramework>` + framework + `</TargetFramework>
  </PropertyGroup>
</Project>
`}
	}

	for _, tc := range []struct {
		framework string
		supported bool
	}{
		{framework: "net6.0", supported: true},
		{framework: "net8.0", supported: true},
		{framework: "net9.0", supported: true},
		{framework: "net10.0", supported: true},
		{framework: "net11.0", supported: true},
		{framework: "net5.0"},
		{framework: "net5.0-windows"},
		{framework: "netcoreapp3.1"},
		{framework: "net48"}, // .NET Framework
	} {
		t.Run(tc.framework, func(t *testing.T) {
			si := scanFiles(t, csproj(tc.framework))

			if !tc.supported {
				assert.Nil(t, si)
				return
			}
			require.NotNil(t, si)
			assert.Equal(t, ".NET", si.Family)

			// The version picks the SDK and runtime images.
			version := strings.TrimPrefix(tc.framework, "net")
			// Windows checkouts give the template CRLF line endings.
			assert.Regexp(t, `(?m)^ARG DOTNET_SDK_VERSION=`+regexp.QuoteMeta(version)+`\r?$`, string(sourceFile(t, si, "Dockerfile")))
		})
	}
}

// The old check compared versions as strings, which was wrong only for .NET
// 10 and up. This pins that the numeric check changes nothing else, including
// what the old check got wrong: platform suffixes (net8.0-windows) and
// netstandard are still accepted, though the Dockerfile template has no image
// for them. Fixing those means changing this test on purpose.
func TestDotnetVersionBelow6MatchesStringCheckBelow10(t *testing.T) {
	for _, v := range []string{
		"1.0", "2.1", "3.1", "5.0", "6.0", "7.0", "8.0", "9.0",
		"5.0-windows", "6.0-windows", "8.0-windows", "9.0-browser", "8.0-android34.0",
		"standard2.0", "standard2.1", "x.y", ".5",
	} {
		assert.Equal(t, v < "6.0", dotnetVersionBelow6(v), v)
	}

	for _, v := range []string{"10.0", "10.0-windows", "11.0", "12.0"} {
		assert.False(t, dotnetVersionBelow6(v), v)
	}
}

func sourceFile(t *testing.T, si *SourceInfo, path string) []byte {
	t.Helper()

	for _, f := range si.Files {
		if f.Path == path {
			return f.Contents
		}
	}
	require.Failf(t, "file not generated", "%s", path)

	return nil
}

func TestDjangoEntrypoints(t *testing.T) {
	for _, tc := range []struct{ file, server, cmd string }{
		{"x/wsgi.py", "gunicorn", `CMD ["gunicorn","--bind",":8000","--workers","2","x.wsgi"]`},
		{"u/asgi.py", "uvicorn\ngunicorn; sys_platform == 'win32'", `CMD ["uvicorn","u.asgi:application","--host","0.0.0.0","--port","8000","--workers","2"]`},
		{"g/asgi.py", "uvicorn\ngunicorn", `CMD ["gunicorn","--bind",":8000","--workers","2","--worker-class","uvicorn.workers.UvicornWorker","g.asgi"]`},
		{"a/asgi.py", "daphne", `CMD ["daphne","-b","0.0.0.0","-p","8000","a.asgi"]`},
	} {
		t.Run(tc.file, func(t *testing.T) {
			si := scanFiles(t, map[string]string{
				"requirements.txt": "Django==5.0\n" + tc.server + "\n",
				tc.file:            "",
				".venv/lib/site-packages/noise/" + filepath.Base(tc.file): "",
			})
			require.NotNil(t, si)
			assert.False(t, si.SkipDeploy)
			assert.Contains(t, string(sourceFile(t, si, "Dockerfile")), tc.cmd)
		})
	}
	t.Run("ambiguous", func(t *testing.T) {
		si := scanFiles(t, map[string]string{
			"requirements.txt": "Django==5.0\ngunicorn\n",
			"project/wsgi.py":  "", "x/wsgi.py": "",
		})
		require.NotNil(t, si)
		assert.True(t, si.SkipDeploy)
		assert.Contains(t, si.DeployDocs, "Multiple wsgi.py")
	})
}

func TestDjangoEntrypointOutsideWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "requirements.txt"), []byte("Django==5.0\ngunicorn\n"), 0644))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "project"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "project", "wsgi.py"), nil, 0644))
	t.Chdir(t.TempDir())
	si, err := configureDjango(dir, &ScannerConfig{Mode: "launch"})
	require.NoError(t, err)
	require.NotNil(t, si)
	assert.Contains(t, string(sourceFile(t, si, "Dockerfile")), "project.wsgi")
}

func TestDjangoCeleryInSingleLetterPackage(t *testing.T) {
	si := scanFiles(t, map[string]string{
		"requirements.txt": "Django==5.0\ncelery\n",
		"a/settings.py":    "",
	})
	require.NotNil(t, si)
	assert.Equal(t, "celery -A a worker --loglevel=INFO", si.Processes["celery"])
}
