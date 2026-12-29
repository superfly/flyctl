package containerconfig

import (
	"encoding/base64"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mattn/go-shellwords"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/projectfile"
	"github.com/superfly/flyctl/terminal"
	"gopkg.in/yaml.v3"
)

// ComposeService represents a service definition in Docker Compose
type ComposeService struct {
	Image       string              `yaml:"image"`
	Build       any                 `yaml:"build"`
	Environment ComposeEnvironment  `yaml:"environment"`
	Volumes     []ComposeVolume     `yaml:"volumes"`
	Ports       []any               `yaml:"ports"`
	Command     any                 `yaml:"command"`
	Entrypoint  any                 `yaml:"entrypoint"`
	WorkingDir  string              `yaml:"working_dir"`
	User        string              `yaml:"user"`
	Restart     string              `yaml:"restart"`
	Configs     []any               `yaml:"configs"`
	Secrets     []any               `yaml:"secrets"`
	Deploy      map[string]any      `yaml:"deploy"`
	DependsOn   any                 `yaml:"depends_on"`
	Healthcheck *ComposeHealthcheck `yaml:"healthcheck"`
	Extra       map[string]any      `yaml:",inline"`
}

// ComposeEnvironment holds a service's environment, written either as a
// mapping or as a list of KEY=VALUE entries.
type ComposeEnvironment map[string]string

func (e *ComposeEnvironment) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.MappingNode:
		var env map[string]string
		if err := value.Decode(&env); err != nil {
			return err
		}
		*e = env
	case yaml.SequenceNode:
		env := make(ComposeEnvironment, len(value.Content))
		for _, item := range value.Content {
			if item.Kind == yaml.AliasNode {
				item = item.Alias
			}
			if item.Kind != yaml.ScalarNode || item.ShortTag() != "!!str" {
				return fmt.Errorf("line %d: environment entries must be KEY or KEY=VALUE strings", item.Line)
			}
			// A bare KEY is left empty, like KEY: with no value in the mapping form.
			key, val, _ := strings.Cut(item.Value, "=")
			if key == "" {
				return fmt.Errorf("line %d: environment variable name cannot be empty", item.Line)
			}
			env[key] = val
		}
		*e = env
	default:
		return fmt.Errorf("line %d: environment must be a mapping or a list of KEY=VALUE strings", value.Line)
	}

	return nil
}

// ComposeVolume holds a service's volume entry, written either as a
// [HOST:]CONTAINER[:ro|:rw] string or as a mapping.
type ComposeVolume struct {
	Type   string `yaml:"type"`
	Source string `yaml:"source"`
	Target string `yaml:"target"`
	short  string
}

