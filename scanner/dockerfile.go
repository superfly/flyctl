package scanner

import (
	"bytes"
	"cmp"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/moby/buildkit/frontend/dockerfile/parser"
)

const defaultPort = 8080

// Keep generated volume names short.
const maxVolumeNameLength = 30

var (
	portRegex   = regexp.MustCompile(`(?m)^EXPOSE\s+(\d+)`)
	volumeRegex = regexp.MustCompile(`(?m)^VOLUME\s+(\[\s*")?(\/[\w\/]*?(\w+))("\s*\])?\s*$`)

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

	stage := scanDockerfileStage(dockerfile, config)
	s.Port = cmp.Or(stage.port, config.ExistingPort, stage.fallbackPort, defaultPort)
	s.Volumes = stage.mounts()

	return s, nil
}

// Keep the forms launch already recognized ahead of the new fallbacks.
// In particular, JavaScript checks the app source between the two.
type dockerfileStage struct {
	port, fallbackPort       int
	volumes, fallbackVolumes []Volume
}

func (s dockerfileStage) mounts() []Volume {
	if len(s.volumes) > 0 {
		return s.volumes
	}

	return s.fallbackVolumes
}

func (s *dockerfileStage) matchOriginal(data []byte) {
	if s.port == 0 {
		if m := portRegex.FindSubmatch(data); m != nil {
			if port, err := strconv.Atoi(string(m[1])); err == nil {
				s.port = port
			}
		}
	}
	if s.volumes == nil {
		if m := volumeRegex.FindSubmatch(data); m != nil {
			s.volumes = []Volume{{Source: string(m[3]), Destination: string(m[2])}}
		}
	}
}

// A FROM inherits the settings of a named stage. COPY --from does not.
func scanDockerfileStage(data []byte, config *ScannerConfig) dockerfileStage {
	var stage dockerfileStage
	result, err := parser.Parse(bytes.NewReader(data))
	if err != nil {
		// Keep the old best-effort scan when no particular stage was requested.
		if config.BuildTarget == "" {
			stage.matchOriginal(data)
		}

		return stage
	}

	lines := bytes.Split(data, []byte("\n"))
	stages := make(map[string]dockerfileStage)
	var name string
	for _, node := range result.AST.Children {
		arg := node.Next
		if arg == nil {
			continue
		}
		instruction := strings.ToLower(node.Value)
		switch instruction {
		case "from":
			if name != "" {
				stages[name] = stage
			}
			stage = stages[strings.ToLower(arg.Value)]
			name = ""
			if as := arg.Next; as != nil && strings.EqualFold(as.Value, "as") && as.Next != nil {
				name = strings.ToLower(as.Next.Value)
			}
		case "expose", "volume":
			// BuildKit strips leading whitespace and joins continuations.
			stage.matchOriginal(lines[node.StartLine-1])
			if config.CopiedConfig {
				continue
			}
			if instruction == "expose" && stage.port == 0 && stage.fallbackPort == 0 {
				stage.fallbackPort = exposedPort(arg)
			}
			if instruction == "volume" && stage.volumes == nil && stage.fallbackVolumes == nil {
				stage.fallbackVolumes = dockerfileVolume(arg)
			}
		}
	}

	if config.BuildTarget != "" && !strings.EqualFold(config.BuildTarget, name) {
		return stages[strings.ToLower(config.BuildTarget)]
	}

	return stage
}

func exposedPort(arg *parser.Node) int {
	for ; arg != nil; arg = arg.Next {
		if m := exposeArgRegex.FindStringSubmatch(arg.Value); m != nil {
			if port, err := strconv.Atoi(m[1]); err == nil && port > 0 && port <= 65535 {
				return port
			}
		}
	}

	return 0
}

// Only infer a mount from a single literal absolute path.
func dockerfileVolume(arg *parser.Node) []Volume {
	if arg.Next != nil || !volumeArgRegex.MatchString(arg.Value) {
		return nil
	}
	destination := path.Clean(arg.Value)
	name := strings.NewReplacer("-", "_", ".", "_").Replace(strings.ToLower(path.Base(destination)))
	name = strings.Trim(name, "_/")
	if name == "" {
		return nil
	}

	return []Volume{{
		Source:      name[:min(len(name), maxVolumeNameLength)],
		Destination: destination,
	}}
}
