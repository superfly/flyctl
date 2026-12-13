package scanner

import (
	"os"
	"path/filepath"
	"regexp"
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			si := scanFiles(t, map[string]string{"Dockerfile": tc.dockerfile})
			require.NotNil(t, si)
			assert.Equal(t, tc.want, si.Port)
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

// A project straight from startproject deploys but answers 400 to every
// request until the app's hostname is in ALLOWED_HOSTS.
// djangoManagePy is the part of startproject's manage.py that names the
// settings module.
func djangoManagePy(module string) string {
	return "import os\n\nos.environ.setdefault('DJANGO_SETTINGS_MODULE', '" + module + "')\n"
}

func TestScanDjangoWarnsAboutEmptyAllowedHosts(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings string
		want     bool
	}{
		{name: "startproject default", settings: "DEBUG = True\n\nALLOWED_HOSTS = []\n", want: true},
		{name: "hosts set", settings: "ALLOWED_HOSTS = [\"example.fly.dev\"]\n", want: false},
		{name: "hosts from the environment", settings: "ALLOWED_HOSTS = env.list(\"ALLOWED_HOSTS\")\n", want: false},
		{name: "commented out", settings: "# ALLOWED_HOSTS = []\nALLOWED_HOSTS = [\"*\"]\n", want: false},
		{name: "empty with a trailing comment", settings: "ALLOWED_HOSTS = []  # set me\n", want: true},
		{name: "appended to later", settings: "ALLOWED_HOSTS = []\nif os.environ.get(\"FLY_APP_NAME\"):\n    ALLOWED_HOSTS.append(os.environ[\"FLY_APP_NAME\"] + \".fly.dev\")\n", want: false},
		{name: "extended later", settings: "ALLOWED_HOSTS = []\nALLOWED_HOSTS += env.list(\"HOSTS\")\n", want: false},
		{name: "empty list plus more", settings: "ALLOWED_HOSTS = [] + env.list(\"HOSTS\")\n", want: false},
		// Any second mention might fill the list (an alias, a slice
		// assignment), so even a read keeps the warning away.
		{name: "read elsewhere", settings: "ALLOWED_HOSTS = []\nCSRF_TRUSTED_ORIGINS = [f\"https://{h}\" for h in ALLOWED_HOSTS]\n", want: false},
		{name: "assigned again on an if line", settings: "ALLOWED_HOSTS = []\nif not DEBUG: ALLOWED_HOSTS = [\"example.com\"]\n", want: false},
		{name: "imported by name", settings: "ALLOWED_HOSTS = []\ntry:\n    from .local_settings import DEBUG, ALLOWED_HOSTS\nexcept ImportError:\n    pass\n", want: false},
		{name: "appended after a # in a string", settings: "ALLOWED_HOSTS = []\nfor h in '#a #b'.split(): ALLOWED_HOSTS.append(h)\n", want: false},
		{name: "filled through vars()", settings: "ALLOWED_HOSTS = []\nvars().update(load_env_settings())\n", want: false},
		{name: "a triple-quoted host", settings: "ALLOWED_HOSTS = [\n    '''example.com'''\n]\n", want: false},
		{name: "Windows line endings", settings: "DEBUG = True\r\nALLOWED_HOSTS = []\r\nROOT_URLCONF = \"mysite.urls\"\r\n", want: true},
		{name: "empty over two lines", settings: "ALLOWED_HOSTS = [\n]\n", want: true},
		{name: "split settings", settings: "ALLOWED_HOSTS = []\ninclude('components/*.py')\n", want: false},
		{name: "dynaconf", settings: "ALLOWED_HOSTS = []\nsettings = dynaconf.DjangoDynaconf(__name__)\n", want: false},
		{name: "assigned again", settings: "ALLOWED_HOSTS = []\nif not DEBUG:\n    ALLOWED_HOSTS = [\"example.com\"]\n", want: false},
		{name: "star import after", settings: "ALLOWED_HOSTS = []\nfrom .local_settings import *\n", want: false},
		{name: "settings helper", settings: "ALLOWED_HOSTS = []\ndjango_heroku.settings(locals())\n", want: false},
		{name: "conditional", settings: "ALLOWED_HOSTS = [] if DEBUG else [\"example.com\"]\n", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			si := scanFiles(t, map[string]string{
				"requirements.txt":   "Django==5.0\n",
				"mysite/settings.py": tc.settings,
				"manage.py":          djangoManagePy("mysite.settings"),
			})
			require.NotNil(t, si)

			if tc.want {
				// Notice is printed whether or not launch deploys; DeployDocs
				// is only printed when it doesn't.
				assert.Contains(t, si.Notice, "'ALLOWED_HOSTS' is empty in '"+filepath.Join("mysite", "settings.py")+"'")
			} else {
				assert.NotContains(t, si.Notice, "ALLOWED_HOSTS")
			}
			assert.NotContains(t, si.DeployDocs, "ALLOWED_HOSTS")
			assert.False(t, si.SkipDeploy)
		})
	}
}

