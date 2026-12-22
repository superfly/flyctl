package scanner

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/pkg/errors"

	"github.com/pelletier/go-toml/v2"
	"github.com/superfly/flyctl/internal/command/launch/plan"
	"github.com/superfly/flyctl/terminal"
)

type PyDepStyle string

const (
	Poetry PyDepStyle = "poetry"
	Pipenv PyDepStyle = "pipenv"
	Pep621 PyDepStyle = "pep621"
	Pip    PyDepStyle = "pip"
)

type PyApp string

const (
	FastAPI   PyApp = "fastapi"
	Flask     PyApp = "flask"
	Streamlit PyApp = "streamlit"
)

var supportedApps = []PyApp{FastAPI, Flask, Streamlit}

type PyProjectToml struct {
	Project struct {
		Name           string
		Version        string
		Dependencies   []string
		RequiresPython string `toml:"requires-python"`
	}
	Tool struct {
		Poetry struct {
			Name         string
			Version      string
			Dependencies map[string]any
		}
	}
}

type Pipfile struct {
	Packages map[string]any
	Requires PipfileRequires `json:"requires" toml:"requires"`
}

type PipfileRequires struct {
	PythonVersion string `json:"python_version" toml:"python_version"`
}

type PipfileLock struct {
	Meta struct {
		Requires PipfileRequires `json:"requires" toml:"requires"`
	} `json:"_meta"`
}

type PyCfg struct {
	pyVersion        string
	appName          string
	deps             []string
	depStyle         PyDepStyle
	requirementsFile string
}

func findEntrypoint(dep string) *os.File {
	var entrypoint *os.File = nil
	filepath.Walk(".", func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if filepath.Ext(path) == ".py" && !strings.Contains(path, ".venv") {
			file, err := os.Open(path)
			if err != nil {
				return err
			}
			defer file.Close() // skipcq: GO-S2307

			scanner := bufio.NewScanner(file)
			for scanner.Scan() {
				line := scanner.Text()
				if strings.Contains(line, "import") && strings.Contains(line, dep) {
					entrypoint = file
				}
			}

			if err := scanner.Err(); err != nil {
				return err
			}
		}

		return nil
	})

	return entrypoint
}

func parsePyDep(dep string) string {
	// Evaluate markers before folding case. "Linux" and "linux" are
	// different values in a Python platform comparison.
	if !pythonRequirementApplies(dep) {
		return ""
	}
	return pythonDepName(dep)
}

func pythonDepNames(requirements []string) []string {
	for i, dep := range requirements {
		requirements[i] = pythonDepName(dep)
	}

	return requirements
}

func pythonDepName(dep string) string {
	dep = strings.TrimSpace(dep)
	if end := strings.IndexAny(dep, " \t;[=<>~!@(,"); end >= 0 {
		dep = dep[:end]
	}

	return strings.ToLower(dep)
}

// readPythonRequirements returns logical lines that can apply on Linux.
// Filter here so the Django and Flask scanners see the same dependencies.
func readPythonRequirements(filename string) ([]string, error) {
	file, err := os.Open(filename)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var lines []string
	var continued strings.Builder
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		// pip joins continued lines before reading markers or hash options.
		if part, more := strings.CutSuffix(line, "\\"); more {
			continued.WriteString(part)
			continue
		}
		if continued.Len() > 0 {
			continued.WriteString(line)
			line = continued.String()
			continued.Reset()
		}
		if strings.Contains(line, "#") {
			line = requirementsComment.ReplaceAllString(line, "")
		}
		if pythonRequirementApplies(line) {
			lines = append(lines, line)
		}
	}

	return lines, scanner.Err()
}

