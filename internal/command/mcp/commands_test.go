package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	genq "github.com/Khan/genqlient/graphql"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	mcpProxy "github.com/superfly/flyctl/internal/command/mcp/proxy"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/iostreams"
)

// testCommand parses args for cmd and returns a context to run it with. HOME
// points at a temporary directory, so no test can touch the MCP client
// configurations of whoever runs it.
func testCommand(t *testing.T, cmd *cobra.Command, args ...string) context.Context {
	t.Helper()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))

	require.NoError(t, cmd.Flags().Parse(args))
	ctx := logger.NewContext(t.Context(), logger.New(os.Stderr, logger.Error, false))
	ctx = flag.NewContext(ctx, cmd.Flags())

	return flag.WithExtraArgs(ctx, nil)
}

// recordFlyctl replaces flyctl for the test and returns the commands run.
func recordFlyctl(t *testing.T) *[][]string {
	t.Helper()

	var calls [][]string
	original := flyctl
	flyctl = func(args ...string) error {
		calls = append(calls, args)

		return nil
	}
	t.Cleanup(func() { flyctl = original })

	return &calls
}

func writeServers(t *testing.T, path, key string, servers map[string][]string) {
	t.Helper()

	entries := map[string]any{}
	for name, args := range servers {
		entries[name] = map[string]any{"command": "flyctl", "args": args}
	}
	data, err := json.Marshal(map[string]any{key: entries})
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

func entryArgs(t *testing.T, path, server string) []string {
	t.Helper()

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var parsed struct {
		McpServers map[string]MCPServer `json:"mcpServers"`
	}
	require.NoError(t, json.Unmarshal(data, &parsed))
	require.Contains(t, parsed.McpServers, server)

	return parsed.McpServers[server].Args
}

func argAfter(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}

	return ""
}

func TestLegacyDeploymentCommandsRemainCallable(t *testing.T) {
	cmd := New()

	launch, _, err := cmd.Find([]string{"launch"})
	require.NoError(t, err)
	require.Equal(t, "launch", launch.Name())
	require.NotEmpty(t, launch.Deprecated)
	require.NotNil(t, launch.RunE)

	wrap, _, err := cmd.Find([]string{"wrap"})
	require.NoError(t, err)
	require.Equal(t, "wrap", wrap.Name())
	require.True(t, wrap.Hidden)
	require.NotNil(t, wrap.RunE)
}

func TestProxyHTTPFlagsRemainSupported(t *testing.T) {
	cmd := NewProxy()
	for _, name := range []string{"stream", "sse", flagnames.BindAddr} {
		f := cmd.Flags().Lookup(name)
		require.NotNil(t, f)
		require.Empty(t, f.Deprecated)
		require.Contains(t, cmd.Flags().FlagUsages(), "--"+name)
	}
}

func TestRemovedServerIsHiddenFromMCPHelp(t *testing.T) {
	cmd := New()

	server, _, err := cmd.Find([]string{"server"})
	require.NoError(t, err)
	require.Equal(t, "server", server.Name())
	require.True(t, server.Hidden)
	require.NotNil(t, server.RunE)

	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--help"})
	require.NoError(t, cmd.Execute())
	require.NotContains(t, out.String(), "\n  server ")
}

func TestMCPHelpOmitsLegacyDeploymentCommands(t *testing.T) {
	cmd := New()
	require.NotContains(t, cmd.Short, "deploy")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--help"})

	require.NoError(t, cmd.Execute())
	require.NotContains(t, out.String(), "launch")
	require.NotContains(t, out.String(), "wrap")
	require.Contains(t, out.String(), "fly setup agent")
	require.Contains(t, out.String(), "fly mcp migrate")
}

func TestAddWithoutClientLeavesSecretsAlone(t *testing.T) {
	calls := recordFlyctl(t)
	ctx := testCommand(t, NewAdd(), "--url", "https://my-mcp.fly.dev")
	ctx = appconfig.WithConfig(ctx, &appconfig.Config{AppName: "my-mcp"})

	require.ErrorContains(t, runAdd(ctx), "no configuration paths found")
	require.Empty(t, *calls)
}

func TestAddWritesGivenPasswordToEnv(t *testing.T) {
	recordFlyctl(t)
	config := filepath.Join(t.TempDir(), "mcp.json")
	ctx := testCommand(t, NewAdd(), "--url", "https://my-mcp.fly.dev", "--config", config, "--user", "bob", "--password", "s3cret")
	ctx = appconfig.WithConfig(ctx, &appconfig.Config{AppName: "my-mcp"})

	require.NoError(t, runAdd(ctx))

	entry, err := readServerEntry(ConfigPath{Path: config, ConfigName: "mcpServers"}, "my-mcp")
	require.NoError(t, err)
	require.Equal(t, map[string]any{envMCPUser: "bob", envMCPPassword: "s3cret"}, entry["env"])
	require.Equal(t, []string{"mcp", "proxy", "--url", "https://my-mcp.fly.dev", "--auth-from-env", "basic"}, entryArgs(t, config, "my-mcp"))
}