func (v *ComposeVolume) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.MappingNode {
		type mapping ComposeVolume
		if err := value.Decode((*mapping)(v)); err != nil {
			return err
		}
		if v.Type == "" || v.Target == "" {
			return fmt.Errorf("line %d: volume mappings must have a type and a target", value.Line)
		}

		return nil
	}

	if err := value.Decode(&v.short); err != nil {
		return err
	}
	v.Type = "volume"
	v.Source, v.Target, _ = parseVolume(v.short)
	// Compose treats a leading dot as a path even without a separator.
	if strings.HasPrefix(v.Source, ".") || strings.ContainsAny(v.Source, `/\`) {
		v.Type = "bind"
	}

	return nil
}

func (v ComposeVolume) String() string {
	if v.short != "" {
		return v.short
	}

	return v.Source + ":" + v.Target
}

// ComposeDependency represents a service dependency with conditions
type ComposeDependency struct {
	Condition string `yaml:"condition"`
	Required  bool   `yaml:"required"`
	Restart   bool   `yaml:"restart"`
}

// ServiceDependencies represents parsed dependencies for a service
type ServiceDependencies struct {
	Dependencies map[string]ComposeDependency
}

// DependencyCondition constants
const (
	DependencyConditionStarted               = "service_started"
	DependencyConditionHealthy               = "service_healthy"
	DependencyConditionCompletedSuccessfully = "service_completed_successfully"
)

// ComposeHealthcheck represents a health check configuration
type ComposeHealthcheck struct {
	Test        any    `yaml:"test"`
	Interval    string `yaml:"interval"`
	Timeout     string `yaml:"timeout"`
	Retries     int    `yaml:"retries"`
	StartPeriod string `yaml:"start_period"`
	Disable     any    `yaml:"disable"`
}

// ComposeFile represents a Docker Compose file structure
type ComposeFile struct {
	Version  string                    `yaml:"version"`
	Services map[string]ComposeService `yaml:"services"`
	Volumes  map[string]any            `yaml:"volumes"`
	Networks map[string]any            `yaml:"networks"`
	Configs  map[string]any            `yaml:"configs"`
	Secrets  map[string]any            `yaml:"secrets"`
}

// ReadComposeFile reads and parses a Docker Compose YAML file
func ReadComposeFile(root projectfile.Directory, composePath string) (*ComposeFile, error) {
	data, err := root.ReadConfig(composePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read compose file: %w", err)
	}

	var compose ComposeFile
	if err := yaml.Unmarshal(data, &compose); err != nil {
		return nil, fmt.Errorf("failed to parse compose file: %w", err)
	}

	return &compose, nil
}

// parseDependsOn parses both short and long syntax depends_on
func parseDependsOn(dependsOn any) (ServiceDependencies, error) {
	deps := ServiceDependencies{
		Dependencies: make(map[string]ComposeDependency),
	}

	if dependsOn == nil {
		return deps, nil
	}

	switch v := dependsOn.(type) {
	case []any:
		// Short syntax: depends_on: [db, redis]
		for _, dep := range v {
			if serviceName, ok := dep.(string); ok {
				deps.Dependencies[serviceName] = ComposeDependency{
					Condition: DependencyConditionStarted,
					Required:  true,
					Restart:   false,
				}
			}
		}
	case map[string]any:
		// Long syntax: depends_on: { db: { condition: service_healthy } }
		for serviceName, depConfig := range v {
			dependency := ComposeDependency{
				Condition: DependencyConditionStarted,
				Required:  true,
				Restart:   false,
			}

			if config, ok := depConfig.(map[string]any); ok {
				if condition, exists := config["condition"]; exists {
					if condStr, ok := condition.(string); ok {
						dependency.Condition = condStr
					}
				}
				if required, exists := config["required"]; exists {
					if reqBool, ok := required.(bool); ok {
						dependency.Required = reqBool
					}
				}
				if restart, exists := config["restart"]; exists {
					if restartBool, ok := restart.(bool); ok {
						dependency.Restart = restartBool
					}
				}
			}

			deps.Dependencies[serviceName] = dependency
		}
	default:
		return deps, fmt.Errorf("invalid depends_on format")
	}

	return deps, nil
}

// parseCommand parses the string and list forms of command and entrypoint.
// Compose splits a string into arguments, but doesn't run it in a shell.
func parseCommand(command any, entrypoint []string) ([]string, error) {
	switch v := command.(type) {
	case string:
		if shellExpectsScript(entrypoint) {
			return []string{v}, nil
		}
		return splitCommandWords(v, false)
	case []any:
		args := make([]string, 0, len(v))
		for _, arg := range v {
			if str, ok := arg.(string); ok {
				args = append(args, str)
			}
		}

		return args, nil
	default:
		return nil, nil
	}
}

func splitCommandWords(s string, comments bool) ([]string, error) {
	// Without a shell, separators are literal arguments or parts of words.
	parser := shellwords.Parser{ParseComment: comments}
	parser.SetExcludeSeparators(';', '&', '|', '<', '>')

	if !comments && (strings.Contains(s, "\\\n") || strings.Contains(s, "(")) {
		var err error
		s, err = quoteCommandLiterals(s)
		if err != nil {
			return nil, err
		}
	}

	return parser.Parse(s)
}

// In flyctl's Compose arguments, a backslash-newline contributes a newline
// and $(...) is literal up to the first unescaped ')'. Since 1.0.18,
// shellwords joins lines and parses nested groups unless we quote them.
func quoteCommandLiterals(s string) (string, error) {
	var out strings.Builder
	var end, prev, beforePrev byte
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && end != '\'' && i+1 < len(s):
			i++
			c = s[i]
			if c == '\n' && (end == 0 || end == '"') {
				// Spell the newline as \n so shellwords keeps it in the word.
				out.WriteString(s[start:i])
				out.WriteByte('n')
				start = i + 1
			}
		case end == ')' && c == '(':
			return "", fmt.Errorf("invalid command line string")
		case end == ')' && c == ')':
			// Quote just the parentheses and their contents, leaving
			// the dollar as written. Even an unmatched apostrophe is data.
			out.WriteByte('\'')
			out.WriteString(strings.ReplaceAll(s[start:i+1], "'", `'\''`))
			out.WriteByte('\'')
			start = i + 1
			end = 0
		case end != 0 && c == end:
			end = 0
			if c == '\'' || c == '"' {
				continue
			}
		case end == 0 && (c == '\'' || c == '"'):
			end = c
			continue
		case end == 0 && c == '`':
			end = c
		case end == 0 && c == '(' && prev == '$':
			// The dollar can be quoted or escaped, but a backslash
			// that survives unquoting prevents grouping.
			if beforePrev == '\\' {
				return "", fmt.Errorf("invalid command line string")
			}
			out.WriteString(s[start:i])
			start = i
			end = ')'
		}
		beforePrev, prev = prev, c
	}
	if end == ')' {
		return "", fmt.Errorf("invalid command line string")
	}
	if start == 0 {
		return s, nil
	}
	out.WriteString(s[start:])

	return out.String(), nil
}

