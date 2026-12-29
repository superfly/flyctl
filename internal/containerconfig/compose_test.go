package containerconfig

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/projectfile"
	"github.com/superfly/flyctl/terminal"
	"gopkg.in/yaml.v3"
)

func TestParseComposeFileWithPath(t *testing.T) {
	// Create a temporary compose file for testing
	tmpDir := t.TempDir()
	composePath := filepath.Join(tmpDir, "compose.yml")

	composeContent := `version: "3"
services:
  web:
    image: nginx:latest
    ports:
      - "80:80"
    environment:
      ENV_VAR: value
    restart: always
`
	if err := os.WriteFile(composePath, []byte(composeContent), 0644); err != nil {
		t.Fatalf("Failed to write test compose file: %v", err)
	}

	// Parse the compose file
	mConfig := &fly.MachineConfig{}
	err := ParseComposeFileWithPath(mConfig, composePath)
	if err != nil {
		t.Fatalf("Failed to parse compose file: %v", err)
	}

	// Verify the parsed configuration - now always uses containers
	// Main image should be empty when using containers
	if mConfig.Image != "" {
		t.Errorf("Expected main image to be empty, got '%s'", mConfig.Image)
	}

	// Should have one container
	if len(mConfig.Containers) != 1 {
		t.Errorf("Expected 1 container, got %d", len(mConfig.Containers))
	}

	// Check the container details
	container := mConfig.Containers[0]
	if container.Name != "web" {
		t.Errorf("Expected container name 'web', got '%s'", container.Name)
	}

	if container.Image != "nginx:latest" {
		t.Errorf("Expected container image 'nginx:latest', got '%s'", container.Image)
	}

	if container.ExtraEnv["ENV_VAR"] != "value" {
		t.Errorf("Expected ENV_VAR='value', got '%s'", container.ExtraEnv["ENV_VAR"])
	}

	if container.Restart == nil {
		t.Fatal("Expected container restart policy")
	}
	if container.Restart.Policy != fly.MachineRestartPolicyAlways {
		t.Errorf("Expected restart policy 'always', got '%s'", container.Restart.Policy)
	}
}

func TestComposeEnvironmentForms(t *testing.T) {
	want := map[string]string{
		"RACK_ENV": "development",
		"SHOW":     "true",
		"PORT":     "8080",
		"URL":      "postgres://a?b=c",
		"EMPTY":    "",
		"UNSET":    "",
	}
	for name, env := range map[string]string{
		"list": `
      - RACK_ENV=development
      - &show SHOW=true
      - PORT=8080
      - URL=postgres://a?b=c
      - EMPTY=
      - UNSET
      - *show`,
		"map": `
      RACK_ENV: development
      SHOW: true
      PORT: 8080
      URL: postgres://a?b=c
      EMPTY: ""
      UNSET:`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "compose.yml")
			data := "services:\n  web:\n    image: nginx\n    environment:" + env + "\n"
			require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
			var m fly.MachineConfig
			require.NoError(t, ParseComposeFileWithPath(&m, path))
			require.Len(t, m.Containers, 1)
			require.Equal(t, want, m.Containers[0].ExtraEnv)
		})
	}

	for _, env := range []string{
		" FOO=bar", "\n      - {FOO: bar}", "\n      -",
		" [true]", " [42]", ` [""]`, " [=bad]",
	} {
		path := filepath.Join(t.TempDir(), "compose.yml")
		data := "services:\n  web:\n    image: nginx\n    environment:" + env + "\n"
		require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
		var m fly.MachineConfig
		require.ErrorContains(t, ParseComposeFileWithPath(&m, path), "environment", "input %q", env)
	}
}