func TestAddSetsAndStoresSameGeneratedBearerToken(t *testing.T) {
	config := filepath.Join(t.TempDir(), "mcp.json")
	var calls [][]string
	original := flyctl
	flyctl = func(args ...string) error {
		calls = append(calls, args)
		require.NoFileExists(t, config, "client config must not be written before the app secret")

		return nil
	}
	t.Cleanup(func() { flyctl = original })

	ctx := testCommand(t, NewAdd(), "--url", "https://my-mcp.fly.dev", "--config", config)
	ctx = appconfig.WithConfig(ctx, &appconfig.Config{AppName: "my-mcp"})

	require.NoError(t, runAdd(ctx))
	require.Len(t, calls, 1)
	require.Equal(t, []string{"secrets", "set"}, calls[0][:2])
	secret := strings.TrimPrefix(calls[0][2], "FLY_MCP_BEARER_TOKEN=")
	require.NotEqual(t, calls[0][2], secret, "bearer secret assignment is missing")
	decoded, err := base64.StdEncoding.DecodeString(secret)
	require.NoError(t, err)
	require.Len(t, decoded, 18)
	entry, err := readServerEntry(ConfigPath{Path: config, ConfigName: "mcpServers"}, "my-mcp")
	require.NoError(t, err)
	require.Equal(t, map[string]any{envMCPBearerToken: secret}, entry["env"])
	require.Equal(t, []string{"mcp", "proxy", "--url", "https://my-mcp.fly.dev", "--auth-from-env", "bearer"}, entryArgs(t, config, "my-mcp"))
}

func TestAddBearerSecretFailureLeavesNoConfig(t *testing.T) {
	config := filepath.Join(t.TempDir(), "mcp.json")
	original := flyctl
	flyctl = func(args ...string) error {
		return errors.New("secret write failed")
	}
	t.Cleanup(func() { flyctl = original })

	ctx := testCommand(t, NewAdd(), "--url", "https://my-mcp.fly.dev", "--config", config)
	ctx = appconfig.WithConfig(ctx, &appconfig.Config{AppName: "my-mcp"})

	require.ErrorContains(t, runAdd(ctx), "secret write failed")
	require.NoFileExists(t, config)
}

func TestAddAppSelection(t *testing.T) {
	for _, tc := range []struct {
		name, env, flag, want string
	}{
		{"environment overrides fly.toml", "other", "", "other"},
		{"flag overrides environment", "other", "explicit", "explicit"},
		{"flag selects local app", "other", "web", "web"},
		{"environment matches fly.toml", "web", "", "web"},
		{"fly.toml fallback", "", "", "web"},
		{"lookup fails", "missing", "", "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("FLY_APP", tc.env)
			calls := recordFlyctl(t)
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "fly.toml"), []byte("app = 'web'\n[http_service]\ninternal_port = 8080\n"), 0o600))
			config := filepath.Join(dir, "mcp.json")
			args := []string{"--config", config}
			wantURL := "https://" + tc.want + ".fly.dev/"
			if tc.flag != "" {
				args = append(args, "--app", tc.flag, "--flycast")
				wantURL = "http://" + tc.want + ".flycast/"
			}
			ctx := testCommand(t, NewAdd(), args...)
			ctx, err := command.RequireAppName(state.WithWorkingDirectory(ctx, dir))
			require.NoError(t, err)

			var lookups []string
			release := mock.GraphQLClient(func(_ context.Context, req *genq.Request, resp *genq.Response) error {
				app := req.Variables.(interface{ GetAppName() string }).GetAppName()
				lookups = append(lookups, app)
				if app == "missing" {
					return errors.New("release unavailable")
				}

				return json.Unmarshal([]byte(`{"app":{"currentReleaseUnprocessed":{"configDefinition":{"http_service":{"internal_port":8080}}}}}`), resp.Data)
			})
			ctx = flyutil.NewContextWithClient(ctx, &mock.Client{GenqClientFunc: func() genq.Client { return release }})
			lookupErr := errors.New("cannot list machines")
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				ListFunc: func(_ context.Context, app, _ string) ([]*fly.Machine, error) {
					require.Equal(t, tc.want, app)
					return nil, lookupErr
				},
			})

			err = runAdd(ctx)
			if tc.want == "web" {
				require.Empty(t, lookups)
			} else {
				require.Equal(t, []string{tc.want}, lookups)
			}
			if tc.want == "missing" {
				require.ErrorIs(t, err, lookupErr)
				require.Empty(t, *calls)
				require.NoFileExists(t, config)

				return
			}
			require.NoError(t, err)
			require.Len(t, *calls, 1)
			require.Equal(t, tc.want, argAfter((*calls)[0], "--app"))
			require.Equal(t, wantURL, argAfter(entryArgs(t, config, tc.want), "--url"))
		})
	}
}

// zedPath is where ListConfigPaths looks for Zed's configuration on every OS.
func zedPath(t *testing.T) string {
	t.Helper()

	home, err := os.UserHomeDir()
	require.NoError(t, err)

	return filepath.Join(home, ".config", "zed", "settings.json")
}

func TestSelectServerAndConfigPicksTheOnlyConfigWithServers(t *testing.T) {
	ctx := testCommand(t, NewRemove())
	writeServers(t, zedPath(t), "context_servers", map[string][]string{"my-mcp": {"mcp", "proxy"}})

	server, paths, err := SelectServerAndConfig(ctx, false)
	require.NoError(t, err)
	require.Equal(t, "my-mcp", server)
	require.Len(t, paths, 1)
	require.Equal(t, zedPath(t), paths[0].Path)
}

