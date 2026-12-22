package scanner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Having no dependencies in one file isn't an error: they may be in another
// (a pyproject.toml that only configures tools, a Pipfile with only
// dev-packages, Poetry 2 listing them under [project]). An empty
// requirements.txt gets the generic Python setup, like requirements that name
// no framework fly launch knows.
func TestConfigurePythonWithoutDependencies(t *testing.T) {
	for _, tc := range []struct {
		name       string
		files      map[string]string
		wantFamily string // "" for not claimed as Python
		wantPoetry bool
	}{
		{
			name:       "empty requirements.txt",
			files:      map[string]string{"requirements.txt": ""},
			wantFamily: "Python",
		},
		{
			name: "tool-only pyproject.toml and requirements.txt",
			files: map[string]string{
				"pyproject.toml":   "[tool.ruff]\nline-length = 100\n",
				"requirements.txt": "flask==3.0.0\n",
			},
			wantFamily: "Flask",
		},
		{
			name: "Pipfile with only dev-packages and requirements.txt",
			files: map[string]string{
				"Pipfile":          "[dev-packages]\npytest = \"*\"\n",
				"requirements.txt": "flask==3.0.0\n",
			},
			wantFamily: "Flask",
		},
		{
			name: "Poetry 2 with dependencies under [project]",
			files: map[string]string{
				"poetry.lock":    "",
				"pyproject.toml": "[project]\nname = \"app\"\ndependencies = [\"flask>=3\"]\nrequires-python = \">=3.12\"\n\n[tool.poetry]\npackage-mode = false\n",
			},
			wantFamily: "Flask",
			wantPoetry: true,
		},
		{
			name: "Poetry 2 with only python under [tool.poetry.dependencies]",
			files: map[string]string{
				"poetry.lock":    "",
				"pyproject.toml": "[project]\nname = \"app\"\ndependencies = [\"fastapi\"]\n\n[tool.poetry.dependencies]\npython = \"^3.12\"\n",
			},
			wantFamily: "FastAPI",
			wantPoetry: true,
		},
		{
			name: "Poetry 2 with extras for a [project] dependency",
			files: map[string]string{
				"poetry.lock":    "",
				"pyproject.toml": "[project]\nname = \"app\"\ndependencies = [\"fastapi\", \"uvicorn\"]\n\n[tool.poetry.dependencies]\nuvicorn = {extras = [\"standard\"]}\n",
			},
			wantFamily: "FastAPI",
			wantPoetry: true,
		},
		{
			name: "Poetry without a python dependency",
			files: map[string]string{
				"poetry.lock":    "",
				"pyproject.toml": "[tool.poetry]\nname = \"app\"\n\n[tool.poetry.dependencies]\nflask = \"^3.0\"\n",
			},
			wantFamily: "Flask",
			wantPoetry: true,
		},
		{
			// Left for the Rust scanner, as on master.
			name: "maturin project",
			files: map[string]string{
				"Cargo.toml":     "[package]\nname = \"ext\"\n",
				"pyproject.toml": "[project]\nname = \"ext\"\ndependencies = [\"cffi\"]\n",
			},
		},
		{
			name:  "tool-only pyproject.toml alone",
			files: map[string]string{"pyproject.toml": "[tool.ruff]\nline-length = 100\n"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			for name, contents := range tc.files {
				require.NoError(t, os.WriteFile(name, []byte(contents), 0o644))
			}

			srcInfo, err := configurePython(".", &ScannerConfig{})

			require.NoError(t, err)
			if tc.wantFamily == "" {
				assert.Nil(t, srcInfo)

				return
			}
			require.NotNil(t, srcInfo)
			assert.Equal(t, tc.wantFamily, srcInfo.Family)
			if tc.wantPoetry {
				var dockerfile string
				for _, f := range srcInfo.Files {
					if f.Path == "Dockerfile" {
						dockerfile = string(f.Contents)
					}
				}
				// Poetry 2 fails the build when asked to install the project itself
				// from a layer that only has pyproject.toml and poetry.lock.
				assert.Contains(t, dockerfile, "RUN poetry install --no-root", "installs only the dependencies")
			}
		})
	}
}

