package scanner

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var pipInclude = regexp.MustCompile(`^(?:-([rc])\s*|--(requirement|constraint)(?:=|\s+))(.+)$`)

// Follow local requirements inside the build context. Constraints affect
// versions but never add packages. Leave URLs and unresolved paths to pip.
func readPythonRequirements(filename string) (deps []string, includes bool, err error) {
	root, err := os.OpenRoot(filepath.Dir(filename))
	if err != nil {
		return nil, false, err
	}
	defer root.Close()

	// Bound work even if includes are cyclic or have many aliases.
	const maxFiles = 128
	first := filepath.Base(filename)
	pending := []string{first}
	seen := map[string]bool{first: true}
	for i := 0; i < len(pending); i++ {
		name := pending[i]
		lines, err := pythonRequirementLines(root, name)
		if err != nil {
			if i == 0 {
				return nil, false, err
			}
			continue
		}
		for _, line := range lines {
			m := pipInclude.FindStringSubmatch(strings.TrimSpace(line))
			if m == nil {
				deps = append(deps, line)
				continue
			}
			includes = true
			if m[1] == "c" || m[2] == "constraint" || len(pending) >= maxFiles {
				continue
			}
			ref := strings.Trim(strings.TrimSpace(m[3]), "'\"")
			if filepath.IsAbs(ref) || strings.Contains(ref, "://") {
				continue
			}
			child := filepath.Join(filepath.Dir(name), ref)
			if !filepath.IsLocal(child) || seen[child] {
				continue
			}
			seen[child] = true
			pending = append(pending, child)
		}
	}

	return deps, includes, nil
}

func pythonRequirementLines(root *os.Root, name string) ([]string, error) {
	info, err := root.Stat(name)
	if err != nil || !info.Mode().IsRegular() {
		return nil, err
	}
	file, err := root.Open(name)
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
