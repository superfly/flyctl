package scanner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/blang/semver"
	"github.com/logrusorgru/aurora"
	"github.com/mattn/go-zglob"
	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/command/launch/plan"
)

// setup django with a postgres database
func configureDjango(sourceDir string, config *ScannerConfig) (*SourceInfo, error) {
	requirementsHasDjango := checksPass(sourceDir, dirContains("requirements.txt", "(?i)Django"))
	pipfileHasDjango := checksPass(sourceDir, dirContains("Pipfile", "(?i)Django"))
	pyprojectHasDjango := checksPass(sourceDir, dirContains("pyproject.toml", "(?i)Django"))
	if !requirementsHasDjango && !pipfileHasDjango && !pyprojectHasDjango {
		return nil, nil
	}
	var hasPEP621, hasPoetryMetadata bool
	if pyprojectHasDjango {
		pyproject, err := readTomlFile(filepath.Join(sourceDir, "pyproject.toml"))
		if err != nil {
			return nil, err
		}
		_, hasPEP621 = pyproject["project"]
		if tool, ok := pyproject["tool"].(map[string]any); ok {
			_, hasPoetryMetadata = tool["poetry"]
		}
	}
	legacyPoetry := !hasPEP621 && hasPoetryMetadata

	port := config.ExistingPort
	if port <= 0 {
		port = 8000
	}
	portString := strconv.Itoa(port)
	s := &SourceInfo{
		Family: "Django",
		Port:   port,
		Env: map[string]string{
			"PORT": portString,
		},
		Secrets: []Secret{
			{
				Key:  "SECRET_KEY",
				Help: "Django needs a random, secret key. Use the random default we've generated, or generate your own.",
				Generate: func() (string, error) {
					return helpers.RandString(64)
				},
			},
		},
		SkipDeploy:     false,
		ConsoleCommand: "/code/manage.py shell",
	}

	vars := make(map[string]any)

	// keep `pythonLatestSupported` up to date: https://devguide.python.org/versions/#supported-versions
	// Keep the default `pythonVersion` as "3.12"
	pythonLatestSupported := "3.9.0"
	pythonVersion := "3.12"

	pythonFullVersion, pinned, err := extractPythonVersion()

	if err == nil && pythonFullVersion != "" {
		if pinned {
			// We pin versions if they're beta or RC and, as such, don't have a
			// minor version equivalent Docker tag.
			pythonVersion = pythonFullVersion
			s.Notice += fmt.Sprintf(`%s It looks like you have Python %s installed, which is not an official release. This version is being explicitly pinned in the generated Dockerfile, and should be changed to an official release before deploying to production.`, aurora.Yellow("[WARNING]"), pythonFullVersion)
		} else {
			userVersion, userErr := semver.ParseTolerant(pythonFullVersion)
			supportedVersion, supportedErr := semver.ParseTolerant(pythonLatestSupported)

			if userErr == nil && supportedErr == nil {
				// if Python version is below 3.9.0, use Python 3.12 (default)
				// it is required to have Major, Minor and Patch (e.g. 3.12.0) to be able to use GT
				// but only Major and Minor (e.g. 3.12) is used in the Dockerfile
				if userVersion.GTE(supportedVersion) {
					v, err := semver.Parse(pythonFullVersion)
					if err == nil {
						pythonVersion = fmt.Sprintf("%d.%d", v.Major, v.Minor)
					}
					s.Notice += fmt.Sprintf(`
%s Python %s was detected. 'python:%s-slim' image will be set in the Dockerfile.
`, aurora.Faint("[INFO]"), pythonFullVersion, pythonVersion)
				} else {
					s.Notice += fmt.Sprintf(`
%s It looks like you have Python %s installed, but it has reached its end of support. Using Python %s to build your image instead.
Make sure to update the Dockerfile to use an image that is compatible with the Python version you are using.
%s We highly recommend that you update your application to use Python %s or newer. (https://devguide.python.org/versions/#supported-versions)
`, aurora.Yellow("[WARNING]"), pythonFullVersion, pythonVersion, aurora.Yellow("[WARNING]"), pythonLatestSupported)
				}
			}
		}
	} else {
		s.Notice += fmt.Sprintf(`
%s Python version was not detected. Using Python %s to build your image instead.
Make sure to update the Dockerfile to use an image that is compatible with the Python version you are using.
%s We highly recommend that you update your application to use Python %s or newer. (https://devguide.python.org/versions/#supported-versions)
`, aurora.Yellow("[WARNING]"), pythonVersion, aurora.Yellow("[WARNING]"), pythonLatestSupported)
	}

	vars["port"] = port
	vars["pythonVersion"] = pythonVersion
	vars["pinnedPythonVersion"] = pinned

	switch {
	case pipfileHasDjango && checksPass(sourceDir, fileExists("Pipfile.lock")):
		vars["pipenv"] = true
	case pyprojectHasDjango && checksPass(sourceDir, fileExists("poetry.lock")):
		vars["poetry"] = true
	case pyprojectHasDjango && legacyPoetry:
		vars["poetryUnlocked"] = true
	case requirementsHasDjango:
		// The default template path installs requirements.txt.
	case pipfileHasDjango:
		vars["pipenvUnlocked"] = true
	case checksPass(sourceDir, fileExists("uv.lock")):
		vars["uvLock"] = true
	default:
		vars["pyproject"] = true
	}

	wsgiFiles, err := zglob.Glob(`./**/wsgi.py`)

	if err == nil && len(wsgiFiles) > 0 {
		var wsgiFilesProject []string
		for _, wsgiPath := range wsgiFiles {
			// when using a virtual environment to manage the dependencies (e.g. venv), the 'site-packages/' folder is created within the virtual environment folder
			// This folder contains all the (dependencies) packages installed within the virtual environment
			// exclude dependencies matches that contain 'site-packages' in the path (e.g. .venv/lib/python3.12/site-packages/django/core/handlers/wsgi.py)
			if !strings.Contains(wsgiPath, "site-packages") {
				wsgiFilesProject = append(wsgiFilesProject, wsgiPath)
			}
		}

		if len(wsgiFilesProject) > 0 {
			wsgiFilesLen := len(wsgiFilesProject)
			dirPath, _ := path.Split(wsgiFilesProject[wsgiFilesLen-1])
			dirName := path.Base(dirPath)
			vars["wsgiName"] = dirName
			vars["wsgiFound"] = true
			if wsgiFilesLen > 1 {
				// warning: multiple wsgi.py files found
				s.SkipDeploy = true
				s.DeployDocs = s.DeployDocs + fmt.Sprintf(`
Multiple wsgi.py files were found in your Django application:
[%s]
Before proceeding, make sure '%s' is the module containing a WSGI application object named 'application'. If not, update your Dockefile.
This module is used on Dockerfile to start the Gunicorn server process.
`, strings.Join(wsgiFilesProject, ", "), dirPath)
			}
		}
	}

	if checksPass(sourceDir, dirContains("requirements.txt", "gunicorn")) ||
		checksPass(sourceDir, dirContains("Pipfile", "gunicorn")) ||
		checksPass(sourceDir, dirContains("pyproject.toml", "gunicorn")) {
		vars["hasGunicorn"] = true
	}

	if checksPass(sourceDir, dirContains("requirements.txt", "daphne")) ||
		checksPass(sourceDir, dirContains("Pipfile", "daphne")) ||
		checksPass(sourceDir, dirContains("pyproject.toml", "daphne")) {
		vars["hasDaphne"] = true
	}

	if checksPass(sourceDir, dirContains("requirements.txt", "uvicorn")) ||
		checksPass(sourceDir, dirContains("Pipfile", "uvicorn")) ||
		checksPass(sourceDir, dirContains("pyproject.toml", "uvicorn")) {
		vars["hasUvicorn"] = true
	}

	if checksPass(sourceDir, dirContains("requirements.txt", "redis")) ||
		checksPass(sourceDir, dirContains("Pipfile", "redis")) ||
		checksPass(sourceDir, dirContains("pyproject.toml", "redis")) {
		s.RedisDesired = true
	}

	if checksPass(sourceDir, dirContains("requirements.txt", "boto")) ||
		checksPass(sourceDir, dirContains("Pipfile", "boto")) ||
		checksPass(sourceDir, dirContains("pyproject.toml", "boto")) {
		s.ObjectStorageDesired = true
	}

	asgiFiles, err := zglob.Glob(`./**/asgi.py`)

	if err == nil && len(asgiFiles) > 0 {
		var asgiFilesProject []string
		for _, asgiPath := range asgiFiles {
			// When using a virtual environment to manage the dependencies (e.g. venv),
			// the 'site-packages/' folder is created within the virtual environment
			// folder. This folder contains all the (dependencies) packages installed
			// within the virtual environment.
			// Exclude dependencies matches that contain 'site-packages'.
			if !strings.Contains(asgiPath, "site-packages") {
				asgiFilesProject = append(asgiFilesProject, asgiPath)
			}
		}

		if len(asgiFilesProject) > 0 {
			asgiFilesLen := len(asgiFilesProject)
			dirPath, _ := path.Split(asgiFilesProject[asgiFilesLen-1])
			dirName := path.Base(dirPath)
			vars["asgiName"] = dirName
			vars["asgiFound"] = true
			if asgiFilesLen > 1 {
				// Warning: multiple asgi.py files found.
				s.SkipDeploy = true
				s.DeployDocs = s.DeployDocs + fmt.Sprintf(`
Multiple asgi.py files were found in your Django application:
[%s]
Before proceeding, make sure '%s' is the module containing a ASGI application object named 'application'. If not, update your Dockefile.
This module is used on Dockerfile to start the Daphne server process.
`, strings.Join(asgiFilesProject, ", "), dirPath)
			}
		}
	}

	settingsFiles, err := djangoSettingsFiles(sourceDir, "**/settings.py")
	if err == nil && len(settingsFiles) == 0 {
		settingsFiles, err = djangoSettingsFiles(sourceDir, "**/settings/*prod*.py")
	}
	if err == nil && len(settingsFiles) > 0 {
		settingsFilesLen := len(settingsFiles)
		// check if multiple settings.py files were found; warn the user it's not recommended and what to do instead
		if settingsFilesLen > 1 {
			// warning: multiple settings.py files found
			s.SkipDeploy = true
			s.DeployDocs = s.DeployDocs + fmt.Sprintf(`
Multiple 'settings.py' files were found in your Django application:
[%s]
It's not recommended to have multiple 'settings.py' files.
Instead, you can have a 'settings/' folder with the settings files according to the different environments (e.g., local.py, staging.py, production.py).
In this case, you can specify which settings file to use when running the Django application by setting the 'DJANGO_SETTINGS_MODULE' environment variable to the corresponding settings file.
`, strings.Join(settingsFiles, ", "))
		}
		// startproject leaves ALLOWED_HOSTS empty, and Django then answers
		// every request to the app's hostname with a 400. This goes in Notice
		// because DeployDocs is only printed when launch doesn't deploy. With
		// several settings files we can't tell which one the app runs with.
		if settingsFilesLen == 1 {
			if data, err := os.ReadFile(filepath.Join(sourceDir, settingsFiles[0])); err == nil &&
				djangoAllowedHostsIsEmpty(string(data)) && djangoRunsWithSettings(sourceDir, settingsFiles[0]) {
				s.Notice += fmt.Sprintf(`
[WARNING] 'ALLOWED_HOSTS' is empty in '%s'. Unless another settings module fills it in, Django will answer requests to your app with "Bad Request (400)".
Add your app's hostname below that line and run 'fly deploy', for example:

    if os.environ.get("FLY_APP_NAME"):
        ALLOWED_HOSTS.append(f"{os.environ['FLY_APP_NAME']}.fly.dev")

(with 'import os' at the top of the file)
`, settingsFiles[0])
			}
		}
		for _, settingsPath := range settingsFiles {
			data, err := os.ReadFile(filepath.Join(sourceDir, settingsPath))
			if err != nil {
				continue
			}

			// A dynamic STATIC_ROOT still needs collectstatic, even when we
			// can't tell fly.toml where to serve the result from.
			settings := djangoComments.ReplaceAllString(string(data), "")

			if djangoRootSetting.MatchString(settings) {
				if settingsFilesLen == 1 && !config.HasStatics {
					if guestPath := djangoStaticPath(settingsPath, settings); guestPath != "" {
						s.Statics = []Static{{GuestPath: guestPath, UrlPrefix: "/static/"}}
					}
				}
				if !config.HasStatics && len(s.Statics) == 0 {
					s.Notice += "Could not determine the path to STATIC_ROOT, so fly launch skipped [[statics]]. To serve these files with Fly, add a [[statics]] entry to fly.toml.\n"
				}
				vars["collectStatic"] = true
				s.DeployDocs = s.DeployDocs + fmt.Sprintf(`
'STATIC_ROOT' setting was detected in '%s'!
Static files will be collected during build time by running 'python manage.py collectstatic' on Dockerfile.
`, settingsPath)
				// check if django.core.management.utils.get_random_secret_key() is used to set a default secret key
				// if not found, set a random SECRET_KEY for building purposes
				if checksPass(sourceDir, dirContains(settingsPath, "default=get_random_secret_key()")) {
					vars["hasRandomSecretKey"] = true
				} else {
					// generate a random 50 character random string usable as a SECRET_KEY setting value on Dockerfile
					// based on https://github.com/django/django/blob/main/django/core/management/utils.py#L79
					randomSecretKey, err := helpers.RandString(50)
					if err == nil {
						vars["randomSecretKey"] = randomSecretKey
						s.DeployDocs = s.DeployDocs + fmt.Sprintf(`
A default SECRET_KEY was not detected in '%s'!
A generated SECRET_KEY "%s" was set on Dockerfile for building purposes.
Optionally, you can use django.core.management.utils.get_random_secret_key() to set the SECRET_KEY default value in your %s.
`, settingsPath, randomSecretKey, settingsPath)
					}
				}

				break
			}
		}
	}

	// check if project has a postgres dependency
	if checksPass(sourceDir, dirContains("requirements.txt", "psycopg")) ||
		checksPass(sourceDir, dirContains("Pipfile", "psycopg")) ||
		checksPass(sourceDir, dirContains("pyproject.toml", "psycopg")) {
		vars["hasPostgres"] = true
		s.ReleaseCmd = "python manage.py migrate --noinput"
		s.DatabaseDesired = DatabaseKindPostgres

		if !checksPass(sourceDir, dirContains("requirements.txt", "django-environ", "dj-database-url")) {
			s.SkipDeploy = true
			s.DeployDocs = s.DeployDocs + `
Your Django app is almost ready to deploy!

We recommend using the django-environ(pip install django-environ) or dj-database-url(pip install dj-database-url) to parse the DATABASE_URL from os.environ['DATABASE_URL']

For detailed documentation, see https://fly.dev/docs/django/
		`
		} else {
			s.DeployDocs = s.DeployDocs + `
For detailed documentation, see https://fly.dev/docs/django/
		`
		}
	}

	// compute command to run the server
	var cmd []string

	if vars["asgiFound"] == true && vars["hasUvicorn"] == true {
		cmd = []string{"gunicorn", "--bind", ":" + portString, "--workers", "2", "--worker-class", "uvicorn.workers.UvicornWorker", vars["asgiName"].(string) + ".asgi"}
	} else if vars["asgiFound"] == true && vars["hasDaphne"] == true {
		cmd = []string{"daphne", "-b", "0.0.0.0", "-p", portString, vars["asgiName"].(string) + ".asgi"}
	} else if vars["wsgiFound"] == true && vars["hasGunicorn"] == true {
		cmd = []string{"gunicorn", "--bind", ":" + portString, "--workers", "2", vars["wsgiName"].(string) + ".wsgi"}
	} else {
		// Warn if WSGI is found but gunicorn is not available
		if vars["wsgiFound"] == true && vars["hasGunicorn"] != true {
			fmt.Printf("%s\n", aurora.Yellow("WARNING: WSGI entrypoint detected but Gunicorn is not installed. Falling back to the Django development server, which is not suitable for production. Please add Gunicorn to your dependencies for production deployments."))
		}
		cmd = []string{"python", "manage.py", "runserver", "0.0.0.0:" + portString}
	}

	// Serialize the array to JSON
	jsonData, err := json.Marshal(cmd)
	if err != nil {
		return nil, err
	}

	vars["cmd"] = string(jsonData)

	// check if project has a celery dependency
	if len(settingsFiles) == 1 {
		if checksPass(sourceDir, dirContains("requirements.txt", "celery")) ||
			checksPass(sourceDir, dirContains("Pipfile", "celery")) ||
			checksPass(sourceDir, dirContains("pyproject.toml", "celery")) {

			segments := strings.Split(settingsFiles[0], string(os.PathSeparator))
			s.Processes = map[string]string{
				"app":    strings.Join(cmd, " "),
				"celery": "celery -A " + segments[0] + " worker --loglevel=INFO",
			}
		}
	}

	// Perform a glob search for */bin/activate
	path := filepath.Join("*", "bin", "activate")
	matches, err := filepath.Glob(path)
	if err != nil {
		return nil, err
	}

	// If we find a virtual environment, set the venv flag and the venvdir variable
	if len(matches) == 1 {
		vars["venv"] = true
		segments := strings.Split(matches[0], string(os.PathSeparator))
		vars["venvdir"] = segments[0]
	}

	s.Files = templatesExecute("templates/django", vars)

	s.Runtime = plan.RuntimeStruct{Language: "python", Version: pythonVersion}

	return s, nil
}