func intoSource(cfg PyCfg) (*SourceInfo, error) {
	vars := make(map[string]any)
	vars["pyVersion"] = cfg.pyVersion
	vars["appName"] = cfg.appName
	vars["requirementsFile"] = cfg.requirementsFile
	var app PyApp
	for _, dep := range cfg.deps {
		if !slices.Contains(supportedApps, PyApp(dep)) || PyApp(dep) == app {
			// Not a framework, or one already found: Poetry 2 projects can list
			// a framework under both [project] and [tool.poetry.dependencies].
			continue
		}
		if app == "" {
			app = PyApp(dep)
		} else {
			terminal.Warn("Multiple supported Python frameworks found")

			return nil, nil
		}
	}

	runtime := plan.RuntimeStruct{Language: "python"}

	vars[string(cfg.depStyle)] = true
	objectStorage := slices.Contains(cfg.deps, "boto3") || slices.Contains(cfg.deps, "boto")
	switch app {
	case "":
		terminal.Warn("No supported Python frameworks found")

		return nil, nil
	case FastAPI:
		vars["fastapi"] = true

		return &SourceInfo{
			Files:                templatesExecute("templates/python-docker", vars),
			Family:               "FastAPI",
			Port:                 8000,
			ObjectStorageDesired: objectStorage,
			Runtime:              runtime,
		}, nil
	case Flask:
		vars["flask"] = true

		return &SourceInfo{
			Files:                templatesExecute("templates/python-docker", vars),
			Family:               "Flask",
			Port:                 8080,
			ObjectStorageDesired: objectStorage,
			Runtime:              runtime,
		}, nil
	case Streamlit:
		vars["streamlit"] = true
		entrypoint := findEntrypoint("streamlit")
		if entrypoint == nil {
			return nil, nil
		} else {
			vars["entrypoint"] = entrypoint.Name()
		}

		return &SourceInfo{
			Files:                templatesExecute("templates/python-docker", vars),
			Family:               "Streamlit",
			Port:                 8501,
			ObjectStorageDesired: objectStorage,
			Runtime:              runtime,
		}, nil
	default:
		return nil, nil
	}
}

func configPoetry(sourceDir string, _ *ScannerConfig) (*SourceInfo, error) {
	if !checksPass(sourceDir, fileExists("poetry.lock")) || !checksPass(sourceDir, fileExists("pyproject.toml")) {
		return nil, nil
	}
	doc, err := os.ReadFile("pyproject.toml")
	if err != nil {
		return nil, errors.Wrap(err, "Error reading pyproject.toml")
	}

	var pyProject PyProjectToml
	if err := toml.Unmarshal(doc, &pyProject); err != nil {
		return nil, errors.Wrap(err, "Error parsing pyproject.toml")
	}
	deps := pyProject.Tool.Poetry.Dependencies
	appName := pyProject.Tool.Poetry.Name
	if appName == "" {
		appName = pyProject.Project.Name
	}
	pyVersion, _ := deps["python"].(string)
	if pyVersion == "" {
		pyVersion = pyProject.Project.RequiresPython
	}
	pyVersion = pythonVersionFromConstraint(pyVersion)

	depList := pythonDepNames(pythonTOMLRequirements(pyProject.Project.Dependencies, deps))
	if len(depList) == 0 {
		return nil, nil
	}
	terminal.Info("Detected Poetry project")

	if pyVersion == "" {
		// Not given, or a table or list of constraints.
		pyVersion, _, err = extractPythonVersion()
		if err != nil {
			return nil, err
		}
	}
	cfg := PyCfg{pyVersion: pyVersion, appName: appName, deps: depList, depStyle: Poetry}

	return intoSource(cfg)
}

func configPyProject(sourceDir string, _ *ScannerConfig) (*SourceInfo, error) {
	if !checksPass(sourceDir, fileExists("pyproject.toml")) {
		return nil, nil
	}
	doc, err := os.ReadFile("pyproject.toml")
	if err != nil {
		return nil, errors.Wrap(err, "Error reading pyproject.toml")
	}
	var pyProject PyProjectToml
	if err := toml.Unmarshal(doc, &pyProject); err != nil {
		return nil, errors.Wrap(err, "Error parsing pyproject.toml")
	}
	deps := pyProject.Project.Dependencies
	if len(deps) == 0 {
		// Often a pyproject.toml that only configures tools (ruff, black, ...);
		// the dependencies may be in a Pipfile or requirements.txt.
		return nil, nil
	}
	terminal.Info("Detected pyproject.toml")
	var depList []string
	for _, dep := range deps {
		depList = append(depList, parsePyDep(dep))
	}
	appName := pyProject.Project.Name
	pyVersion := pythonVersionFromConstraint(pyProject.Project.RequiresPython)
	if pyVersion == "" {
		extracted, _, err := extractPythonVersion()
		if err != nil {
			return nil, err
		}
		pyVersion = extracted
	}

	cfg := PyCfg{pyVersion: pyVersion, appName: appName, deps: depList, depStyle: Pep621}

	return intoSource(cfg)
}