func TestConfigurePythonFallbackProcfile(t *testing.T) {
	tests := []struct {
		name     string
		files    map[string]string
		procfile string // expected Procfile contents; "" means no Procfile is generated
	}{
		{
			// No supported framework and no gunicorn: the generated Procfile used
			// to run gunicorn, and the app crashed with
			// "bash: gunicorn: command not found".
			name:     "requirements without gunicorn or entrypoint",
			files:    map[string]string{"requirements.txt": "requests\nopenai\n"},
			procfile: "",
		},
		{
			name: "requirements with gunicorn",
			files: map[string]string{
				"requirements.txt": "requests\ngunicorn==23.0.0\n",
				"app.py":           "",
			},
			procfile: "# TODO: Modify this Procfile to fit your needs\nweb: gunicorn app:app\n",
		},
		{
			name: "app.py without gunicorn",
			files: map[string]string{
				"requirements.txt": "requests\n",
				"app.py":           "",
			},
			procfile: "# TODO: Modify this Procfile to fit your needs\nweb: python app.py\n",
		},
		{
			name: "main.py without gunicorn",
			files: map[string]string{
				"requirements.txt": "requests\n",
				"main.py":          "",
			},
			procfile: "# TODO: Modify this Procfile to fit your needs\nweb: python main.py\n",
		},
		{
			name: "Windows-only gunicorn in Pipfile",
			files: map[string]string{
				"Pipfile": "[packages]\ngunicorn = {markers=\"os_name == 'nt'\"}\n",
				"main.py": "",
			},
			procfile: "# TODO: Modify this Procfile to fit your needs\nweb: python main.py\n",
		},
		{
			name: "gunicorn in setup.py",
			files: map[string]string{
				"setup.py": "install_requires=['gunicorn']\n",
			},
			procfile: "# TODO: Modify this Procfile to fit your needs\nweb: gunicorn app:app\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, contents := range tt.files {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644))
			}
			t.Chdir(dir)

			si, err := configurePython(dir, nil)
			require.NoError(t, err)
			require.NotNil(t, si)
			assert.Equal(t, "paketobuildpacks/builder:base", si.Builder)

			var procfile *SourceFile
			for i := range si.Files {
				if si.Files[i].Path == "Procfile" {
					procfile = &si.Files[i]
				}
			}

			if tt.procfile == "" {
				assert.Nil(t, procfile, "should not generate a Procfile it can't back with an installed server")
				return
			}
			require.NotNil(t, procfile)
			assert.Equal(t, tt.procfile, string(procfile.Contents))
		})
	}
}