// env takes options and NAME=value assignments before the command.
func envCommand(args []string) []string {
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		opt, value, inline := strings.Cut(args[0], "=")
		// Short options can carry the split string directly, as in -Ssh.
		if strings.HasPrefix(args[0], "-S") || strings.HasPrefix(args[0], "-iS") {
			_, value, _ = strings.Cut(args[0], "S")
			opt, inline = "-S", value != ""
		}
		args = args[1:]
		if opt == "--" {
			break
		}
		switch opt {
		case "-", "-i", "--ignore-environment":
		case "-u", "--unset", "-C", "--chdir":
			if !inline && len(args) > 0 {
				args = args[1:]
			}
		case "-S", "--split-string":
			if !inline {
				if len(args) == 0 {
					return nil
				}
				value, args = args[0], args[1:]
			}
			// env -S uses \_ to separate words, as in sh\_-c. Normalize
			// it only for detection and pass the original string to env.
			value = strings.ReplaceAll(value, `\_`, " ")
			// Leave variable expansion and other escapes to the container.
			if strings.ContainsAny(value, "$\\") {
				return nil
			}
			words, err := splitCommandWords(value, true)
			if err != nil {
				return nil
			}
			args = append(words, args...)
		default:
			return nil
		}
	}
	for len(args) > 0 && strings.Contains(args[0], "=") {
		args = args[1:]
	}

	return args
}

// Follow only wrappers that launch the next command. In "env echo sh -c",
// the shell name is just an argument to echo.
func unwrapEntrypoint(args []string) []string {
	for len(args) > 0 {
		switch path.Base(args[0]) {
		case "env":
			args = envCommand(args[1:])
		case "busybox":
			args = args[1:]
		default:
			return args
		}
	}

	return nil
}

// A shell's -c takes the entire next argument as its script. Splitting it
// would turn everything after the first word into positional parameters.
func shellExpectsScript(entrypoint []string) bool {
	entrypoint = unwrapEntrypoint(entrypoint)
	if len(entrypoint) < 2 {
		return false
	}
	shell := path.Base(entrypoint[0])
	switch shell {
	case "sh", "ash", "bash", "dash", "ksh", "zsh":
	default:
		return false
	}

	hasCommand := false
	for i := 1; i < len(entrypoint); i++ {
		arg := entrypoint[i]
		switch {
		case arg == "--":
			return hasCommand && i == len(entrypoint)-1
		case !strings.HasPrefix(arg, "-"):
			// The entrypoint already supplies a script or file.
			return false
		case shell == "bash" && (arg == "--rcfile" || arg == "--init-file"):
			i++ // Skip the startup file path.
			continue
		case strings.HasPrefix(arg, "--"):
			continue
		}
		if strings.Contains(arg, "c") {
			hasCommand = true
		}
		// -o and -O take an option name, as in bash -o pipefail -c.
		if strings.HasSuffix(arg, "o") || strings.HasSuffix(arg, "O") {
			i++
		}
	}

	return hasCommand
}