func configPipfile(sourceDir string, _ *ScannerConfig) (*SourceInfo, error) {
	if !checksPass(sourceDir, fileExists("Pipfile", "Pipfile.lock")) {
		return nil, nil
	}
	doc, err := os.ReadFile("Pipfile")
	if err != nil {
		return nil, errors.Wrap(err, "Error reading Pipfile")
	}
	var pipfile Pipfile
	if err := toml.Unmarshal(doc, &pipfile); err != nil {
		return nil, errors.Wrap(err, "Error parsing Pipfile")
	}
	deps := pipfile.Packages
	if len(deps) == 0 {
		// Maybe only [dev-packages], with the app's in requirements.txt.
		return nil, nil
	}
	terminal.Info("Detected Pipfile")
	depList := pythonDepNames(pythonTOMLRequirements(nil, deps))

	pyVersion, _, err := extractPythonVersion()
	if err != nil {
		return nil, err
	}

	appName := filepath.Base(sourceDir)
	cfg := PyCfg{pyVersion: pyVersion, appName: appName, deps: depList, depStyle: Pipenv}

	return intoSource(cfg)
}

var pythonRequirementsFiles = []string{"requirements.txt", "requirements.in"}

func pythonRequirementsFile(sourceDir string) string {
	for _, filename := range pythonRequirementsFiles {
		if checksPass(sourceDir, fileExists(filename)) {
			return filename
		}
	}

	return ""
}

func configRequirements(sourceDir string, _ *ScannerConfig) (*SourceInfo, error) {
	filename := pythonRequirementsFile(sourceDir)
	if filename == "" {
		return nil, nil
	}
	terminal.Info("Detected " + filename)
	deps, err := readPythonRequirements(filepath.Join(sourceDir, filename))
	if err != nil {
		return nil, err
	}
	pyVersion, _, err := extractPythonVersion()
	if err != nil {
		return nil, err
	}
	cfg := PyCfg{
		pyVersion:        pyVersion,
		appName:          filepath.Base(sourceDir),
		deps:             pythonDepNames(deps),
		depStyle:         Pip,
		requirementsFile: filename,
	}

	if len(deps) > 0 {
		if src, err := intoSource(cfg); src != nil || err != nil {
			return src, err
		}
	}

	return pythonBuildpack(sourceDir, cfg), nil
}

func configurePython(sourceDir string, _ *ScannerConfig) (*SourceInfo, error) {
	src, err := configPoetry(sourceDir, nil)
	if src != nil || err != nil {
		return src, err
	}
	src, err = configPyProject(sourceDir, nil)
	if src != nil || err != nil {
		return src, err
	}
	src, err = configPipfile(sourceDir, nil)
	if src != nil || err != nil {
		return src, err
	}
	src, err = configRequirements(sourceDir, nil)
	if src != nil || err != nil {
		return src, err
	}
	if !checksPass(sourceDir, fileExists("environment.yml", "poetry.lock", "Pipfile", "setup.py", "setup.cfg")) {
		return nil, nil
	}

	pythonVersion, _, err := extractPythonVersion()
	if err != nil {
		return nil, err
	}

	return pythonBuildpack(sourceDir, PyCfg{pyVersion: pythonVersion}), nil
}