func TestAddUserWithoutPasswordNonInteractive(t *testing.T) {
	calls := recordFlyctl(t)
	config := filepath.Join(t.TempDir(), "mcp.json")
	ctx := testCommand(t, NewAdd(), "--url", "https://my-mcp.fly.dev", "--config", config, "--user", "bob")
	ctx = appconfig.WithConfig(ctx, &appconfig.Config{AppName: "my-mcp"})
	ios, _, _, _ := iostreams.Test()
	ctx = iostreams.NewContext(ctx, ios)

	err := runAdd(ctx)
	require.True(t, prompt.IsNonInteractive(err), err)
	require.ErrorContains(t, err, "--password must be specified")
	require.Empty(t, *calls, "no secrets may be set")
	require.NoFileExists(t, config)
}

// With servers in more than one client's file, the picked file is the one
// used, and only its servers are offered. Claude, VS Code, Cursor and Neovim
// come first in the list and have no servers here.
func TestSelectServerAndConfigUsesThePickedConfig(t *testing.T) {
	for _, tc := range []struct {
		pick       int
		wantServer string
		wantPath   func(*testing.T) string
	}{
		{0, "wind-mcp", windsurfPath},
		{1, "zed-mcp", zedPath},
	} {
		t.Run(tc.wantServer, func(t *testing.T) {
			ctx := testCommand(t, NewRemove())
			ios, _, _, _ := iostreams.Test()
			ctx = iostreams.NewContext(ctx, ios) // a second prompt fails instead of answering
			writeServers(t, windsurfPath(t), "mcpServers", map[string][]string{"wind-mcp": {"mcp", "proxy"}})
			writeServers(t, zedPath(t), "context_servers", map[string][]string{"zed-mcp": {"mcp", "proxy"}})

			var offered []string
			original := selectConfigFile
			selectConfigFile = func(_ context.Context, choices []string) (int, error) {
				offered = choices

				return tc.pick, nil
			}
			t.Cleanup(func() { selectConfigFile = original })

			server, paths, err := SelectServerAndConfig(ctx, false)
			require.NoError(t, err)
			require.Len(t, offered, 2, "only files with servers are offered")
			require.Equal(t, tc.wantServer, server)
			require.Len(t, paths, 1)
			require.Equal(t, tc.wantPath(t), paths[0].Path)
		})
	}
}

// windsurfPath is where ListConfigPaths looks for Windsurf's configuration on
// every OS.
func windsurfPath(t *testing.T) string {
	t.Helper()

	home, err := os.UserHomeDir()
	require.NoError(t, err)

	return filepath.Join(home, ".codeium", "windsurf", "config.json")
}

func TestInspectReadsCredentialsFromEntry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("npx is faked with a shell script")
	}

	bin := t.TempDir()
	out := filepath.Join(bin, "args")
	proxyInfoOut := filepath.Join(bin, "proxy-info")
	script := fmt.Appendf(nil, "#!/bin/sh\nprintf '%%s\\n' \"$@\" > '%s'\nfor arg in \"$@\"; do case \"$arg\" in %s=*) cp \"${arg#*=}\" '%s';; esac; done\n", out, inspectorProxyInfoFileEnvKey, proxyInfoOut)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "npx"), script, 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx := testCommand(t, NewInspect(), "--zed", "--server", "my-mcp")
	writeServers(t, zedPath(t), "context_servers", map[string][]string{
		"my-mcp": {"mcp", "proxy", "--url", "https://my-mcp.fly.dev", "--user", "bob", "--password", "s3cret"},
	})

	require.NoError(t, runInspect(ctx))
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	args := strings.Split(strings.TrimSpace(string(data)), "\n")
	require.Equal(t, "@modelcontextprotocol/inspector@latest", args[0])
	require.Equal(t, []string{"mcp", "proxy"}, args[len(args)-2:])
	handoffIndex := slices.IndexFunc(args, func(arg string) bool {
		return strings.HasPrefix(arg, inspectorProxyInfoFileEnvKey+"=")
	})
	require.NotEqual(t, -1, handoffIndex)
	handoffArg := args[handoffIndex]
	handoffPath := strings.TrimPrefix(handoffArg, inspectorProxyInfoFileEnvKey+"=")
	for _, assignment := range inspectorTempEnv(handoffPath) {
		require.Contains(t, args, assignment)
	}
	require.NotContains(t, string(data), "https://my-mcp.fly.dev")
	require.NotContains(t, string(data), "bob")
	require.NotContains(t, string(data), "s3cret")

	data, err = os.ReadFile(proxyInfoOut)
	require.NoError(t, err)
	var proxyInfo mcpProxy.ProxyInfo
	require.NoError(t, json.Unmarshal(data, &proxyInfo))
	require.Equal(t, "https://my-mcp.fly.dev", proxyInfo.Url)
	require.Equal(t, "bob", proxyInfo.User)
	require.Equal(t, "s3cret", proxyInfo.Password)
	require.NoFileExists(t, handoffPath)

	// `fly mcp list` prints what configExtract returns.
	entry, err := configExtract(ConfigPath{Path: zedPath(t), ConfigName: "context_servers"}, "my-mcp")
	require.NoError(t, err)
	require.NotContains(t, entry, "password")
}

// captureInspector replaces npx and records the protected handoff. Only
// the proxy itself should receive the client environment.
func captureInspector(t *testing.T) func() mcpProxy.ProxyInfo {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("npx is faked with a shell script")
	}
	bin := t.TempDir()
	out := filepath.Join(bin, "proxy-info")
	script := fmt.Appendf(nil, `#!/bin/sh
[ -z "$FLY_MCP_PROXY_BEARER_TOKEN$FLY_MCP_PROXY_USER$FLY_MCP_PROXY_PASSWORD" ] || exit 1
for arg in "$@"; do case "$arg" in %s=*) cp "${arg#*=}" '%s';; esac; done
`, inspectorProxyInfoFileEnvKey, out)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "npx"), script, 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	return func() mcpProxy.ProxyInfo {
		t.Helper()
		data, err := os.ReadFile(out)
		require.NoError(t, err)
		require.NoError(t, os.Remove(out))
		var got mcpProxy.ProxyInfo
		require.NoError(t, json.Unmarshal(data, &got))

		return got
	}
}