// parseVolume parses a Docker Compose volume string
// Format: [HOST:]CONTAINER[:ro|:rw]
func parseVolume(volume string) (hostPath, containerPath string, readOnly bool) {
	// A Windows drive letter belongs to the host path.
	parts := strings.Split(volume, ":")
	if len(parts) >= 3 && len(parts[0]) == 1 && parts[0] != "." && filepath.VolumeName(volume) != "" {
		parts[1] = parts[0] + ":" + parts[1]
		parts = parts[1:]
	}

	switch len(parts) {
	case 1:
		// Just container path (anonymous volume)
		return "", parts[0], false
	case 2:
		// Could be HOST:CONTAINER or CONTAINER:ro
		if parts[1] == "ro" || parts[1] == "rw" {
			return "", parts[0], parts[1] == "ro"
		}

		return parts[0], parts[1], false
	case 3:
		// HOST:CONTAINER:ro/rw
		return parts[0], parts[1], parts[2] == "ro"
	default:
		// Invalid format, return container path from first part
		return "", parts[0], false
	}
}

// convertHealthcheck converts a compose healthcheck to Fly healthcheck
func convertHealthcheck(composeHC *ComposeHealthcheck) *fly.ContainerHealthcheck {
	if composeHC == nil || healthcheckDisabled(composeHC.Disable) {
		return nil
	}

	hc := &fly.ContainerHealthcheck{}

	// Parse test command. Exec health checks run their command without a
	// shell, so the shell forms have to start one, as Docker does.
	var cmd []string
	switch test := composeHC.Test.(type) {
	case string:
		// A plain string is the same as ["CMD-SHELL", test]
		if test != "" {
			cmd = []string{"/bin/sh", "-c", test}
		}
	case []any:
		// ["CMD", "wget", "--spider", "localhost:80"]
		// ["CMD-SHELL", "pg_isready || exit 1"]
		// ["NONE"] disables the health check
		shell := false
		for i, t := range test {
			if str, ok := t.(string); ok {
				if i == 0 {
					switch str {
					case "NONE":
						return nil
					case "CMD":
						continue
					case "CMD-SHELL":
						shell = true
						continue
					}
				}
				cmd = append(cmd, str)
			}
		}
		if shell && len(cmd) > 0 {
			cmd = append([]string{"/bin/sh", "-c"}, cmd...)
		}
	}

	// Set up exec healthcheck
	if len(cmd) > 0 {
		hc.ContainerHealthcheckType = fly.ContainerHealthcheckType{
			Exec: &fly.ExecHealthcheck{
				Command: cmd,
			},
		}
	}

	hc.Interval = parseHealthcheckDuration("interval", composeHC.Interval)
	hc.Timeout = parseHealthcheckDuration("timeout", composeHC.Timeout)
	hc.GracePeriod = parseHealthcheckDuration("start_period", composeHC.StartPeriod)
	if composeHC.Retries > 0 {
		hc.FailureThreshold = int32(composeHC.Retries)
	}

	return hc
}

// healthcheckDisabled reports whether disable turns the health check off.
// Compose also takes it as a string, including the YAML 1.1 yes, on and y.
func healthcheckDisabled(disable any) bool {
	switch v := disable.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		switch strings.ToLower(v) {
		case "true", "y", "yes", "on":
			return true
		case "false", "n", "no", "off":
			return false
		}
	}
	terminal.Warnf("Ignoring Compose healthcheck disable \"%v\". Use true or false.", disable)

	return false
}