func pythonBuildpack(sourceDir string, cfg PyCfg) *SourceInfo {
	files := templates("templates/python")
	deployDocs := `We have generated a simple Procfile for you. Modify it to fit your needs and run "fly deploy" to deploy your application.`
	if cmd := pythonWebCommand(sourceDir, cfg.deps); cmd != "" {
		files = append(files, SourceFile{
			Path:     "Procfile",
			Contents: []byte("# TODO: Modify this Procfile to fit your needs\nweb: " + cmd + "\n"),
		})
	} else {
		terminal.Warn("Could not determine how to start your Python app: gunicorn isn't in your dependencies and no app.py or main.py was found")
		deployDocs = `Add a Procfile with a "web:" command that starts your application, then run "fly deploy" to deploy it.`
	}

	s := &SourceInfo{
		Files:   files,
		Builder: "paketobuildpacks/builder:base",
		Family:  "Python",
		Port:    8080,
		Env: map[string]string{
			"PORT": "8080",
		},
		SkipDeploy: true,
		DeployDocs: deployDocs,
		Runtime:    plan.RuntimeStruct{Language: "python", Version: cfg.pyVersion},
	}
	if cfg.requirementsFile == "requirements.in" {
		// Paketo looks for requirements.txt unless given the path at build time.
		s.BuildArgs = map[string]string{"BP_PIP_REQUIREMENT": cfg.requirementsFile}
	}

	return s
}

// pythonWebCommand picks the Procfile web command for the buildpack fallback.
// It only uses gunicorn when the app installs it, since the buildpack image
// contains nothing beyond the app's own dependencies.
func pythonWebCommand(sourceDir string, requirements []string) string {
	if slices.Contains(requirements, "gunicorn") {
		return "gunicorn app:app"
	}
	for _, filename := range []string{"pyproject.toml", "Pipfile"} {
		if checksPass(sourceDir, fileExists(filename)) {
			deps, _, err := readPythonTOMLRequirements(filepath.Join(sourceDir, filename))
			if err == nil && slices.Contains(pythonDepNames(deps), "gunicorn") {
				return "gunicorn app:app"
			}
		}
	}
	depFiles := []string{"setup.py", "setup.cfg", "environment.yml"}
	for _, f := range depFiles {
		if checksPass(sourceDir, dirContains(f, "gunicorn")) {
			return "gunicorn app:app"
		}
	}

	for _, entrypoint := range []string{"app.py", "main.py"} {
		if checksPass(sourceDir, fileExists(entrypoint)) {
			return "python " + entrypoint
		}
	}

	return ""
}

// pythonVersionFromConstraint returns the Python version for the image tag
// from a version constraint: its lower bound, e.g. "3.10" for ">=3.10,<4.0",
// "^3.10" or "3.10.*". It returns "" when the constraint has no lower bound
// ("<3.13") or isn't a version at all.
func pythonVersionFromConstraint(constraint string) string {
	for _, part := range strings.Split(constraint, ",") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, "<") || strings.HasPrefix(part, "!=") {
			continue
		}
		part = strings.TrimLeft(part, "^~=> ")
		end := strings.IndexFunc(part, func(r rune) bool { return !unicode.IsDigit(r) && r != '.' })
		if end >= 0 {
			part = part[:end]
		}
		if part = strings.Trim(part, "."); part != "" {
			return part
		}
	}

	return ""
}

func extractPythonVersion() (string, bool, error) {
	var pipfileLock PipfileLock
	contents, err := os.ReadFile("Pipfile.lock")
	if err == nil {
		if err := json.Unmarshal(contents, &pipfileLock); err == nil {
			if pyVersion := pipfileLock.Meta.Requires.PythonVersion; pyVersion != "" {
				return pyVersion, true, nil
			}
		}
	}

	/* Example Output:
	   Python 3.11.2
	   Python 3.12.0b4
	*/
	pythonVersionOutput := "Python 3.12.0" // Fallback to 3.12

	cmd := exec.Command("python3", "--version")
	out, err := cmd.CombinedOutput()
	if err == nil {
		pythonVersionOutput = string(out)
	} else {
		cmd := exec.Command("python", "--version")
		out, err := cmd.CombinedOutput()
		if err == nil {
			pythonVersionOutput = string(out)
		}
	}

	re := regexp.MustCompile(`Python ([0-9]+\.[0-9]+\.[0-9]+(?:[a-zA-Z]+[0-9]+)?)`)
	match := re.FindStringSubmatch(pythonVersionOutput)

	if len(match) > 1 {
		version := match[1]
		nonNumericRegex := regexp.MustCompile(`[^0-9.]`)
		pinned := nonNumericRegex.MatchString(version)

		return version, pinned, nil
	}

	return "", false, fmt.Errorf("Could not find Python version")
}