// With several settings files there is no telling which one the app runs
// with, so the warning stays out of it.
// A project that runs with another settings module, which usually imports
// the startproject one and overrides it, gets no warning.
func TestScanDjangoAllowedHostsWithAnotherSettingsModule(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"manage.py names another module": {"manage.py": djangoManagePy("mysite.production")},
		"wsgi.py names another module": {
			"manage.py":      djangoManagePy("mysite.settings"),
			"mysite/wsgi.py": djangoManagePy("mysite.production"),
		},
		"wsgi.py chooses between two modules": {
			"manage.py":      djangoManagePy("mysite.settings"),
			"mysite/wsgi.py": "os.environ.setdefault(\"DJANGO_SETTINGS_MODULE\", \"mysite.settings\" if DEBUG else \"mysite.production\")\n",
		},
		"wsgi.py sets the module twice": {
			"manage.py":      djangoManagePy("mysite.settings"),
			"mysite/wsgi.py": "if os.environ.get(\"FLY_APP_NAME\"):\n    os.environ[\"DJANGO_SETTINGS_MODULE\"] = PROD\n" + djangoManagePy("mysite.settings"),
		},
		"wsgi.py leaves the module to a helper": {
			"manage.py":      djangoManagePy("mysite.settings"),
			"mysite/wsgi.py": "from mysite.boot import configure\n\nconfigure()\n",
		},
		"a Dockerfile of its own": {
			"manage.py":       djangoManagePy("mysite.settings"),
			"Dockerfile.prod": "FROM python:3.12-slim\nENV DJANGO_SETTINGS_MODULE=mysite.production\n",
		},
		"wsgi.py works the module out at run time": {
			"manage.py":      djangoManagePy("mysite.settings"),
			"mysite/wsgi.py": "os.environ.setdefault(\"DJANGO_SETTINGS_MODULE\", os.getenv(\"X\", \"mysite.production\"))\n",
		},
		"a wsgi.py elsewhere names another module": {
			"manage.py":      djangoManagePy("mysite.settings"),
			"deploy/wsgi.py": "os.environ.setdefault(\"DJANGO_SETTINGS_MODULE\", \"mysite.production\")\n",
		},
		"fly.toml sets the module": {
			"manage.py": djangoManagePy("mysite.settings"),
			"fly.toml":  "app = \"x\"\n\n[env]\n  DJANGO_SETTINGS_MODULE = \"mysite.production\"\n",
		},
		"no entry point names a module": {},
	} {
		t.Run(name, func(t *testing.T) {
			files["requirements.txt"] = "Django==5.0\n"
			files["mysite/settings.py"] = "ALLOWED_HOSTS = []\n"
			files["mysite/production.py"] = "from .settings import *\n\nALLOWED_HOSTS = [\"example.fly.dev\"]\n"

			si := scanFiles(t, files)
			require.NotNil(t, si)

			assert.NotContains(t, si.Notice, "ALLOWED_HOSTS")
		})
	}
}

func TestScanDjangoAllowedHostsWithSeveralSettingsFiles(t *testing.T) {
	si := scanFiles(t, map[string]string{
		"requirements.txt":         "Django==5.0\n",
		"mysite/settings.py":       "ALLOWED_HOSTS = [\"example.fly.dev\"]\n",
		"docs/example/settings.py": "ALLOWED_HOSTS = []\n",
		"manage.py":                djangoManagePy("docs.example.settings"),
	})
	require.NotNil(t, si)

	assert.NotContains(t, si.Notice, "ALLOWED_HOSTS")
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