// parseHealthcheckDuration converts a Compose duration such as "1m30s" to
// the whole seconds Fly health checks use. A fraction of a second rounds up,
// since 0 leaves the setting to Fly, as an empty or invalid value does.
func parseHealthcheckDuration(field, value string) int64 {
	if value == "" {
		return 0
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 {
		terminal.Warnf("Ignoring Compose healthcheck %s %q. Use a duration such as 30s or 1m30s.", field, value)
		return 0
	}
	seconds := int64(d / time.Second)
	if d%time.Second != 0 {
		seconds++
	}

	return seconds
}

// parseRestartPolicy converts a Compose service restart policy to the
// corresponding Fly container restart policy.
func parseRestartPolicy(policy string) (*fly.MachineRestart, error) {
	if policy == "" {
		return nil, nil
	}

	parts := strings.Split(policy, ":")
	if len(parts) > 2 {
		return nil, fmt.Errorf("invalid restart policy %q", policy)
	}

	restart := &fly.MachineRestart{}
	switch parts[0] {
	case "no":
		if len(parts) != 1 {
			return nil, fmt.Errorf("invalid restart policy %q", policy)
		}
		restart.Policy = fly.MachineRestartPolicyNo
	case "always":
		if len(parts) != 1 {
			return nil, fmt.Errorf("invalid restart policy %q", policy)
		}
		restart.Policy = fly.MachineRestartPolicyAlways
	case "on-failure":
		restart.Policy = fly.MachineRestartPolicyOnFailure
		if len(parts) == 2 {
			maxRetries, err := strconv.Atoi(parts[1])
			if err != nil || maxRetries < 1 {
				return nil, fmt.Errorf("invalid restart policy %q: max retries must be a positive integer", policy)
			}
			restart.MaxRetries = maxRetries
		}
	case "unless-stopped":
		return nil, fmt.Errorf("restart policy %q is not supported by Fly Machines", policy)
	default:
		return nil, fmt.Errorf("invalid restart policy %q", policy)
	}

	return restart, nil
}

// composeToMachineConfig converts a Docker Compose file to Fly machine configuration
// Always uses containers for compose files, regardless of service count
func composeToMachineConfig(mConfig *fly.MachineConfig, compose *ComposeFile, root projectfile.Directory, base string) error {
	if len(compose.Services) == 0 {
		return fmt.Errorf("no services defined in compose file")
	}

	// Initialize empty slices/maps if they don't exist
	if mConfig.Containers == nil {
		mConfig.Containers = []*fly.ContainerConfig{}
	}
	if mConfig.Restart == nil {
		mConfig.Restart = &fly.MachineRestart{}
	}

	// Parse dependencies and health checks for all services
	serviceDependencies := make(map[string]ServiceDependencies)
	healthchecks := make(map[string]*fly.ContainerHealthcheck)
	for serviceName, service := range compose.Services {
		deps, err := parseDependsOn(service.DependsOn)
		if err != nil {
			return fmt.Errorf("failed to parse dependencies for service '%s': %w", serviceName, err)
		}
		serviceDependencies[serviceName] = deps
		healthchecks[serviceName] = convertHealthcheck(service.Healthcheck)
	}

	// Create containers for all services
	containers := make([]*fly.ContainerConfig, 0, len(compose.Services))

	// Check that only one service specifies build
	buildServiceCount := 0
	for _, service := range compose.Services {
		if service.Build != nil {
			buildServiceCount++
		}
	}
	if buildServiceCount > 1 {
		return fmt.Errorf("only one service can specify build, found %d services with build", buildServiceCount)
	}

	// Process all services as containers
	for serviceName, service := range compose.Services {
		restart, err := parseRestartPolicy(service.Restart)
		if err != nil {
			return fmt.Errorf("failed to parse restart policy for service '%s': %w", serviceName, err)
		}

		container := &fly.ContainerConfig{
			Name:    serviceName,
			Restart: restart,
		}

		// Set image
		if service.Build != nil {
			// Service with build section uses "." as image
			container.Image = "."
		} else if service.Image != "" {
			container.Image = service.Image
		} else {
			// Services without build must specify image
			return fmt.Errorf("service '%s' must specify either 'image' or 'build'", serviceName)
		}

		// Handle environment variables
		if len(service.Environment) > 0 {
			container.ExtraEnv = make(map[string]string)
			maps.Copy(container.ExtraEnv, service.Environment)
		}

		// Handle compose-specific entrypoint/command if specified
		container.EntrypointOverride, err = parseCommand(service.Entrypoint, nil)
		if err != nil {
			return fmt.Errorf("failed to parse entrypoint for service '%s': %w", serviceName, err)
		}
		container.CmdOverride, err = parseCommand(service.Command, container.EntrypointOverride)
		if err != nil {
			return fmt.Errorf("failed to parse command for service '%s': %w", serviceName, err)
		}

		// If no entrypoint/command specified in compose, let container use image defaults

		// Handle user
		if service.User != "" {
			container.UserOverride = service.User
		}

		// Start with empty files list
		files := []*fly.File{}

		// Handle volume mounts
		for _, vol := range service.Volumes {
			switch vol.Type {
			case "bind":
			case "volume":
				if _, declared := compose.Volumes[vol.Source]; vol.Source != "" && !declared {
					hint := "./" + vol.Source
					if vol.short == "" {
						hint = "type: bind"
					}
					terminal.Warnf("Skipping named volume %q. To include a local file, use %s.", vol.Source, hint)
				}

				continue
			case "tmpfs":
				// Nothing to copy, like an anonymous volume.
				continue
			default:
				terminal.Warnf("Skipping Compose mount %q: type %q is not supported.", vol, vol.Type)
				continue
			}
			content, err := root.Read(base, vol.Source)
			if err != nil {
				terminal.Warnf("Skipping Compose mount %q: %v. To include a file, use a readable path inside the project.", vol, err)

				continue
			}
			files = append(files, &fly.File{
				GuestPath: vol.Target,
				RawValue:  new(base64.StdEncoding.EncodeToString(content)),
			})
		}

		container.Files = files

		// Handle health checks
		if healthcheck := healthchecks[serviceName]; healthcheck != nil {
			container.Healthchecks = []fly.ContainerHealthcheck{*healthcheck}
		}

		// Handle dependencies
		if deps, exists := serviceDependencies[serviceName]; exists && len(deps.Dependencies) > 0 {
			var containerDeps []fly.ContainerDependency
			for depName, dep := range deps.Dependencies {
				var condition fly.ContainerDependencyCondition
				switch dep.Condition {
				case DependencyConditionStarted:
					condition = fly.Started
				case DependencyConditionHealthy:
					condition = fly.Healthy
					// An omitted check may come from the image. Only an explicit disable conflicts.
					if compose.Services[depName].Healthcheck != nil && healthchecks[depName] == nil {
						if dep.Required {
							return fmt.Errorf("service %q requires %q to be healthy (service_healthy), but its health check is disabled", serviceName, depName)
						}
						terminal.Warnf("Service %q only waits for %q to start, because its health check is disabled.", serviceName, depName)
						condition = fly.Started
					}
				case DependencyConditionCompletedSuccessfully:
					condition = fly.ExitedSuccessfully
				default:
					condition = fly.Started // default fallback
				}

				containerDeps = append(containerDeps, fly.ContainerDependency{
					Name:      depName,
					Condition: condition,
				})
			}
			container.DependsOn = containerDeps
		}

		containers = append(containers, container)
	}

	mConfig.Containers = containers

	// Clear services - containers handle their own networking
	mConfig.Services = nil

	// Clear the main image - containers have their own images
	mConfig.Image = ""

	return nil
}

// ParseComposeFileWithPath parses a Docker Compose file and converts it to machine config
func ParseComposeFileWithPath(mConfig *fly.MachineConfig, composePath string) error {
	return parseProjectCompose(mConfig, projectfile.At(filepath.Dir(composePath)), filepath.Base(composePath))
}

func parseProjectCompose(mConfig *fly.MachineConfig, root projectfile.Directory, composePath string) error {
	compose, err := ReadComposeFile(root, composePath)
	if err != nil {
		return err
	}

	// Preserve symlinks followed by .. so the YAML and its mounts use
	// the same directory. The project reader resolves absolute paths too.
	base, _ := filepath.Split(composePath)

	return composeToMachineConfig(mConfig, compose, root, base)
}