// A framework listed under both [project] and [tool.poetry.dependencies], as
// Poetry 2 projects do to give it extras or a source, is one framework: the
// project keeps the Poetry Dockerfile and the Python version it asks for.
// Python version ranges give a usable image tag.
func TestConfigurePythonPoetryProjects(t *testing.T) {
	for _, tc := range []struct {
		name       string
		pyproject  string
		wantFamily string
		wantFrom   string
	}{
		{
			name:       "framework in both tables",
			pyproject:  "[project]\nname = \"app\"\ndependencies = [\"fastapi[standard]>=0.110\"]\n\n[tool.poetry.dependencies]\npython = \"^3.12\"\nfastapi = {extras = [\"standard\"], version = \">=0.110\"}\n",
			wantFamily: "FastAPI",
			wantFrom:   "FROM python:3.12 ",
		},
		{
			name:       "framework in both tables with a source",
			pyproject:  "[project]\nname = \"app\"\ndependencies = [\"flask\"]\nrequires-python = \">=3.11\"\n\n[tool.poetry.dependencies]\nflask = {source = \"internal\"}\n",
			wantFamily: "Flask",
			wantFrom:   "FROM python:3.11 ",
		},
		{
			name:       "requires-python range",
			pyproject:  "[project]\nname = \"app\"\ndependencies = [\"fastapi\"]\nrequires-python = \">=3.10,<4.0\"\n",
			wantFamily: "FastAPI",
			wantFrom:   "FROM python:3.10 ",
		},
		{
			name:       "poetry python range",
			pyproject:  "[tool.poetry]\nname = \"app\"\n\n[tool.poetry.dependencies]\npython = \">=3.9,<3.13\"\nflask = \"^3.0\"\n",
			wantFamily: "Flask",
			wantFrom:   "FROM python:3.9 ",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			require.NoError(t, os.WriteFile("poetry.lock", nil, 0o644))
			require.NoError(t, os.WriteFile("pyproject.toml", []byte(tc.pyproject), 0o644))

			srcInfo, err := configurePython(".", &ScannerConfig{})

			require.NoError(t, err)
			require.NotNil(t, srcInfo)
			assert.Equal(t, tc.wantFamily, srcInfo.Family)
			var dockerfile string
			for _, f := range srcInfo.Files {
				if f.Path == "Dockerfile" {
					dockerfile = string(f.Contents)
				}
			}
			// Poetry 2 fails the build when asked to install the project itself
			// from a layer that only has pyproject.toml and poetry.lock.
			assert.Contains(t, dockerfile, "RUN poetry install --no-root", "installs only the dependencies")
			assert.Contains(t, dockerfile, tc.wantFrom)
		})
	}
}

func TestPythonVersionFromConstraint(t *testing.T) {
	for constraint, want := range map[string]string{
		"3.12":           "3.12",
		"^3.11":          "3.11",
		"~3.11":          "3.11",
		">=3.8":          "3.8",
		">= 3.10, < 4.0": "3.10",
		">=3.10,<4.0":    "3.10",
		"<3.13,>=3.9":    "3.9",
		"==3.11.*":       "3.11",
		"3.12.0b4":       "3.12.0",
		"!=3.9,>=3.8":    "3.8",
		"<3.13":          "",
		"*":              "",
		"":               "",
	} {
		assert.Equal(t, want, pythonVersionFromConstraint(constraint), "constraint %q", constraint)
	}
}

// pip install . builds the project itself, so its build backend needs the
// README and package sources, not only pyproject.toml.
func TestConfigurePythonPep621CopiesProjectBeforeInstall(t *testing.T) {
	t.Chdir(t.TempDir())
	pyproject := "[project]\nname = \"app\"\nreadme = \"README.md\"\nrequires-python = \">=3.12\"\ndependencies = [\"fastapi[standard]\"]\n\n[build-system]\nrequires = [\"uv_build\"]\nbuild-backend = \"uv_build\"\n"
	require.NoError(t, os.WriteFile("pyproject.toml", []byte(pyproject), 0o644))

	srcInfo, err := configurePython(".", &ScannerConfig{})

	require.NoError(t, err)
	require.NotNil(t, srcInfo)
	var dockerfile string
	for _, f := range srcInfo.Files {
		if f.Path == "Dockerfile" {
			dockerfile = string(f.Contents)
		}
	}
	builder, _, _ := strings.Cut(dockerfile, "-slim")
	install := strings.Index(builder, "pip install .")
	require.NotEqual(t, -1, install, dockerfile)
	assert.Contains(t, builder[:install], "COPY . .", "project must be copied before pip install .")
}

