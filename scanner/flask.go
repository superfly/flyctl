package scanner

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/superfly/flyctl/internal/command/launch/plan"
)

func configureFlask(sourceDir string, _ *ScannerConfig) (*SourceInfo, error) {
	if !checksPass(sourceDir, fileExists("requirements.txt")) || !checksPass(sourceDir, fileExists("app.py", "wsgi.py")) {
		return nil, nil
	}

	// Preserve this scanner's precedence for capitalized Flask, but ignore
	// a Flask requirement that pip will skip in the Linux image.
	deps, err := readPythonRequirements(filepath.Join(sourceDir, "requirements.txt"))
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(deps, func(dep string) bool {
		return strings.Contains(dep, "Flask") && pythonRequirementApplies(dep)
	}) {
		return nil, nil
	}

	vars := make(map[string]any)

	// Extract Python version
	// TODO: support pinned versions
	pythonFullVersion, _, err := extractPythonVersion()
	if err != nil {
		return nil, err
	} else if pythonFullVersion == "" {
		return nil, fmt.Errorf("could not find Python version")
	}
	vars["pythonVersion"] = pythonFullVersion

	// Generate a simple Dockerfile
	s := &SourceInfo{
		Files:      templatesExecute("templates/flask", vars),
		Family:     "Flask",
		Port:       8080,
		SkipDeploy: true,
		DeployDocs: `We have generated a simple Dockerfile for you. Modify it to fit your needs and run "fly deploy" to deploy your application.`,
		Runtime:    plan.RuntimeStruct{Language: "python"},
	}

	return s, nil
}