func TestProxyUsesInspectorHandoff(t *testing.T) {
	read := captureInspector(t)
	t.Setenv(envMCPBearerToken, "client-token")
	handedOff := mcpProxy.ProxyInfo{Url: "https://handoff.example/mcp", BearerToken: "handoff-secret", Mode: "passthru"}
	path, cleanup, err := writeInspectorProxyInfo(handedOff)
	require.NoError(t, err)
	t.Cleanup(cleanup)
	t.Setenv(inspectorProxyInfoFileEnvKey, path)
	ctx := testCommand(t, NewProxy(), "--inspector", "--auth-from-env", "bearer", "--url", "https://flag.example/mcp")

	require.NoError(t, runProxy(ctx))
	require.Equal(t, handedOff, read())
}

func TestProxyClientEnvironment(t *testing.T) {
	read := captureInspector(t)
	recordFlyctl(t)
	t.Setenv(inspectorProxyInfoFileEnvKey, "")
	require.NoError(t, os.Unsetenv(inspectorProxyInfoFileEnvKey))
	file := filepath.Join(t.TempDir(), "client.json")
	const url = "https://app.example"
	add := testCommand(t, NewAdd(), "--config", file, "--url", url, "--user", "bob", "--password", "-paint")
	require.NoError(t, runAdd(appconfig.WithConfig(add, &appconfig.Config{AppName: "demo"})))

	entry, err := readServerEntry(ConfigPath{Path: file, ConfigName: "mcpServers"}, "demo")
	require.NoError(t, err)
	for key, value := range entry["env"].(map[string]any) {
		t.Setenv(key, value.(string))
	}
	args := entryArgs(t, file, "demo")[2:]
	require.NoError(t, runProxy(testCommand(t, NewProxy(), append(args, "--inspector")...)))
	want := mcpProxy.ProxyInfo{Url: url, Mode: "passthru", User: "bob", Password: "-paint"}
	require.Equal(t, want, read())

	t.Setenv(envMCPPassword, "from-shell")
	require.NoError(t, runInspect(testCommand(t, NewInspect(), "--config", file, "--server", "demo", "-ualice")))
	want.User = "alice"
	require.Equal(t, want, read())

	// A cleared password is not permission to reuse the saved password.
	require.ErrorContains(t, runInspect(testCommand(t, NewInspect(), "--config", file, "--server", "demo", "--password=")), "password")

	// An unmarked entry ignores the ambient environment.
	require.NoError(t, runProxy(testCommand(t, NewProxy(), "--inspector", "--url", url)))
	require.Equal(t, mcpProxy.ProxyInfo{Url: url, Mode: "passthru"}, read())
}

func TestProxyEntryAuthOverrides(t *testing.T) {
	entry := map[string]any{"args": []any{"mcp", "proxy", "--auth-from-env", "bearer"}}
	_, err := mcpProxyInfoFromEntry(entry)
	require.ErrorContains(t, err, envMCPBearerToken)
	got, err := proxyInfoWithEntry(mcpProxy.ProxyInfo{BearerToken: "override"}, entry, nil)
	require.NoError(t, err)
	require.Equal(t, "override", got.BearerToken)

	entry["env"] = map[string]any{envMCPBearerToken: "saved"}
	got, err = proxyInfoWithEntry(mcpProxy.ProxyInfo{Password: "unused"}, entry, nil)
	require.NoError(t, err)
	require.Equal(t, "saved", got.BearerToken)

	entry["args"] = []any{"mcp", "proxy", "--auth-from-env", "basic", "--password="}
	entry["env"] = map[string]any{envMCPUser: "bob", envMCPPassword: "paint"}
	_, err = mcpProxyInfoFromEntry(entry)
	require.ErrorContains(t, err, "password")

	// An Inspector override also wins over an inline value in a mixed entry.
	entry["args"] = []any{"mcp", "proxy", "--auth-from-env", "basic", "--password=saved"}
	ctx := testCommand(t, NewInspect(), "--password=")
	_, err = proxyInfoWithEntry(getInfo(ctx), entry, flag.FromContext(ctx))
	require.ErrorContains(t, err, "password")

	entry["args"] = []any{"mcp", "proxy", "--auth-from-env="}
	_, err = mcpProxyInfoFromEntry(entry)
	require.ErrorContains(t, err, "--auth-from-env")

	// Keep legacy per-field fallback even when the override sets a user.
	legacy := map[string]any{"args": []any{"mcp", "proxy", "--bearer-token", "old"}}
	got, err = proxyInfoWithEntry(mcpProxy.ProxyInfo{User: "bob"}, legacy, nil)
	require.NoError(t, err)
	require.Equal(t, "old", got.BearerToken)
}