// A requirement can be followed by any PEP 508 version operator, an
// environment marker, a direct reference or extras, and may be indented. The
// name that is left decides which framework fly launch detects.
func TestParsePyDep(t *testing.T) {
	for dep, want := range map[string]string{
		"flask":                       "flask",
		"Flask==3.0.0":                "flask",
		"flask===3.0.0":               "flask",
		"flask>=3,<4":                 "flask",
		"flask<=3.0":                  "flask",
		"flask~=3.0":                  "flask",
		"flask!=3.0.1":                "flask",
		"fastapi != 0.100.0":          "fastapi",
		"fastapi[standard]>=0.100":    "fastapi",
		"flask>2.1; os_name != 'nt'":  "flask",
		"flask @ https://example.com": "flask",
		"flask@https://example.com":   "flask",
		"  flask==3.0.0":              "flask",
		"\tflask==3.0.0":              "flask",
		"flask\t>=3":                  "flask",
		"flask (>=3.0)":               "flask",
	} {
		assert.Equal(t, want, parsePyDep(dep), "dep %q", dep)
	}
}

func TestPythonPlatformMarkers(t *testing.T) {
	for dep, want := range map[string]string{
		"flask!=3.0.1; sys_platform == 'win32'":                              "",
		"flask; sys_platform != 'linux'":                                     "",
		"flask; sys.platform == 'win32'":                                     "",
		"flask; os.name == 'nt'":                                             "",
		"flask; 'Windows' == platform_system":                                "",
		"flask; platform_system == 'Linux'":                                  "flask",
		"flask; platform_system == 'linux'":                                  "",
		"flask; os_name == 'nt'":                                             "",
		"flask; sys_platform in 'win32,darwin'":                              "",
		"flask; 'lin' not in sys_platform":                                   "",
		"flask; python_version >= '3.10'":                                    "flask",
		"flask; python_version >= '3.10' and os_name == 'nt'":                "",
		"flask; sys_platform == 'win32' or python_version >= '3.10'":         "flask",
		"flask; (os_name == 'nt' or os_name == 'posix') and os_name == 'nt'": "",
		"flask; os_name == 'posix' or os_name == 'nt' and os_name == 'nt'":   "flask",
		"flask; sys_platform == 'win32' or":                                  "flask",
		"flask@https://example.org/pkg;v=1":                                  "flask",
		"flask@https://example.org/pkg;v=1 ; sys_platform == 'win32'":        "",
	} {
		assert.Equal(t, want, parsePyDep(dep), "dep %q", dep)
	}
}

func TestPythonRequirementsMarkers(t *testing.T) {
	files := map[string]string{
		"requirements.txt": "Flask; sys_platform == 'win32' \\\n    or sys_platform == 'linux' # use Flask\n" +
			"fastapi; platform_system == 'Windows' \\\n    --hash=sha256:abc\n",
	}
	si := scanFiles(t, files)
	require.NotNil(t, si)
	assert.Equal(t, "Flask", si.Family)
	assert.False(t, si.SkipDeploy)

	files["app.py"] = ""
	si = scanFiles(t, files)
	require.NotNil(t, si)
	assert.Equal(t, "Flask", si.Family)
	assert.True(t, si.SkipDeploy, "an active Flask requirement still uses the Flask scanner")
}

func TestPythonRequirementsFile(t *testing.T) {
	for _, filename := range []string{"requirements.txt", "requirements.in"} {
		t.Run(filename, func(t *testing.T) {
			files := map[string]string{filename: "flask!=3.0.1\n"}
			if filename == "requirements.txt" {
				files["requirements.in"] = "fastapi\n"
			}
			src := scanFiles(t, files)
			require.NotNil(t, src)
			require.Equal(t, "Flask", src.Family)
			dockerfile := string(sourceFile(t, src, "Dockerfile"))
			assert.Contains(t, dockerfile, "COPY "+filename+" ./")
			assert.Contains(t, dockerfile, "pip install -r "+filename)
		})
	}
}

// A framework pinned away from one release (flask!=3.0.1) is still Flask.
func TestConfigureRequirementsExcludedVersion(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "requirements.txt"), []byte("flask!=3.0.1\ngunicorn\n"), 0o644))

	src, err := configRequirements(dir, nil, "requirements.txt")
	require.NoError(t, err)
	require.NotNil(t, src, "flask!=3.0.1 should be detected as a Flask app")
	assert.Equal(t, "Flask", src.Family)
}