func TestComposeCommandForms(t *testing.T) {
	for _, tt := range []struct {
		name, yaml          string
		entrypoint, command []string
		wantErr             string
	}{
		{name: "string command", yaml: `command: redis-server  --appendonly yes`, command: []string{"redis-server", "--appendonly", "yes"}},
		{name: "folded command", yaml: "command: >\n      echo a\n      b\n", command: []string{"echo", "a", "b"}},
		{name: "escaped newlines", yaml: `command: |-
  worker --label=first\
  second \
   --flag`, command: []string{"worker", "--label=first\nsecond", "\n", "--flag"}},
		{name: "literal backslashes", yaml: `entrypoint: |-
  worker 'first\
  second' end\\
  next`, entrypoint: []string{"worker", "first\\\nsecond", "end\\", "next"}},
		{name: "quoted entrypoint", yaml: `entrypoint: sh -c "a && b"`, entrypoint: []string{"sh", "-c", "a && b"}},
		{name: "lists", yaml: `{entrypoint: ["sh", "-c"], command: ["echo 'a b'", ""]}`, entrypoint: []string{"sh", "-c"}, command: []string{"echo 'a b'", ""}},
		{name: "escaped dollar in command", yaml: `command: 'echo \$(date) $HOME'`, command: []string{"echo", "$(date)", "$HOME"}},
		{name: "escaped dollar in entrypoint", yaml: `entrypoint: 'echo \$(echo hi)'`, entrypoint: []string{"echo", "$(echo hi)"}},
		{name: "quoted dollars", yaml: `command: >-
  echo "pre$"(date) "\$"(date) '$'(date) "$"(date) "\$(date)" '\$(date)' \$(date)`, command: []string{"echo", "pre$(date)", "$(date)", "$(date)", "$(date)", "$(date)", `\$(date)`, "$(date)"}},
		{name: "literal command list", yaml: `command: [echo, '\$(date)', '$(date)', '$COMPOSE_CHECK']`, command: []string{"echo", `\$(date)`, "$(date)", "$COMPOSE_CHECK"}},
		{name: "literal entrypoint list", yaml: `entrypoint: [echo, '\$(date)', '$(date)', '$COMPOSE_CHECK']`, entrypoint: []string{"echo", `\$(date)`, "$(date)", "$COMPOSE_CHECK"}},
		{name: "dollars in shell script", yaml: `{entrypoint: [sh, -c], command: 'echo \$(date) && echo "$COMPOSE_CHECK" | cat'}`,
			entrypoint: []string{"sh", "-c"}, command: []string{`echo \$(date) && echo "$COMPOSE_CHECK" | cat`}},
		{name: "dollars in env script", yaml: `{entrypoint: [env, -S, "sh -c"], command: 'echo \$(date) && echo "$COMPOSE_CHECK" | cat'}`,
			entrypoint: []string{"env", "-S", "sh -c"}, command: []string{`echo \$(date) && echo "$COMPOSE_CHECK" | cat`}},
		{name: "dollars after env comment", yaml: `{entrypoint: [env, -S, "sh -c # script"], command: 'echo \$(date) && echo "$COMPOSE_CHECK" | cat'}`,
			entrypoint: []string{"env", "-S", "sh -c # script"}, command: []string{`echo \$(date) && echo "$COMPOSE_CHECK" | cat`}},
		{name: "hash in command", yaml: `command: 'server --color #ff8800 --port 8080'`, command: []string{"server", "--color", "#ff8800", "--port", "8080"}},
		{name: "hash in entrypoint", yaml: `entrypoint: 'server --color #ff8800 --port 8080'`, entrypoint: []string{"server", "--color", "#ff8800", "--port", "8080"}},
		{name: "literal separators in command", yaml: `command: 'tool a&b | cat'`, command: []string{"tool", "a&b", "|", "cat"}},
		{name: "literal separators in entrypoint", yaml: `entrypoint: 'tool a;b <in 2>out'`, entrypoint: []string{"tool", "a;b", "<in", "2>out"}},
		{name: "shell script", yaml: `{entrypoint: ["/bin/sh", "-c"], command: 'echo ready && echo serving'}`, entrypoint: []string{"/bin/sh", "-c"}, command: []string{"echo ready && echo serving"}},
		{name: "env shell", yaml: `{entrypoint: ["/usr/bin/env", "sh", "-c"], command: 'echo ready && echo serving'}`, entrypoint: []string{"/usr/bin/env", "sh", "-c"}, command: []string{"echo ready && echo serving"}},
		{name: "env split string", yaml: `{entrypoint: ["env", "-S", "sh -c"], command: 'echo ready && echo serving'}`, entrypoint: []string{"env", "-S", "sh -c"}, command: []string{"echo ready && echo serving"}},
		{name: "env escaped separator", yaml: `{entrypoint: ["env", "-S", 'sh\_-c'], command: 'echo ready'}`, entrypoint: []string{"env", "-S", `sh\_-c`}, command: []string{"echo ready"}},
		{name: "env escaped separator with script", yaml: `{entrypoint: ["env", "-S", 'sh\_-c\_echo'], command: 'one two'}`, entrypoint: []string{"env", "-S", `sh\_-c\_echo`}, command: []string{"one", "two"}},
		{name: "env attached split string", yaml: `{entrypoint: ["env", "-iSsh -c # start"], command: 'echo ready'}`, entrypoint: []string{"env", "-iSsh -c # start"}, command: []string{"echo ready"}},
		{name: "env split string with trailing flags", yaml: `{entrypoint: 'env --split-string=bash -ec', command: 'echo ready'}`, entrypoint: []string{"env", "--split-string=bash", "-ec"}, command: []string{"echo ready"}},
		{name: "env split string with script", yaml: `{entrypoint: ["env", "-S", "sh -c", "echo ok"], command: 'one two'}`, entrypoint: []string{"env", "-S", "sh -c", "echo ok"}, command: []string{"one", "two"}},
		{name: "busybox shell", yaml: `{entrypoint: ["busybox", "sh", "-c"], command: 'echo ready && echo serving'}`, entrypoint: []string{"busybox", "sh", "-c"}, command: []string{"echo ready && echo serving"}},
		{name: "env with options and assignment", yaml: `{entrypoint: 'env -i -u HOME MODE=test /bin/busybox ash -ec', command: 'echo ready'}`, entrypoint: []string{"env", "-i", "-u", "HOME", "MODE=test", "/bin/busybox", "ash", "-ec"}, command: []string{"echo ready"}},
		{name: "env inline option", yaml: `{entrypoint: 'env --chdir=/app -- sh -c', command: 'echo ready'}`, entrypoint: []string{"env", "--chdir=/app", "--", "sh", "-c"}, command: []string{"echo ready"}},
		{name: "shell name as argument", yaml: `{entrypoint: 'env echo sh -c', command: 'one two'}`, entrypoint: []string{"env", "echo", "sh", "-c"}, command: []string{"one", "two"}},
		{name: "shell flags", yaml: `{entrypoint: 'bash -lc', command: 'echo "$HOME" | cat'}`, entrypoint: []string{"bash", "-lc"}, command: []string{`echo "$HOME" | cat`}},
		{name: "shell option value", yaml: `{entrypoint: ["bash", "-o", "pipefail", "-c"], command: "echo a | cat"}`, entrypoint: []string{"bash", "-o", "pipefail", "-c"}, command: []string{"echo a | cat"}},
		{name: "bash rcfile", yaml: `{entrypoint: ["bash", "--rcfile", "/dev/null", "-c"], command: "echo ready"}`, entrypoint: []string{"bash", "--rcfile", "/dev/null", "-c"}, command: []string{"echo ready"}},
		{name: "bash init file", yaml: `{entrypoint: '/bin/bash --init-file /dev/null -c', command: "echo ready"}`, entrypoint: []string{"/bin/bash", "--init-file", "/dev/null", "-c"}, command: []string{"echo ready"}},
		{name: "end of shell options", yaml: `{entrypoint: ["sh", "-c", "--"], command: "echo ready"}`, entrypoint: []string{"sh", "-c", "--"}, command: []string{"echo ready"}},
		{name: "shell without command flag", yaml: `{entrypoint: ["bash", "--norc"], command: "run.sh --help"}`, entrypoint: []string{"bash", "--norc"}, command: []string{"run.sh", "--help"}},
		{name: "script already supplied", yaml: `{entrypoint: ["sh", "-c", "echo ok"], command: 'one two'}`, entrypoint: []string{"sh", "-c", "echo ok"}, command: []string{"one", "two"}},
		{name: "non-shell flag", yaml: `{entrypoint: ["server", "-c"], command: 'config.yml --verbose'}`, entrypoint: []string{"server", "-c"}, command: []string{"config.yml", "--verbose"}},
		{name: "empty", yaml: `{entrypoint: "", command: []}`, entrypoint: []string{}, command: []string{}},
		{name: "unbalanced command", yaml: `command: echo "a`, wantErr: "failed to parse command for service 'web'"},
		{name: "unbalanced entrypoint", yaml: `entrypoint: echo 'a`, wantErr: "failed to parse entrypoint for service 'web'"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var service ComposeService
			require.NoError(t, yaml.Unmarshal([]byte(tt.yaml), &service))
			service.Image = "redis"
			var m fly.MachineConfig
			err := composeToMachineConfig(&m, &ComposeFile{Services: map[string]ComposeService{"web": service}}, projectfile.Directory{}, "")
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, m.Containers, 1)
			require.Equal(t, tt.entrypoint, m.Containers[0].EntrypointOverride)
			require.Equal(t, tt.command, m.Containers[0].CmdOverride)
		})
	}
}