func TestLaunchInspectorKeepsCredentialsOutOfArguments(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("npx is faked with a shell script")
	}

	bin := t.TempDir()
	out := filepath.Join(bin, "args")
	proxyInfoOut := filepath.Join(bin, "proxy-info")
	script := fmt.Appendf(nil, "#!/bin/sh\nprintf '%%s\\n' \"$@\" > '%s'\nfor arg in \"$@\"; do case \"$arg\" in %s=*) cp \"${arg#*=}\" '%s';; esac; done\n", out, inspectorProxyInfoFileEnvKey, proxyInfoOut)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "npx"), script, 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	original := flyctl
	flyctl = func(args ...string) error {
		if len(args) >= 2 && args[0] == "mcp" && args[1] == "add" {
			configPath := argAfter(args, "--config")
			serverName := argAfter(args, "--name")
			writeServers(t, configPath, "mcpServers", map[string][]string{
				serverName: {"mcp", "proxy", "--url", "https://launch.example/mcp/secret", "--bearer-token", "launch-secret"},
			})
		}

		return nil
	}
	t.Cleanup(func() { flyctl = original })
	t.Chdir(t.TempDir())
	ctx := testCommand(t, NewLaunch(), "--inspector", "npx server")

	require.NoError(t, runLaunch(ctx))
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	require.NotContains(t, string(data), "https://launch.example/mcp/secret")
	require.NotContains(t, string(data), "launch-secret")

	data, err = os.ReadFile(proxyInfoOut)
	require.NoError(t, err)
	var proxyInfo mcpProxy.ProxyInfo
	require.NoError(t, json.Unmarshal(data, &proxyInfo))
	require.Equal(t, "https://launch.example/mcp/secret", proxyInfo.Url)
	require.Equal(t, "launch-secret", proxyInfo.BearerToken)
}

func TestInspectorProxyInfoHandoffIsProtectedForInspectorLifetime(t *testing.T) {
	proxyInfo := mcpProxy.ProxyInfo{
		Url:         "https://token-in-path.example/mcp/secret",
		BearerToken: "bearer-secret",
		Mode:        "stream",
		Timeout:     30,
		Ping:        true,
	}
	path, cleanup, err := writeInspectorProxyInfo(proxyInfo)
	require.NoError(t, err)
	t.Cleanup(cleanup)

	info, err := os.Stat(path)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	t.Setenv(inspectorProxyInfoFileEnvKey, path)
	consumed, err := consumeInspectorProxyInfo()
	require.NoError(t, err)
	require.Equal(t, proxyInfo, *consumed)
	_, err = os.Stat(path)
	require.NoError(t, err)
	_, ok := os.LookupEnv(inspectorProxyInfoFileEnvKey)
	require.False(t, ok)

	// Inspector can start another proxy after a reconnect. Its own environment
	// still holds the path even though each proxy removes it from descendants.
	t.Setenv(inspectorProxyInfoFileEnvKey, path)
	consumed, err = consumeInspectorProxyInfo()
	require.NoError(t, err)
	require.Equal(t, proxyInfo, *consumed)

	cleanup()
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestInspectorProxyInfoHandoffRejectsUnsafeFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix file permissions and symlinks")
	}

	t.Run("relative path", func(t *testing.T) {
		t.Setenv(inspectorProxyInfoFileEnvKey, inspectorProxyInfoFilePrefix+"relative")

		_, err := consumeInspectorProxyInfo()
		require.ErrorContains(t, err, "invalid MCP Inspector proxy configuration path")
	})

	t.Run("permissive file", func(t *testing.T) {
		file, err := os.CreateTemp("", inspectorProxyInfoFilePrefix+"*")
		require.NoError(t, err)
		path := file.Name()
		require.NoError(t, file.Close())
		t.Cleanup(func() { _ = os.Remove(path) })
		require.NoError(t, os.Chmod(path, 0o644))
		t.Setenv(inspectorProxyInfoFileEnvKey, path)

		_, err = consumeInspectorProxyInfo()
		require.ErrorContains(t, err, "want 0600")
	})

	t.Run("symlink", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "proxy-info")
		require.NoError(t, os.WriteFile(target, []byte(`{"Url":"https://example.com"}`), 0o600))
		link, err := os.CreateTemp("", inspectorProxyInfoFilePrefix+"*")
		require.NoError(t, err)
		path := link.Name()
		require.NoError(t, link.Close())
		require.NoError(t, os.Remove(path))
		require.NoError(t, os.Symlink(target, path))
		t.Cleanup(func() { _ = os.Remove(path) })
		t.Setenv(inspectorProxyInfoFileEnvKey, path)

		_, err = consumeInspectorProxyInfo()
		require.ErrorContains(t, err, "is not a regular file")
	})
}

func TestInspectorProxyInfoHandoffRejectsFileOutsideTempDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, inspectorProxyInfoFilePrefix+"outside")
	require.NoError(t, os.WriteFile(path, []byte(`{"Url":"https://example.com"}`), 0o600))
	t.Setenv(inspectorProxyInfoFileEnvKey, path)

	_, err := consumeInspectorProxyInfo()
	require.ErrorContains(t, err, "invalid MCP Inspector proxy configuration path")
}

func TestInspectorProxyInfoHandoffRejectsOversizedConfiguration(t *testing.T) {
	_, _, err := writeInspectorProxyInfo(mcpProxy.ProxyInfo{Url: strings.Repeat("x", maxInspectorProxyInfoSize)})
	require.ErrorContains(t, err, "too large")
}

func pushImage(t *testing.T, config v1.Config) string {
	t.Helper()

	server := httptest.NewServer(registry.New())
	t.Cleanup(server.Close)
	ref := strings.TrimPrefix(server.URL, "http://") + "/mcp/example:latest"
	img, err := mutate.Config(empty.Image, config)
	require.NoError(t, err)
	tag, err := name.ParseReference(ref)
	require.NoError(t, err)
	require.NoError(t, remote.Write(tag, img))

	return ref
}