// djangoEmptyAllowedHosts matches the ALLOWED_HOSTS that startproject writes.
var djangoEmptyAllowedHosts = regexp.MustCompile(`(?m)^ALLOWED_HOSTS\s*=\s*\[\s*\][ \t]*(?:#.*)?\r?$`)

// djangoSettingsModule matches the line startproject writes in manage.py,
// wsgi.py and asgi.py, and captures the module:
// os.environ.setdefault('DJANGO_SETTINGS_MODULE', 'mysite.settings')
var djangoSettingsModule = regexp.MustCompile(`\.setdefault\(\s*["']DJANGO_SETTINGS_MODULE["']\s*,\s*["']([\w.]+)["']\s*\)`)

// djangoRunsWithSettings reports whether the project picks its settings
// module the way startproject sets it up, and picks settingsPath.
//
// It is strict on purpose. A project that runs with another module (a
// production.py that imports this one, say) may well set what this file
// leaves empty, and there are more ways to choose a module than we can
// follow: an expression, a helper, a Dockerfile ENV, fly.toml's [env], a
// --settings flag. So manage.py and every wsgi.py and asgi.py have to
// mention DJANGO_SETTINGS_MODULE exactly once, in startproject's own form,
// and a project that already has a Dockerfile or fly.toml gets no warning.
func djangoRunsWithSettings(sourceDir, settingsPath string) bool {
	module := strings.ReplaceAll(strings.TrimSuffix(filepath.ToSlash(settingsPath), ".py"), "/", ".")

	entries, err := os.ReadDir(sourceDir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == "fly.toml" || strings.HasPrefix(name, "Dockerfile") || strings.HasPrefix(name, "Containerfile") {
			return false
		}
	}

	entryPoints := []string{"manage.py"}
	for _, pattern := range []string{"**/wsgi.py", "**/asgi.py"} {
		// the same files the Dockerfile's CMD is chosen from
		found, err := djangoSettingsFiles(sourceDir, pattern)
		if err != nil {
			return false
		}
		entryPoints = append(entryPoints, found...)
	}

	for _, entryPoint := range entryPoints {
		data, err := os.ReadFile(filepath.Join(sourceDir, entryPoint))
		if err != nil {
			return false
		}

		modules := djangoSettingsModule.FindAllSubmatch(data, -1)
		if len(modules) != 1 || bytes.Count(data, []byte("DJANGO_SETTINGS_MODULE")) != 1 ||
			string(modules[0][1]) != module {
			return false
		}
	}

	return true
}

