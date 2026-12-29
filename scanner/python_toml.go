package scanner

import (
	"path/filepath"
	"slices"
	"strings"
)

// Poetry and Pipenv accept a version string or a table. Poetry also
// allows alternative tables for the same package on different platforms.
func pythonTableEntryApplies(entry any) bool {
	switch v := entry.(type) {
	case []any:
		return len(v) == 0 || slices.ContainsFunc(v, pythonTableEntryApplies)
	case map[string]any:
		if marker, ok := v["markers"].(string); ok && !pythonMarkerAllowsLinux(marker) {
			return false
		}
		for _, key := range []string{"sys_platform", "os_name", "platform_system"} {
			if clause, ok := v[key].(string); ok && !pythonMarkerAllowsLinux(key+" "+clause) {
				return false
			}
		}
		if platform, ok := v["platform"].(string); ok && platform != "" && !strings.ContainsAny(platform, "!<>=*,| ") {
			return platform == "linux"
		}
	}

	return true
}

func pythonTOMLRequirements(project []string, packages map[string]any) []string {
	var requirements []string
	declared := make(map[string]bool)
	for _, dep := range project {
		name := pythonDepName(dep)
		declared[name] = true
		if pythonRequirementApplies(dep) {
			requirements = append(requirements, dep)
		}
	}
	// A Poetry 2 entry can just add a source or extras to a [project]
	// dependency. Don't reintroduce a package excluded by its marker.
	for key, entry := range packages {
		name := pythonDepName(key)
		if name == "python" || declared[name] {
			continue
		}
		alternatives, ok := entry.([]any)
		if !ok {
			alternatives = []any{entry}
		}
		for _, alternative := range alternatives {
			if !pythonTableEntryApplies(alternative) {
				continue
			}
			req := key
			table, _ := alternative.(map[string]any)
			extras, _ := table["extras"].([]any)
			var names []string
			for _, extra := range extras {
				if value, ok := extra.(string); ok {
					names = append(names, value)
				}
			}
			if len(names) > 0 {
				req += "[" + strings.Join(names, ",") + "]"
			}
			requirements = append(requirements, req)
		}
	}

	return requirements
}

func readPythonTOMLRequirements(path string) (requirements []string, legacyPoetry bool, err error) {
	doc, err := readTomlFile(path)
	if err != nil {
		return nil, false, err
	}
	if filepath.Base(path) == "Pipfile" {
		packages, _ := doc["packages"].(map[string]any)
		return pythonTOMLRequirements(nil, packages), false, nil
	}
	project, _ := doc["project"].(map[string]any)
	tool, _ := doc["tool"].(map[string]any)
	poetry, _ := tool["poetry"].(map[string]any)
	packages, _ := poetry["dependencies"].(map[string]any)
	dependencies, _ := project["dependencies"].([]any)
	for _, dependency := range dependencies {
		if dep, ok := dependency.(string); ok {
			requirements = append(requirements, dep)
		}
	}

	return pythonTOMLRequirements(requirements, packages), project == nil && poetry != nil, nil
}