func TestLaunchImageWithoutCmd(t *testing.T) {
	calls := recordFlyctl(t)
	t.Chdir(t.TempDir()) // runLaunch changes directory; restore it afterwards
	ref := pushImage(t, v1.Config{Entrypoint: []string{"node", "dist/index.js"}})
	ctx := testCommand(t, NewLaunch(), "--image", ref)

	require.NoError(t, runLaunch(ctx))
	require.Len(t, *calls, 3)
	require.Equal(t, "launch", (*calls)[0][0])
	require.Equal(t, []string{"mcp", "add"}, (*calls)[1][:2])
	require.Equal(t, "example", argAfter((*calls)[1], "--name"))
	require.Contains(t, (*calls)[1], "--config")
	require.Contains(t, (*calls)[1], "--bearer-token")
	require.Equal(t, "deploy", (*calls)[2][0])
}

func TestDeriveMCPServerName(t *testing.T) {
	for _, tc := range []struct {
		cmdParts []string
		image    string
		want     string
	}{
		{[]string{"npx", "-y", "@modelcontextprotocol/server-memory"}, "", "server-memory"},
		{[]string{"npx", "-y", "@modelcontextprotocol/server-memory@1.2.3"}, "", "server-memory"},
		{[]string{"uvx", "mcp-server-fetch"}, "", "mcp-server-fetch"},
		// An entrypoint-only image has no CMD to derive from, so the image
		// names the server instead of every such launch sharing "fly-mcp".
		{nil, "ghcr.io/acme/weather-mcp:v2", "weather-mcp"},
		{nil, "weather-mcp", "weather-mcp"},
		{nil, "acme/west.weather_mcp:latest", "west-weather-mcp"},
		{[]string{"npx", "forecast"}, "acme/other:latest", "forecast"},
		{nil, "localhost:5000/acme/weather-mcp@sha256:abc123", "weather-mcp"},
		{[]string{}, "flyio/mcp", "fly-mcp"},
		{nil, "", "fly-mcp"},
	} {
		got, _ := deriveMCPServerName(tc.cmdParts, tc.image)
		require.Equal(t, tc.want, got,
			"cmdParts=%v image=%q", tc.cmdParts, tc.image)
	}
}

func TestLaunchImagePreservesExistingClientEntry(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	config := filepath.Join(dir, "client.json")
	existing := []string{"mcp", "proxy", "--url", "https://first.invalid"}
	writeServers(t, config, "mcpServers", map[string][]string{"example": existing})
	ref := pushImage(t, v1.Config{Entrypoint: []string{"server"}})
	ctx := testCommand(t, NewLaunch(), "--image", ref, "--config", config)

	original := flyctl
	t.Cleanup(func() { flyctl = original })
	flyctl = func(args ...string) error {
		switch args[0] {
		case "launch", "secrets", "deploy":
			return nil
		case "mcp":
			require.Equal(t, "add", args[1])
			add := testCommand(t, NewAdd(), append(args[2:], "--url", "https://second.invalid")...)
			return runAdd(appconfig.WithConfig(add, &appconfig.Config{AppName: "actual-app"}))
		default:
			return fmt.Errorf("unexpected command %s", args[0])
		}
	}

	require.NoError(t, runLaunch(ctx))
	require.Equal(t, existing, entryArgs(t, config, "example"))
	require.Equal(t, "https://second.invalid", argAfter(entryArgs(t, config, "example-2"), "--url"))
}

func TestLaunchChoosesOneFreeNameAcrossSelectedClients(t *testing.T) {
	calls := recordFlyctl(t)
	t.Chdir(t.TempDir())
	ctx := testCommand(t, NewLaunch(), "--zed", "--config", "mcp.json", "npx -y @scope/weather@1")
	writeServers(t, zedPath(t), "context_servers", map[string][]string{"weather": {}})
	require.NoError(t, os.WriteFile("mcp.json", []byte(`{
        // A custom client already uses the next name.
        "mcpServers": {"weather-2": {},},
    }`), 0o600))

	require.NoError(t, runLaunch(ctx))
	require.Len(t, *calls, 3)
	require.Equal(t, "weather-3", argAfter((*calls)[1], "--name"))
	require.Contains(t, (*calls)[1], "--zed")
	require.Contains(t, (*calls)[1], "--config")
}

func TestLaunchIgnoresUnselectedClientsAndEmptyPaths(t *testing.T) {
	calls := recordFlyctl(t)
	t.Chdir(t.TempDir())
	ctx := testCommand(t, NewLaunch(), "--config", "", "--config", "client.json", "npx @org/weather")
	writeServers(t, zedPath(t), "context_servers", map[string][]string{"weather": {}})

	require.NoError(t, runLaunch(ctx))
	require.Len(t, *calls, 3)
	require.Equal(t, "weather", argAfter((*calls)[1], "--name"))
	require.NotContains(t, (*calls)[1], "--zed")
	require.NotContains(t, (*calls)[1], "")
}

func TestLaunchKeepsExplicitNames(t *testing.T) {
	for _, f := range []string{"--name", "--server"} {
		t.Run(f, func(t *testing.T) {
			calls := recordFlyctl(t)
			t.Chdir(t.TempDir())
			ctx := testCommand(t, NewLaunch(), f, "chosen", "--zed", "npx @org/weather")
			writeServers(t, zedPath(t), "context_servers", map[string][]string{"chosen": {}})

			require.NoError(t, runLaunch(ctx))
			require.Len(t, *calls, 3)
			require.Equal(t, "chosen", argAfter((*calls)[1], "--name"))
		})
	}
}