// djangoSettingsFromElsewhere matches the ways a settings file hands its
// names to other code that can set them: a star import, a helper given
// locals(), globals(), vars() or __name__, setattr, exec, or
// django-split-settings' include.
var djangoSettingsFromElsewhere = regexp.MustCompile(`\bimport\s+\*|\b(?:locals|globals|vars|setattr|exec|include)\s*\(|__name__`)

// djangoAllowedHostsIsEmpty reports whether a settings file leaves
// ALLOWED_HOSTS as the empty list that startproject writes.
//
// It errs towards saying no. Telling a working app that it will answer 400
// is worse than staying quiet, so any second mention of the name counts as
// possibly filling it (an append, another assignment, an import, an alias),
// even one that only reads it or sits in a comment or string.
func djangoAllowedHostsIsEmpty(settings string) bool {
	return djangoEmptyAllowedHosts.MatchString(settings) &&
		strings.Count(settings, "ALLOWED_HOSTS") == 1 &&
		!djangoSettingsFromElsewhere.MatchString(settings)
}

// Match relative to the build context, which can differ from the current
// directory when launching with --path.
func djangoSettingsFiles(sourceDir, pattern string) ([]string, error) {
	glob, err := zglob.New(pattern)
	if err != nil {
		return nil, err
	}

	var files []string
	err = fs.WalkDir(os.DirFS(sourceDir), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && entry.Name() == "site-packages" {
			return fs.SkipDir
		}
		if !entry.IsDir() && glob.Match(name) {
			files = append(files, filepath.FromSlash(name))
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return files, nil
}

const djangoRootPath = `BASE_DIR\s*/\s*["']([\w./-]+)["']`

var (
	djangoComments     = regexp.MustCompile(`(?s)""".*?"""|'''.*?'''|#[^\n]*`)
	djangoRootSetting  = regexp.MustCompile(`\bSTATIC_ROOT\b`)
	djangoPathSettings = regexp.MustCompile(`(?m)(?:^|[:;])[ \t]*(?:BASE_DIR|STATIC_ROOT)\b.*$`)
	djangoBaseDir      = regexp.MustCompile(`^BASE_DIR\s*=\s*Path\(__file__\)\.resolve\(\)\.parent\.parent\s*$`)
	djangoLegacyBase   = regexp.MustCompile(`^BASE_DIR\s*=\s*os\.path\.dirname\(os\.path\.dirname\(os\.path\.abspath\(__file__\)\)\)\s*$`)
	djangoRootDir      = regexp.MustCompile(`^STATIC_ROOT\s*=\s*` + djangoRootPath + `\s*$`)
	djangoStringRoot   = regexp.MustCompile(`^STATIC_ROOT\s*=\s*str\(` + djangoRootPath + `\)\s*$`)
	djangoJoinedRoot   = regexp.MustCompile(`^STATIC_ROOT\s*=\s*os\.path\.join\(BASE_DIR,\s*["']([\w./-]+)["']\)\s*$`)
)

// Only infer a directory for the standard Django BASE_DIR and a literal
// subdirectory. Never import settings.py or evaluate project code.
func djangoStaticPath(settingsPath, settings string) string {
	assignments := djangoPathSettings.FindAllString(settings, 3)
	if len(assignments) != 2 || filepath.Dir(settingsPath) == "." {
		return ""
	}
	pathBase := djangoBaseDir.MatchString(assignments[0])
	if !pathBase && !djangoLegacyBase.MatchString(assignments[0]) {
		return ""
	}
	match := djangoJoinedRoot.FindStringSubmatch(assignments[1])
	if match == nil && pathBase {
		match = djangoRootDir.FindStringSubmatch(assignments[1])
		if match == nil {
			match = djangoStringRoot.FindStringSubmatch(assignments[1])
		}
	}
	if match == nil {
		return ""
	}
	dir := strings.TrimSuffix(match[1], "/")
	if dir == "." || !fs.ValidPath(dir) {
		return ""
	}

	// COPY . /code preserves the directory containing the project package.
	project := filepath.Dir(filepath.Dir(settingsPath))

	return path.Join("/code", filepath.ToSlash(project), dir)
}