func TestComposeDollarArguments(t *testing.T) {
	t.Setenv("COMPOSE_CHECK", "from-host")
	for _, tt := range []struct {
		name, input string
		want        []string // nil for a parse error
	}{
		{"escaped dollar", `echo \$(date)`, []string{"echo", "$(date)"}},
		{"spaces inside group", `echo \$(echo hi) end`, []string{"echo", "$(echo hi)", "end"}},
		{"quoted prefix", `echo "pre$"(date)`, []string{"echo", "pre$(date)"}},
		{"escaped dollar in quotes", `echo "\$"(date)`, []string{"echo", "$(date)"}},
		{"single quotes preserve backslash", `echo '\$(date)' \$(date)`, []string{"echo", `\$(date)`, "$(date)"}},
		{"double quotes consume backslash", `echo "\$(date)" \$(date)`, []string{"echo", "$(date)", "$(date)"}},
		{"quoted literal backslash", `echo "\\$(date)" \$(date)`, []string{"echo", `\$(date)`, "$(date)"}},
		{"backslash in previous word", `echo \\ \$(date)`, []string{"echo", `\`, "$(date)"}},
		{"dollar followed by empty quotes", `echo $''(date)`, []string{"echo", "$(date)"}},
		{"nested quotes", `echo "quoted 'a b' $(date)" \$(date)`, []string{"echo", "quoted 'a b' $(date)", "$(date)"}},
		{"mixed groups", `echo $(date) \$(printf "%s" 'a b')`, []string{"echo", "$(date)", `$(printf "%s" 'a b')`}},
		{"quotes inside group", `echo \$(echo 'hi') \$(date)`, []string{"echo", "$(echo 'hi')", "$(date)"}},
		{"apostrophe inside group", `echo $(don't stop)`, []string{"echo", "$(don't stop)"}},
		{"quoted nested group", `echo "$(outer $(inner))" \$(date)`, []string{"echo", "$(outer $(inner))", "$(date)"}},
		{"escaped closing parenthesis", `echo \$(a\)b) \$(date)`, []string{"echo", `$(a\)b)`, "$(date)"}},
		{"adjacent groups", `echo \$(date)\$(uname)`, []string{"echo", "$(date)$(uname)"}},
		{"empty argument", `echo ''\$(date) ''`, []string{"echo", "$(date)", ""}},
		{"backticks", "echo \\$(date) `echo a b`", []string{"echo", "$(date)", "`echo a b`"}},
		{"literal variables and separators", `echo $COMPOSE_CHECK "\$COMPOSE_CHECK" \$(date) #ff8800 a;b 2>out`,
			[]string{"echo", "$COMPOSE_CHECK", "$COMPOSE_CHECK", "$(date)", "#ff8800", "a;b", "2>out"}},
		{"escaped newline", "echo a\\\nb \\$(date)", []string{"echo", "a\nb", "$(date)"}},
		{"escaped newline in quotes", "echo \"a\\\nb\" \\$(date)", []string{"echo", "a\nb", "$(date)"}},
		{"escaped newline in group", "echo \\$(echo a\\\nb)", []string{"echo", "$(echo a\\\nb)"}},
		{"escaped newline in backticks", "echo `a\\\nb`", []string{"echo", "`a\\\nb`"}},

		// A literal backslash before the dollar makes the unquoted '(' invalid.
		{"double backslash", `echo \\$(date)`, nil},
		{"triple backslash", `echo \\\$(date)`, nil},
		{"quoted backslash", `echo '\'$(date)`, nil},
		{"quoted backslash and dollar", `echo '\$'(date)`, nil},
		{"quoted backslash before another group", `echo '\$'(date) \$(date)`, nil},

		{"nested group", `echo $(outer $(inner))`, nil},
		{"escaped nested group", `echo \$(outer $(inner))`, nil},
		{"quoted closing parenthesis in group", `echo \$(echo ")")`, nil},
		{"bare parentheses", `echo \$(date) (bad)`, nil},
		{"unclosed group", `echo \$(date`, nil},
		{"unclosed quote", `echo \$(date) "`, nil},
		{"extra closing parenthesis", `echo \$(date) )`, nil},
		{"newline before parenthesis", "echo \\$\\\n(date)", nil},
		{"newline after plain dollar", "echo $\\\n(date)", nil},
		{"trailing escape", `echo \$(date) \`, nil},
	} {
		for _, field := range []string{"command", "entrypoint"} {
			t.Run(field+"/"+tt.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "compose.yaml")
				data := "services:\n  web:\n    image: alpine\n    " + field + ": " + strconv.Quote(tt.input) + "\n"
				require.NoError(t, os.WriteFile(path, []byte(data), 0o600))

				var m fly.MachineConfig
				err := ParseComposeFileWithPath(&m, path)
				if tt.want == nil {
					require.ErrorContains(t, err, "failed to parse "+field+" for service 'web'")
					return
				}
				require.NoError(t, err)
				require.Len(t, m.Containers, 1)
				got := m.Containers[0].CmdOverride
				if field == "entrypoint" {
					got = m.Containers[0].EntrypointOverride
				}
				require.Equal(t, tt.want, got)
			})
		}
	}
}

func TestParseComposeRestartPolicy(t *testing.T) {
	tests := []struct {
		name    string
		policy  string
		want    *fly.MachineRestart
		wantErr bool
	}{
		{
			name:   "empty",
			policy: "",
		},
		{
			name:   "no",
			policy: "no",
			want:   &fly.MachineRestart{Policy: fly.MachineRestartPolicyNo},
		},
		{
			name:   "always",
			policy: "always",
			want:   &fly.MachineRestart{Policy: fly.MachineRestartPolicyAlways},
		},
		{
			name:   "on failure",
			policy: "on-failure",
			want:   &fly.MachineRestart{Policy: fly.MachineRestartPolicyOnFailure},
		},
		{
			name:   "on failure with max retries",
			policy: "on-failure:3",
			want: &fly.MachineRestart{
				Policy:     fly.MachineRestartPolicyOnFailure,
				MaxRetries: 3,
			},
		},
		{
			name:    "on failure with zero retries",
			policy:  "on-failure:0",
			wantErr: true,
		},
		{
			name:    "on failure with invalid retries",
			policy:  "on-failure:many",
			wantErr: true,
		},
		{
			name:    "policy with unsupported suffix",
			policy:  "always:3",
			wantErr: true,
		},
		{
			name:    "unless stopped",
			policy:  "unless-stopped",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseRestartPolicy(tt.policy)
			if tt.wantErr {
				if err == nil {
					t.Fatal("Expected an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("parseRestartPolicy() error = %v", err)
			}

			if tt.want == nil {
				if got != nil {
					t.Errorf("parseRestartPolicy() = %#v, want nil", got)
				}
				return
			}
			if got == nil {
				t.Fatal("parseRestartPolicy() = nil, want restart policy")
			}
			if *got != *tt.want {
				t.Errorf("parseRestartPolicy() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestParseComposeFileMultiService(t *testing.T) {
	// Create a temporary compose file with multiple services
	tmpDir := t.TempDir()
	composePath := filepath.Join(tmpDir, "compose.yml")

	composeContent := `version: "3"
services:
  app:
    image: myapp:latest
    environment:
      APP_ENV: production
    command: ["./start.sh"]
  db:
    image: postgres:14
    environment:
      POSTGRES_PASSWORD: secret
  cache:
    image: redis:alpine
`
	if err := os.WriteFile(composePath, []byte(composeContent), 0644); err != nil {
		t.Fatalf("Failed to write test compose file: %v", err)
	}

	// Parse the compose file - should succeed with containers
	mConfig := &fly.MachineConfig{}
	err := ParseComposeFileWithPath(mConfig, composePath)
	if err != nil {
		t.Fatalf("Failed to parse multi-service compose file: %v", err)
	}

	// Verify the main image is empty when using containers
	if mConfig.Image != "" {
		t.Errorf("Expected main image to be empty, got '%s'", mConfig.Image)
	}

	// Verify containers were created
	if len(mConfig.Containers) != 3 {
		t.Errorf("Expected 3 containers, got %d", len(mConfig.Containers))
	}

	// Check container details
	containerNames := make(map[string]bool)
	for _, container := range mConfig.Containers {
		containerNames[container.Name] = true

		switch container.Name {
		case "app":
			if container.Image != "myapp:latest" {
				t.Errorf("Expected app container image 'myapp:latest', got '%s'", container.Image)
			}
			if container.ExtraEnv["APP_ENV"] != "production" {
				t.Errorf("Expected APP_ENV='production', got '%s'", container.ExtraEnv["APP_ENV"])
			}
			if len(container.CmdOverride) == 0 || container.CmdOverride[0] != "./start.sh" {
				t.Errorf("Expected command './start.sh', got %v", container.CmdOverride)
			}
		case "db":
			if container.Image != "postgres:14" {
				t.Errorf("Expected db container image 'postgres:14', got '%s'", container.Image)
			}
			if container.ExtraEnv["POSTGRES_PASSWORD"] != "secret" {
				t.Errorf("Expected POSTGRES_PASSWORD='secret', got '%s'", container.ExtraEnv["POSTGRES_PASSWORD"])
			}
		case "cache":
			if container.Image != "redis:alpine" {
				t.Errorf("Expected cache container image 'redis:alpine', got '%s'", container.Image)
			}
		}
	}

	// Verify all expected containers exist
	for _, name := range []string{"app", "db", "cache"} {
		if !containerNames[name] {
			t.Errorf("Expected container '%s' not found", name)
		}
	}
}

func TestParseComposeFileMultiServiceNoApp(t *testing.T) {
	// Create a compose file without an "app" service
	tmpDir := t.TempDir()
	composePath := filepath.Join(tmpDir, "compose.yml")

	composeContent := `version: "3"
services:
  web:
    image: nginx:latest
  backend:
    image: api:latest
`
	if err := os.WriteFile(composePath, []byte(composeContent), 0644); err != nil {
		t.Fatalf("Failed to write test compose file: %v", err)
	}

	// Parse the compose file
	mConfig := &fly.MachineConfig{}
	err := ParseComposeFileWithPath(mConfig, composePath)
	if err != nil {
		t.Fatalf("Failed to parse compose file: %v", err)
	}

	// Main image should be empty when using containers
	if mConfig.Image != "" {
		t.Errorf("Expected main image to be empty, got '%s'", mConfig.Image)
	}

	// Verify containers were created
	if len(mConfig.Containers) != 2 {
		t.Errorf("Expected 2 containers, got %d", len(mConfig.Containers))
	}
}

func TestComposeSkipsUnsupportedMounts(t *testing.T) {
	var warnings bytes.Buffer
	previous := terminal.DefaultLogger
	terminal.DefaultLogger = logger.New(&warnings, logger.Warn, false)
	t.Cleanup(func() { terminal.DefaultLogger = previous })

	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "data"), 0o700))
	for _, name := range []string{"declared", "undeclared", "app.conf"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600))
	}
	path := filepath.Join(dir, "compose.yml")
	require.NoError(t, os.WriteFile(path, []byte(`services:
  web:
    image: example
    volumes:
      - ./data:/data
      - .:/app
      - /var/run/docker.sock:/var/run/docker.sock
      - declared:/declared
      - undeclared:/undeclared
      - /anonymous
      - ./nope.conf:/missing
      - ./app.conf:/etc/app.conf:ro
volumes:
  declared: {}
`), 0o600))
	var m fly.MachineConfig
	require.NoError(t, ParseComposeFileWithPath(&m, path))
	require.Len(t, m.Containers, 1)
	files := m.Containers[0].Files
	require.Len(t, files, 1)
	require.Equal(t, "/etc/app.conf", files[0].GuestPath)
	require.Equal(t, base64.StdEncoding.EncodeToString([]byte("app.conf")), *files[0].RawValue)
	for _, mount := range []string{"./data:/data", ".:/app", "/var/run/docker.sock", "./nope.conf:/missing"} {
		require.Contains(t, warnings.String(), mount)
	}
}

func TestComposeDotfileMount(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("api", 0o700))
	require.NoError(t, os.WriteFile(".env", []byte("wrong"), 0o600))
	require.NoError(t, os.WriteFile("api/.env", []byte("api"), 0o600))
	require.NoError(t, os.WriteFile("api/nginx.conf", []byte("named"), 0o600))
	require.NoError(t, os.WriteFile("api/compose.yaml", []byte(`services:
  web:
    image: example
    volumes:
      - .env:/app/.env:ro
      - nginx.conf:/etc/nginx.conf
`), 0o600))

	var m fly.MachineConfig
	require.NoError(t, ParseContainerConfig(&m, projectfile.Directory{}, "api/compose.yaml", "", "", nil))
	require.Len(t, m.Containers, 1)
	require.Equal(t, []*fly.File{{GuestPath: "/app/.env", RawValue: new("YXBp")}}, m.Containers[0].Files)
}

func TestComposePortForms(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compose.yml")
	require.NoError(t, os.WriteFile(path, []byte(`services:
  web:
    image: nginx
    ports:
      - 9090
      - "8080:80"
      - target: 443
        published: "8443"
`), 0o600))
	var m fly.MachineConfig
	require.NoError(t, ParseComposeFileWithPath(&m, path))
	require.Len(t, m.Containers, 1)
}

func TestComposeLongVolumeSyntax(t *testing.T) {
	var warnings bytes.Buffer
	previous := terminal.DefaultLogger
	terminal.DefaultLogger = logger.New(&warnings, logger.Warn, false)
	t.Cleanup(func() { terminal.DefaultLogger = previous })

	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "data"), 0o700))
	for _, name := range []string{"settings", ".env"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600))
	}
	path := filepath.Join(dir, "compose.yml")
	require.NoError(t, os.WriteFile(path, []byte(`services:
  web:
    image: example
    volumes:
      - ./settings:/short
      - {type: bind, source: settings, target: /bare, read_only: true}
      - {type: bind, source: .env, target: /dotfile}
      - &absolute {type: bind, source: '`+filepath.Join(dir, "settings")+`', target: /absolute}
      - {<<: *absolute, target: /merged}
      - {type: bind, source: ./data, target: /data}
      - {type: volume, source: declared, target: /declared}
      - {type: volume, source: long, target: /long}
      - short:/short
      - {type: volume, target: /anonymous}
      - {type: tmpfs, target: /tmpfs}
      - {type: image, source: busybox, target: /image}
volumes:
  declared:
`), 0o600))
	var m fly.MachineConfig
	require.NoError(t, ParseComposeFileWithPath(&m, path))
	require.Len(t, m.Containers, 1)
	settings := new(base64.StdEncoding.EncodeToString([]byte("settings")))
	require.Equal(t, []*fly.File{
		{GuestPath: "/short", RawValue: settings},
		{GuestPath: "/bare", RawValue: settings},
		{GuestPath: "/dotfile", RawValue: new("LmVudg==")},
		{GuestPath: "/absolute", RawValue: settings},
		{GuestPath: "/merged", RawValue: settings},
	}, m.Containers[0].Files)
	want := []string{
		`Skipping Compose mount "./data:/data"`,
		`Skipping named volume "long". To include a local file, use type: bind.`,
		`Skipping named volume "short". To include a local file, use ./short.`,
		`Skipping Compose mount "busybox:/image": type "image" is not supported.`,
	}
	for _, warning := range want {
		require.Contains(t, warnings.String(), warning)
	}
	require.Equal(t, len(want), strings.Count(warnings.String(), "Skipping"), warnings.String())

	for _, volume := range []string{"{source: ./settings, target: /config}", "{type: bind, source: ./settings}"} {
		data := "services:\n  web:\n    image: example\n    volumes: [" + volume + "]\n"
		require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
		require.ErrorContains(t, ParseComposeFileWithPath(&m, path), "line 4: volume mappings must have a type and a target")
	}
}

func TestComposeLargeSource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "compose.yaml")
	// Comments are parsed locally and never included in the Machine request.
	data := "#" + strings.Repeat(" ", 1<<20) + "\nservices:\n  web:\n    image: nginx\n"
	require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
	var m fly.MachineConfig
	require.NoError(t, ParseComposeFileWithPath(&m, path))
	require.Len(t, m.Containers, 1)
	require.Equal(t, "nginx", m.Containers[0].Image)
}

func TestComposeSkipsUnreadableMounts(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "project")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(parent, "shared.conf"), []byte("outside"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "large"), make([]byte, 1<<20+1), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "settings"), []byte("ok"), 0o600))
	for _, name := range []string{"../shared.conf", "./large", ".linked", "./link", "./dirlink"} {
		t.Run(name, func(t *testing.T) {
			if name == ".linked" || name == "./link" || name == "./dirlink" {
				target := "../shared.conf"
				if name == "./dirlink" {
					target = "."
				}
				if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			}
			path := filepath.Join(dir, "compose.yml")
			data := "services:\n  web:\n    image: example\n    volumes: ['" + name + ":/skip', './settings:/config']\n"
			require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
			var m fly.MachineConfig
			require.NoError(t, ParseComposeFileWithPath(&m, path))
			require.Len(t, m.Containers, 1)
			require.Equal(t, []*fly.File{{GuestPath: "/config", RawValue: new("b2s=")}}, m.Containers[0].Files)
		})
	}
}

func TestComposeVolumeAndHealthcheck(t *testing.T) {
	// Create a compose file with volumes and health checks
	tmpDir := t.TempDir()
	composePath := filepath.Join(tmpDir, "compose.yml")

	// Copy nginx.conf to temp directory
	nginxConf := `server {
    listen 80;
    location / {
        proxy_pass http://echo:80;
    }
}`
	nginxPath := filepath.Join(tmpDir, "nginx.conf")
	if err := os.WriteFile(nginxPath, []byte(nginxConf), 0644); err != nil {
		t.Fatalf("Failed to write nginx.conf: %v", err)
	}

	composeContent := `version: "3.8"
services:
  nginx:
    image: nginx:latest
    volumes:
      - ./nginx.conf:/etc/nginx/conf.d/default.conf:ro
  echo:
    image: ealen/echo-server
    healthcheck:
      test: ["CMD", "wget", "--spider", "localhost:80"]
      interval: 15s
      timeout: 5s
      start_period: 20s
      retries: 3
`
	if err := os.WriteFile(composePath, []byte(composeContent), 0644); err != nil {
		t.Fatalf("Failed to write test compose file: %v", err)
	}

	// Parse the compose file
	mConfig := &fly.MachineConfig{}
	err := ParseComposeFileWithPath(mConfig, composePath)
	if err != nil {
		t.Fatalf("Failed to parse compose file: %v", err)
	}

	// Find the nginx container
	var nginxContainer *fly.ContainerConfig
	var echoContainer *fly.ContainerConfig
	for _, container := range mConfig.Containers {
		switch container.Name {
		case "nginx":
			nginxContainer = container
		case "echo":
			echoContainer = container
		}
	}

	if nginxContainer == nil {
		t.Fatal("nginx container not found")
	}
	if echoContainer == nil {
		t.Fatal("echo container not found")
	}

	// Check nginx has the volume mounted
	nginxConfFound := false
	for _, file := range nginxContainer.Files {
		if file.GuestPath == "/etc/nginx/conf.d/default.conf" {
			nginxConfFound = true
			// Check content
			if file.RawValue != nil {
				decoded, err := base64.StdEncoding.DecodeString(*file.RawValue)
				if err != nil {
					t.Errorf("Failed to decode nginx.conf content: %v", err)
				} else if !strings.Contains(string(decoded), "proxy_pass http://echo:80") {
					t.Errorf("nginx.conf should contain proxy_pass directive")
				}
			}

			break
		}
	}
	if !nginxConfFound {
		t.Error("nginx.conf volume mount not found")
	}

	// Check echo container has health check
	if len(echoContainer.Healthchecks) == 0 {
		t.Error("echo container should have health check")
	} else {
		hc := echoContainer.Healthchecks[0]
		if hc.Exec == nil {
			t.Error("Expected exec health check")
		} else {
			// Command should be ["wget", "--spider", "localhost:80"] (without CMD)
			expectedCmd := []string{"wget", "--spider", "localhost:80"}
			if len(hc.Exec.Command) != len(expectedCmd) {
				t.Errorf("Expected health check command %v, got %v", expectedCmd, hc.Exec.Command)
			} else {
				for i, cmd := range expectedCmd {
					if i < len(hc.Exec.Command) && hc.Exec.Command[i] != cmd {
						t.Errorf("Expected health check command[%d] '%s', got '%s'", i, cmd, hc.Exec.Command[i])
					}
				}
			}
		}
		// Check intervals
		if hc.Interval != 15 {
			t.Errorf("Expected interval 15, got %d", hc.Interval)
		}
		if hc.Timeout != 5 {
			t.Errorf("Expected timeout 5, got %d", hc.Timeout)
		}
		if hc.GracePeriod != 20 {
			t.Errorf("Expected grace period 20, got %d", hc.GracePeriod)
		}
		if hc.FailureThreshold != 3 {
			t.Errorf("Expected failure threshold 3, got %d", hc.FailureThreshold)
		}
	}
}

func TestConvertHealthcheckTestForms(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		want    []string
		warning string
	}{
		{
			name: "exec form",
			yaml: `test: ["CMD", "wget", "--spider", "localhost:80"]`,
			want: []string{"wget", "--spider", "localhost:80"},
		},
		{
			name: "shell form",
			yaml: `test: ["CMD-SHELL", "pg_isready -U postgres || exit 1"]`,
			want: []string{"/bin/sh", "-c", "pg_isready -U postgres || exit 1"},
		},
		{
			name: "string",
			yaml: `test: curl -f http://localhost/ || exit 1`,
			want: []string{"/bin/sh", "-c", "curl -f http://localhost/ || exit 1"},
		},
		{
			name: "disabled",
			yaml: `test: ["NONE"]`,
		},
		{
			name: "disable",
			yaml: `disable: true`,
		},
		{
			name: "disable wins over test",
			yaml: "test: [\"CMD\", \"true\"]\ndisable: true",
		},
		{
			name: "disable as a string",
			yaml: "test: [\"CMD\", \"true\"]\ndisable: \"True\"",
		},
		{
			name: "disable set to false",
			yaml: "test: [\"CMD\", \"true\"]\ndisable: false",
			want: []string{"true"},
		},
		{
			name:    "disable from a variable",
			yaml:    "test: [\"CMD\", \"true\"]\ndisable: ${NO_HEALTHCHECK}",
			want:    []string{"true"},
			warning: `disable "${NO_HEALTHCHECK}"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var warnings bytes.Buffer
			previous := terminal.DefaultLogger
			terminal.DefaultLogger = logger.New(&warnings, logger.Warn, false)
			t.Cleanup(func() { terminal.DefaultLogger = previous })

			var composeHC ComposeHealthcheck
			if err := yaml.Unmarshal([]byte(tt.yaml), &composeHC); err != nil {
				t.Fatalf("Failed to parse healthcheck: %v", err)
			}

			hc := convertHealthcheck(&composeHC)
			if tt.warning == "" {
				require.Empty(t, warnings.String())
			} else {
				require.Contains(t, warnings.String(), tt.warning)
			}
			if tt.want == nil {
				if hc != nil {
					t.Fatalf("Expected no health check, got %#v", hc)
				}
				return
			}
			if hc == nil || hc.Exec == nil {
				t.Fatalf("Expected exec health check, got %#v", hc)
			}
			if !slices.Equal(hc.Exec.Command, tt.want) {
				t.Errorf("Expected health check command %q, got %q", tt.want, hc.Exec.Command)
			}
		})
	}
}

func TestComposeHealthcheckDisabledOverAnchor(t *testing.T) {
	composePath := filepath.Join(t.TempDir(), "compose.yml")
	require.NoError(t, os.WriteFile(composePath, []byte(`services:
  web:
    image: nginx:latest
    healthcheck: &default
      test: ["CMD", "curl", "-f", "http://localhost"]
      interval: 30s
  worker:
    image: nginx:latest
    healthcheck:
      <<: *default
      disable: true
`), 0644))

	mConfig := &fly.MachineConfig{}
	require.NoError(t, ParseComposeFileWithPath(mConfig, composePath))

	healthchecks := map[string]int{}
	for _, container := range mConfig.Containers {
		healthchecks[container.Name] = len(container.Healthchecks)
	}
	require.Equal(t, map[string]int{"web": 1, "worker": 0}, healthchecks)
}

func TestComposeRequiredDisabledHealthcheck(t *testing.T) {
	for _, tc := range []struct{ name, dependency, check string }{
		{"default", "{condition: service_healthy}", "{disable: true}"},
		{"explicit", "{condition: service_healthy, required: true}", "{test: [NONE]}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "compose.yml")
			require.NoError(t, os.WriteFile(path, []byte(`services:
  web:
    image: nginx
    depends_on:
      db: `+tc.dependency+`
  db:
    image: postgres
    healthcheck: `+tc.check), 0600))
			err := ParseComposeFileWithPath(&fly.MachineConfig{}, path)
			require.ErrorContains(t, err, `service "web" requires "db" to be healthy (service_healthy), but its health check is disabled`)
		})
	}
}

func TestComposeDependencyOnDisabledHealthcheck(t *testing.T) {
	composePath := filepath.Join(t.TempDir(), "compose.yml")
	require.NoError(t, os.WriteFile(composePath, []byte(`services:
  app:
    image: nginx:latest
    depends_on:
      db:
        condition: service_healthy
        required: false
      cache:
        condition: service_healthy
        required: false
      proxy:
        condition: service_healthy
      image-check:
        condition: service_healthy
  db:
    image: postgres:latest
    healthcheck:
      test: ["CMD", "pg_isready"]
      disable: true
  cache:
    image: redis:latest
    healthcheck:
      test: ["NONE"]
  proxy:
    image: nginx:latest
    healthcheck:
      test: ["CMD", "curl", "-f", "http://localhost"]
  image-check:
    image: example/healthy:latest
`), 0644))

	mConfig := &fly.MachineConfig{}
	require.NoError(t, ParseComposeFileWithPath(mConfig, composePath))

	conditions := map[string]fly.ContainerDependencyCondition{}
	for _, container := range mConfig.Containers {
		for _, dep := range container.DependsOn {
			conditions[dep.Name] = dep.Condition
		}
	}
	require.Equal(t, map[string]fly.ContainerDependencyCondition{
		"db":          fly.Started,
		"cache":       fly.Started,
		"proxy":       fly.Healthy,
		"image-check": fly.Healthy,
	}, conditions)
}

func TestConvertHealthcheckDurations(t *testing.T) {
	tests := []struct {
		name        string
		yaml        string
		interval    int64
		timeout     int64
		gracePeriod int64
		warning     string
	}{
		{
			name:        "seconds",
			yaml:        "interval: 5s\ntimeout: 2s\nstart_period: 40s",
			interval:    5,
			timeout:     2,
			gracePeriod: 40,
		},
		{
			name:     "combined units",
			yaml:     "interval: 1m30s",
			interval: 90,
		},
		{
			name:    "rounds up below a second",
			yaml:    "timeout: 500ms",
			timeout: 1,
		},
		{
			name: "unset",
			yaml: "retries: 3",
		},
		{
			name:    "invalid",
			yaml:    "interval: soon",
			warning: `interval "soon"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var warnings bytes.Buffer
			previous := terminal.DefaultLogger
			terminal.DefaultLogger = logger.New(&warnings, logger.Warn, false)
			t.Cleanup(func() { terminal.DefaultLogger = previous })

			var composeHC ComposeHealthcheck
			require.NoError(t, yaml.Unmarshal([]byte("test: [\"CMD\", \"true\"]\n"+tt.yaml), &composeHC))

			hc := convertHealthcheck(&composeHC)
			require.NotNil(t, hc)
			require.Equal(t, tt.interval, hc.Interval)
			require.Equal(t, tt.timeout, hc.Timeout)
			require.Equal(t, tt.gracePeriod, hc.GracePeriod)
			if tt.warning == "" {
				require.Empty(t, warnings.String())
			} else {
				require.Contains(t, warnings.String(), tt.warning)
			}
		})
	}
}

func TestParseComposeFileWithBuild(t *testing.T) {
	// Create a compose file with build section
	tmpDir := t.TempDir()
	composePath := filepath.Join(tmpDir, "compose.yml")

	composeContent := `version: "3"
services:
  app:
    build: .
    environment:
      APP_ENV: production
  db:
    image: postgres:14
`
	if err := os.WriteFile(composePath, []byte(composeContent), 0644); err != nil {
		t.Fatalf("Failed to write test compose file: %v", err)
	}

	// Parse the compose file
	mConfig := &fly.MachineConfig{}
	err := ParseComposeFileWithPath(mConfig, composePath)
	if err != nil {
		t.Fatalf("Failed to parse compose file with build: %v", err)
	}

	// Verify containers were created
	if len(mConfig.Containers) != 2 {
		t.Errorf("Expected 2 containers, got %d", len(mConfig.Containers))
	}

	// Find containers
	var appContainer, dbContainer *fly.ContainerConfig
	for _, container := range mConfig.Containers {
		switch container.Name {
		case "app":
			appContainer = container
		case "db":
			dbContainer = container
		}
	}

	if appContainer == nil {
		t.Fatal("app container not found")
	}
	if dbContainer == nil {
		t.Fatal("db container not found")
	}

	// Service with build should have image "."
	if appContainer.Image != "." {
		t.Errorf("Expected app container image '.', got '%s'", appContainer.Image)
	}

	// Service without build should have its specified image
	if dbContainer.Image != "postgres:14" {
		t.Errorf("Expected db container image 'postgres:14', got '%s'", dbContainer.Image)
	}
}

func TestParseComposeFileMultipleBuildError(t *testing.T) {
	// Create a compose file with multiple build sections
	tmpDir := t.TempDir()
	composePath := filepath.Join(tmpDir, "compose.yml")

	composeContent := `version: "3"
services:
  app1:
    build: .
  app2:
    build:
      context: ./app2
`
	if err := os.WriteFile(composePath, []byte(composeContent), 0644); err != nil {
		t.Fatalf("Failed to write test compose file: %v", err)
	}

	// Parse should fail
	mConfig := &fly.MachineConfig{}
	err := ParseComposeFileWithPath(mConfig, composePath)
	if err == nil {
		t.Fatal("Expected error for multiple services with build, got nil")
	}

	if !strings.Contains(err.Error(), "only one service can specify build") {
		t.Errorf("Expected error about multiple build services, got: %v", err)
	}
}

func TestParseComposeFileMissingImageAndBuild(t *testing.T) {
	// Create a compose file with a service that has neither image nor build
	tmpDir := t.TempDir()
	composePath := filepath.Join(tmpDir, "compose.yml")

	composeContent := `version: "3"
services:
  app:
    environment:
      APP_ENV: production
`
	if err := os.WriteFile(composePath, []byte(composeContent), 0644); err != nil {
		t.Fatalf("Failed to write test compose file: %v", err)
	}

	// Parse should fail
	mConfig := &fly.MachineConfig{}
	err := ParseComposeFileWithPath(mConfig, composePath)
	if err == nil {
		t.Fatal("Expected error for service without image or build, got nil")
	}

	if !strings.Contains(err.Error(), "must specify either 'image' or 'build'") {
		t.Errorf("Expected error about missing image or build, got: %v", err)
	}
}

func TestParseComposeFileWithDependencies(t *testing.T) {
	// Create a compose file with dependencies
	tmpDir := t.TempDir()
	composePath := filepath.Join(tmpDir, "compose.yml")

	composeContent := `version: "3.8"
services:
  nginx:
    image: nginx:latest
    depends_on:
      echo:
        condition: service_healthy
  echo:
    build: .
    healthcheck:
      test: ["CMD", "wget", "-q0-", "localhost:80"]
`
	if err := os.WriteFile(composePath, []byte(composeContent), 0644); err != nil {
		t.Fatalf("Failed to write test compose file: %v", err)
	}

	// Parse the compose file
	mConfig := &fly.MachineConfig{}
	err := ParseComposeFileWithPath(mConfig, composePath)
	if err != nil {
		t.Fatalf("Failed to parse compose file with dependencies: %v", err)
	}

	// Verify containers were created
	if len(mConfig.Containers) != 2 {
		t.Errorf("Expected 2 containers, got %d", len(mConfig.Containers))
	}

	// Find containers
	var nginxContainer, echoContainer *fly.ContainerConfig
	for _, container := range mConfig.Containers {
		switch container.Name {
		case "nginx":
			nginxContainer = container
		case "echo":
			echoContainer = container
		}
	}

	if nginxContainer == nil {
		t.Fatal("nginx container not found")
	}
	if echoContainer == nil {
		t.Fatal("echo container not found")
	}

	// Check nginx dependencies
	if len(nginxContainer.DependsOn) != 1 {
		t.Errorf("Expected nginx to have 1 dependency, got %d", len(nginxContainer.DependsOn))
	} else {
		dep := nginxContainer.DependsOn[0]
		if dep.Name != "echo" {
			t.Errorf("Expected dependency on 'echo', got '%s'", dep.Name)
		}
		if dep.Condition != fly.Healthy {
			t.Errorf("Expected condition 'healthy', got '%s'", dep.Condition)
		}
	}

	// Check echo has no dependencies
	if len(echoContainer.DependsOn) != 0 {
		t.Errorf("Expected echo to have no dependencies, got %d", len(echoContainer.DependsOn))
	}

	// Check echo has health check
	if len(echoContainer.Healthchecks) == 0 {
		t.Error("Expected echo to have health check")
	}
}

func TestParseComposeFileShortDependencySyntax(t *testing.T) {
	// Create a compose file with short dependency syntax
	tmpDir := t.TempDir()
	composePath := filepath.Join(tmpDir, "compose.yml")

	composeContent := `version: "3"
services:
  web:
    image: nginx:latest
    depends_on:
      - db
      - redis
  db:
    image: postgres:14
  redis:
    image: redis:alpine
`
	if err := os.WriteFile(composePath, []byte(composeContent), 0644); err != nil {
		t.Fatalf("Failed to write test compose file: %v", err)
	}

	// Parse the compose file
	mConfig := &fly.MachineConfig{}
	err := ParseComposeFileWithPath(mConfig, composePath)
	if err != nil {
		t.Fatalf("Failed to parse compose file with short dependencies: %v", err)
	}

	// Find web container
	var webContainer *fly.ContainerConfig
	for _, container := range mConfig.Containers {
		if container.Name == "web" {
			webContainer = container

			break
		}
	}

	if webContainer == nil {
		t.Fatal("web container not found")
	}

	// Check dependencies
	if len(webContainer.DependsOn) != 2 {
		t.Errorf("Expected web to have 2 dependencies, got %d", len(webContainer.DependsOn))
	}

	depNames := make(map[string]bool)
	for _, dep := range webContainer.DependsOn {
		depNames[dep.Name] = true
		if dep.Condition != fly.Started {
			t.Errorf("Expected condition 'started' for short syntax, got '%s'", dep.Condition)
		}
	}

	if !depNames["db"] {
		t.Error("Expected dependency on 'db'")
	}
	if !depNames["redis"] {
		t.Error("Expected dependency on 'redis'")
	}
}

func TestComposeAbsoluteProjectMount(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.Mkdir("api", 0o700))
	require.NoError(t, os.WriteFile("settings", []byte("api"), 0o600))
	require.NoError(t, os.WriteFile("api/settings", []byte("wrong"), 0o600))
	other := filepath.Join(t.TempDir(), "outside")
	require.NoError(t, os.WriteFile(other, []byte("ignored"), 0o600))
	for _, mount := range []string{
		filepath.Join(dir, "settings") + ":/config",
		filepath.Join(dir, "settings") + ":/config:ro",
		dir + "/api/../settings:/config:ro",
	} {
		data := "services:\n  web:\n    image: example\n    volumes: ['" + mount + "', '" + other + ":/ignored']\n"
		require.NoError(t, os.WriteFile("api/compose.yaml", []byte(data), 0o600))
		var m fly.MachineConfig
		require.NoError(t, ParseContainerConfig(&m, projectfile.Directory{}, "api/compose.yaml", "", "", nil))
		require.Len(t, m.Containers, 1)
		require.Equal(t, []*fly.File{{GuestPath: "/config", RawValue: new("YXBp")}}, m.Containers[0].Files)
	}
}

func TestComposeMountUsesSelectedDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.MkdirAll("package/nested", 0o700))
	require.NoError(t, os.Mkdir("defs", 0o700))
	if err := os.Symlink(filepath.FromSlash("../package/nested"), "defs/current"); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	for _, base := range []string{"package", "defs"} {
		data := "services:\n  web:\n    image: " + base + "\n    volumes: ['./settings:/config']\n"
		require.NoError(t, os.WriteFile(base+"/compose.yaml", []byte(data), 0o600))
		require.NoError(t, os.WriteFile(base+"/settings", []byte(base), 0o600))
	}
	const path = "defs/current/../compose.yaml"
	for _, file := range []string{path, dir + "/" + path} {
		var m fly.MachineConfig
		require.NoError(t, ParseContainerConfig(&m, projectfile.Directory{}, file, "", "", nil))
		require.Len(t, m.Containers, 1)
		c := m.Containers[0]
		require.Len(t, c.Files, 1)
		require.Equal(t, new(base64.StdEncoding.EncodeToString([]byte(c.Image))), c.Files[0].RawValue, file)
	}
}