func TestLaunchKeepsPlainCommandName(t *testing.T) {
	calls := recordFlyctl(t)
	t.Chdir(t.TempDir())
	ctx := testCommand(t, NewLaunch(), "--zed", "npx weather")
	writeServers(t, zedPath(t), "context_servers", map[string][]string{"weather": {}})

	require.NoError(t, runLaunch(ctx))
	require.Len(t, *calls, 3)
	require.Equal(t, "weather", argAfter((*calls)[1], "--name"))
}

func TestLaunchChecksClientBeforeCreatingApp(t *testing.T) {
	calls := recordFlyctl(t)
	t.Chdir(t.TempDir())
	ctx := testCommand(t, NewLaunch(), "--config", "mcp.json", "npx @org/weather")
	for _, invalid := range []string{"{", "null", `{"mcpServers":[]}`} {
		require.NoError(t, os.WriteFile("mcp.json", []byte(invalid), 0o600))
		require.ErrorContains(t, runLaunch(ctx), "mcp.json")
		require.Empty(t, *calls)
	}
}

func TestLaunchWithoutClientConfiguresAuthentication(t *testing.T) {
	calls := recordFlyctl(t)
	t.Chdir(t.TempDir())
	ctx := testCommand(t, NewLaunch(), "npx server")

	require.NoError(t, runLaunch(ctx))
	require.Len(t, *calls, 3)
	require.Equal(t, "launch", (*calls)[0][0])
	require.Equal(t, []string{"mcp", "add"}, (*calls)[1][:2])
	require.Contains(t, (*calls)[1], "--config")
	require.Contains(t, (*calls)[1], "--bearer-token")
	require.Equal(t, "deploy", (*calls)[2][0])
}

func TestLaunchWithoutAuthenticationRequiresExplicitOptOut(t *testing.T) {
	calls := recordFlyctl(t)
	t.Chdir(t.TempDir())
	ctx := testCommand(t, NewLaunch(), "--bearer-token=false", "npx server")
	var logs bytes.Buffer
	ctx = logger.NewContext(ctx, logger.New(&logs, logger.Warn, false))

	require.NoError(t, runLaunch(ctx))
	require.Len(t, *calls, 2)
	require.Equal(t, "launch", (*calls)[0][0])
	require.Equal(t, "deploy", (*calls)[1][0])
	require.Contains(t, logs.String(), "without authentication")
}

func TestLaunchAuthenticationFailurePreventsDeploy(t *testing.T) {
	var calls [][]string
	original := flyctl
	flyctl = func(args ...string) error {
		calls = append(calls, args)
		if len(args) >= 2 && args[0] == "mcp" && args[1] == "add" {
			return errors.New("authentication setup failed")
		}

		return nil
	}
	t.Cleanup(func() { flyctl = original })

	t.Chdir(t.TempDir())
	ctx := testCommand(t, NewLaunch(), "npx server")

	err := runLaunch(ctx)
	require.ErrorContains(t, err, "authentication setup failed")
	require.Len(t, calls, 2)
	require.Equal(t, "launch", calls[0][0])
	require.Equal(t, []string{"mcp", "add"}, calls[1][:2])
}

func TestLaunchResolvesRelativePaths(t *testing.T) {
	calls := recordFlyctl(t)
	t.Chdir(t.TempDir())
	wd, err := os.Getwd()
	require.NoError(t, err)
	ctx := testCommand(t, NewLaunch(), "--config", "mcp.json", "--file-local", "/etc/a=local.txt", "--file-local", "/etc/b=", "npx server")

	require.NoError(t, runLaunch(ctx))
	require.Len(t, *calls, 3)
	require.Equal(t, filepath.Join(wd, "mcp.json"), argAfter((*calls)[1], "--config"))
	require.Equal(t, "/etc/a="+filepath.Join(wd, "local.txt"), argAfter((*calls)[2], "--file-local"))
	require.Contains(t, (*calls)[2], "/etc/b=")
}

// Without a terminal, the error for an unpicked client names a flag that picks
// one, and passing that flag gets past it.
func TestSelectServerAndConfigNonInteractiveHintWorks(t *testing.T) {
	for _, cmd := range []func() *cobra.Command{NewRemove, NewInspect} {
		t.Run(cmd().Name(), func(t *testing.T) {
			// testCommand gives each context a fresh HOME, so the files are
			// written after it.
			nonInteractive := func(args ...string) context.Context {
				ctx := testCommand(t, cmd(), args...)
				writeServers(t, windsurfPath(t), "mcpServers", map[string][]string{"wind-mcp": {"mcp", "proxy"}})
				writeServers(t, zedPath(t), "context_servers", map[string][]string{"zed-mcp": {"mcp", "proxy"}})
				ios, _, _, _ := iostreams.Test()

				return iostreams.NewContext(ctx, ios)
			}

			_, _, err := SelectServerAndConfig(nonInteractive(), false)
			require.True(t, prompt.IsNonInteractive(err), err)
			require.ErrorContains(t, err, "pass one client flag, such as --claude or --cursor")

			server, paths, err := SelectServerAndConfig(nonInteractive("--zed"), false)
			require.NoError(t, err)
			require.Equal(t, "zed-mcp", server)
			require.Len(t, paths, 1)
			require.Equal(t, zedPath(t), paths[0].Path)
		})
	}
}

