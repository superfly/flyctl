package scanner

import (
	"bytes"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/moby/buildkit/frontend/dockerfile/parser"
)

const defaultPort = 8080

// Keep generated volume names short.
const maxVolumeNameLength = 30

var (
	portRegex = regexp.MustCompile(`(?m)^EXPOSE\s+(?P<port>\d+)`)

	// These match a single argument from the parser.
	exposeArgRegex = regexp.MustCompile(`(?i)^(\d+)(-\d+)?(/tcp)?$`)
	volumeArgRegex = regexp.MustCompile(`^/[\w./-]+$`)
)

func configureDockerfile(sourceDir string, config *ScannerConfig) (*SourceInfo, error) {
	sourceInfo, err := ScanDockerfile(filepath.Join(sourceDir, "Dockerfile"), config)
	if sourceInfo != nil || err != nil {
		return sourceInfo, err
	}

	return ScanDockerfile(filepath.Join(sourceDir, "Containerfile"), config)
}

func ScanDockerfile(dockerfilePath string, config *ScannerConfig) (*SourceInfo, error) {
	if !absFileExists(dockerfilePath) {
		return nil, nil
	}

	var portFromDockerfile int

	s := &SourceInfo{
		DockerfilePath: dockerfilePath,
		Family:         "Dockerfile",
		Port:           config.ExistingPort,
	}

	dockerfile, err := os.ReadFile(s.DockerfilePath)
	if err != nil {
		// just maintaining existing behaviour from old code.
		return s, nil
	}

	m := portRegex.FindStringSubmatch(string(dockerfile))

	for i, name := range portRegex.SubexpNames() {
		if len(m) > 0 && name == "port" {
			portFromDockerfile, err = strconv.Atoi(m[i])
			if err != nil {
				continue
			}
		}
	}

	if portFromDockerfile != 0 {
		s.Port = portFromDockerfile
	}

	// The regexes here miss some valid instructions. Only look for those when
	// there's nothing else to go by, so a copied fly.toml keeps its settings.
	if s.Port == 0 && !config.CopiedConfig {
		s.Port = parseDockerfilePort(dockerfile)
	}

	if s.Port == 0 {
		s.Port = defaultPort
	}

	// extract volume - handle both plain string and JSON format, but only allow one path
	re := regexp.MustCompile(`(?m)^VOLUME\s+(\[\s*")?(\/[\w\/]*?(\w+))("\s*\])?\s*$`)
	m = re.FindStringSubmatch(string(dockerfile))

	if len(m) > 0 {
		s.Volumes = []Volume{
			{
				Source:      m[3], // last part of path
				Destination: m[2], // full path
			},
		}
	} else if !config.CopiedConfig {
		s.Volumes = parseDockerfileVolumes(dockerfile)
	}

	return s, nil
}

// parseDockerfilePort returns the first TCP port the final image exposes, or 0.
func parseDockerfilePort(dockerfile []byte) int {
	for _, args := range parseDockerfileInstructions(dockerfile, "EXPOSE") {
		for _, arg := range args {
			if m := exposeArgRegex.FindStringSubmatch(arg); m != nil {
				if port, err := strconv.Atoi(m[1]); err == nil && port != 0 {
					return port
				}
			}
		}
	}

	return 0
}

// parseDockerfileVolumes returns the final image's first volume. Like the
// regex in ScanDockerfile, it skips instructions with more than one path.
func parseDockerfileVolumes(dockerfile []byte) []Volume {
	for _, args := range parseDockerfileInstructions(dockerfile, "VOLUME") {
		if len(args) != 1 || !volumeArgRegex.MatchString(args[0]) {
			continue
		}

		destination := path.Clean(args[0])
		name := strings.NewReplacer("-", "_", ".", "_").Replace(strings.ToLower(path.Base(destination)))
		name = strings.Trim(name, "_/")
		if name == "" {
			continue
		}

		return []Volume{{
			Source:      name[:min(len(name), maxVolumeNameLength)],
			Destination: destination,
		}}
	}

	return nil
}

// parseDockerfileInstructions returns the arguments of each instruction with
// the given name in the last stage and the stages it's built from.
func parseDockerfileInstructions(dockerfile []byte, name string) [][]string {
	result, err := parser.Parse(bytes.NewReader(dockerfile))
	if err != nil {
		return nil
	}

	stages := map[string][][]string{}
	var stage string
	var instructions [][]string
	for _, node := range result.AST.Children {
		var args []string
		for arg := node.Next; arg != nil; arg = arg.Next {
			args = append(args, arg.Value)
		}

		switch {
		case len(args) == 0:
		case strings.EqualFold(node.Value, "FROM"):
			stages[stage] = instructions
			instructions = slices.Clip(stages[strings.ToLower(args[0])])
			stage = ""
			if len(args) == 3 { // FROM image AS stage
				stage = strings.ToLower(args[2])
			}
		case strings.EqualFold(node.Value, name):
			instructions = append(instructions, args)
		}
	}

	return instructions
}