func TestPythonTOMLMarkers(t *testing.T) {
	const win = "sys_platform == 'win32'"
	for _, tc := range []struct {
		name    string
		files   map[string]string
		family  string
		storage bool
	}{
		{"PEP 621", map[string]string{
			"pyproject.toml": "[project]\ndependencies = [\"django\", \"boto3; " + win + "\"]\n",
		}, "Django", false},
		{"Windows-only Django", map[string]string{
			"pyproject.toml": "[project]\ndependencies = [\"fastapi[standard]\", \"Django; " + win + "\"]\n",
		}, "FastAPI", false},
		{"Poetry 2 metadata does not override markers", map[string]string{
			"pyproject.toml": "[project]\ndependencies = [\"fastapi\", \"boto3; " + win + "\"]\n[tool.poetry.dependencies]\nboto3 = {source='private'}\n",
			"poetry.lock":    "",
		}, "FastAPI", false},
		{"Poetry selects one active alternative", map[string]string{
			"pyproject.toml": "[tool.poetry.dependencies]\ndjango='*'\nboto3 = [{platform='darwin'}, {platform='linux'}]\n",
		}, "Django", true},
		{"Poetry excludes all alternatives", map[string]string{
			"pyproject.toml": "[tool.poetry.dependencies]\ndjango='*'\nboto3 = [{platform='darwin'}, {platform='win32'}]\n",
		}, "Django", false},
		{"locked Poetry ignores stale requirements", map[string]string{
			"pyproject.toml":   "[tool.poetry.dependencies]\ndjango='*'\nboto3 = {markers=\"" + win + "\"}\n",
			"poetry.lock":      "",
			"requirements.txt": "django\nboto3\n",
		}, "Django", false},
		{"Pipfile", map[string]string{
			"Pipfile": "[packages]\ndjango='*'\nboto3={version='*', sys_platform=\"== 'win32'\"}\n",
		}, "Django", false},
		{"Pipenv Flask", map[string]string{
			"Pipfile": "[packages]\nflask='*'\nboto3={markers=\"" + win + "\"}\n", "Pipfile.lock": "{}",
		}, "Flask", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			si := scanFiles(t, tc.files)
			require.NotNil(t, si)
			assert.Equal(t, tc.family, si.Family)
			assert.Equal(t, tc.storage, si.ObjectStorageDesired)
		})
	}
}

func TestPythonRequirementsIncludes(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "app")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "deps"), 0o755))
	for name, contents := range map[string]string{
		"requirements.in": "-rdeps/base.in\n--requirement deps/base.in\n--constraint pins.txt\n-r ../outside.txt\n-r https://example.org/remote.txt\n",
		"deps/base.in":    "-r ../requirements.in\n-r ../common.in\ngunicorn\n",
		"common.in":       "redis; sys_platform == 'win32'\nDjango==5.2\n",
		"pins.txt":        "boto3==1.34\n",
		"../outside.txt":  "psycopg\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644))
	}
	deps, includes, err := readPythonRequirements(filepath.Join(dir, "requirements.in"))
	require.NoError(t, err)
	assert.True(t, includes)
	assert.ElementsMatch(t, []string{"gunicorn", "Django==5.2"}, deps)
}

func TestFlaskIncludes(t *testing.T) {
	si := scanFiles(t, map[string]string{
		"requirements.txt": "Flask\n-c pins.txt\n",
		"pins.txt":         "Flask==3.0.0\n",
		"app.py":           "",
	})
	require.NotNil(t, si)
	require.Equal(t, "Flask", si.Family)
	before, _, ok := strings.Cut(string(sourceFile(t, si, "Dockerfile")), "pip3 install -r requirements.txt")
	require.True(t, ok)
	assert.Contains(t, before, "COPY . .")
}