// fly mcp proxy accepts -u/-p and --flag=value, so an entry written that way
// (by hand, or by another tool) must give fly mcp inspect the same credentials.
func TestInspectReadsCredentialsInAnyFlagForm(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("npx is faked with a shell script")
	}

	cases := map[string][]string{
		"shorthand":          {"-u", "bob", "-p", "s3cret"},
		"long with equals":   {"--user=bob", "--password=s3cret"},
		"short with equals":  {"-u=bob", "-p=s3cret"},
		"short attached":     {"-ubob", "-ps3cret"},
		"last occurrence":    {"--user=first", "--password", "old", "-ubob", "-ps3cret"},
		"flag-like instance": {"--user", "bob", "--password", "s3cret", "--instance", "-unrelated"},
	}

	for name, credentials := range cases {
		t.Run(name, func(t *testing.T) {
			bin := t.TempDir()
			proxyInfoOut := filepath.Join(bin, "proxy-info")
			script := fmt.Appendf(nil, "#!/bin/sh\nfor arg in \"$@\"; do case \"$arg\" in %s=*) cp \"${arg#*=}\" '%s';; esac; done\n", inspectorProxyInfoFileEnvKey, proxyInfoOut)
			require.NoError(t, os.WriteFile(filepath.Join(bin, "npx"), script, 0o755))
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

			ctx := testCommand(t, NewInspect(), "--zed", "--server", "my-mcp")
			writeServers(t, zedPath(t), "context_servers", map[string][]string{
				"my-mcp": append([]string{"mcp", "proxy", "--url", "https://my-mcp.fly.dev"}, credentials...),
			})

			require.NoError(t, runInspect(ctx))
			data, err := os.ReadFile(proxyInfoOut)
			require.NoError(t, err)
			var proxyInfo mcpProxy.ProxyInfo
			require.NoError(t, json.Unmarshal(data, &proxyInfo))
			require.Equal(t, "bob", proxyInfo.User)
			require.Equal(t, "s3cret", proxyInfo.Password)
		})
	}
}

func TestProxyEntryParsesValuesAsProxyFlags(t *testing.T) {
	for _, tc := range []struct {
		args           []any
		user, password string
	}{
		{[]any{"--user", "blue", "--password", "-umber"}, "blue", "-umber"},
		{[]any{"--password", "paint", "-u", "-purple"}, "-purple", "paint"},
		{[]any{"-ublue", "-p", "--user=orange"}, "blue", "--user=orange"},
		{[]any{"-iublue", "-ppaint", "--"}, "blue", "paint"},
		{[]any{"--user=blue", "-p="}, "blue", "="},
		{[]any{"--user=blue", "-ppaint", "--password="}, "blue", ""},
	} {
		info, err := mcpProxyInfoFromEntry(map[string]any{"args": append([]any{"mcp", "proxy"}, tc.args...)})
		require.NoError(t, err)
		require.Equal(t, tc.user, info.User)
		require.Equal(t, tc.password, info.Password)
	}
}

func TestInspectSelectsCustomClientFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "client,local.json")
	ctx := testCommand(t, NewInspect(), "--server", "example", "--config", path)
	writeServers(t, zedPath(t), "context_servers", map[string][]string{"example": {"mcp", "proxy", "--url", "https://other.invalid"}})
	writeServers(t, path, "mcpServers", map[string][]string{"example": {"mcp", "proxy", "--url=https://example.invalid", "-ublue", "-p", "--bearer-token", "--ping"}})

	require.Empty(t, flag.GetAppConfigFilePath(ctx))
	server, paths, err := selectInspectServer(ctx)
	require.NoError(t, err)
	require.Len(t, paths, 1)
	require.Equal(t, path, paths[0].Path)
	entry, err := readServerEntry(paths[0], server)
	require.NoError(t, err)
	info, err := mcpProxyInfoFromEntry(entry)
	require.NoError(t, err)
	require.Equal(t, "https://example.invalid", info.Url)
	require.Equal(t, "blue", info.User)
	require.Equal(t, "--bearer-token", info.Password)
	require.Empty(t, info.BearerToken)
}

func TestProxyFlagsOnlyApplyToProxyEntries(t *testing.T) {
	for _, args := range [][]any{
		{"-u", "bridge.py", "--url", "https://example.invalid"},
		{"bridge.py", "--timeout", "30s", "--url", "https://example.invalid"},
	} {
		info, err := mcpProxyInfoFromEntry(map[string]any{"command": "python3", "args": args})
		require.NoError(t, err)
		require.Empty(t, info.User)
		require.Equal(t, "https://example.invalid", info.Url)
	}

	info, err := mcpProxyInfoFromEntry(map[string]any{
		"command": "/opt/bin/renamed",
		"args":    []any{"--debug", "mcp", "proxy", "-ublue", "-ppaint"},
	})
	require.NoError(t, err)
	require.Equal(t, "blue", info.User)
	require.Equal(t, "paint", info.Password)
}

func TestProxyEntryParseErrorsOmitStoredArguments(t *testing.T) {
	_, err := mcpProxyInfoFromEntry(map[string]any{"args": []any{"mcp", "proxy", "--timeout", "private-value"}})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private-value")
}

func TestProxyTimeoutUnits(t *testing.T) {
	for _, input := range []string{"120", "2m"} {
		for _, cmd := range []*cobra.Command{NewProxy(), NewInspect()} {
			require.NoError(t, cmd.ParseFlags([]string{"--timeout", input}))
			require.Equal(t, 120, getInfo(flag.NewContext(t.Context(), cmd.Flags())).Timeout)
		}
	}
}
