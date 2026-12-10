package mcp

import (
	"context"
	"encoding/json"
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
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/prompt"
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

// configServerNames returns the server names under key in the config at path.
func configServerNames(t *testing.T, path, key string) []string {
	t.Helper()

	data, err := os.ReadFile(path)
	require.NoError(t, err)

	var parsed map[string]map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &parsed))

	var names []string
	for name := range parsed[key] {
		names = append(names, name)
	}
	slices.Sort(names)

	return names
}

func argAfter(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}

	return ""
}

func TestAddWithoutClientLeavesSecretsAlone(t *testing.T) {
	calls := recordFlyctl(t)
	ctx := testCommand(t, NewAdd(), "--url", "https://my-mcp.fly.dev")
	ctx = appconfig.WithConfig(ctx, &appconfig.Config{AppName: "my-mcp"})

	require.ErrorContains(t, runAdd(ctx), "no configuration paths found")
	require.Empty(t, *calls)
}

func TestAddWritesGivenPassword(t *testing.T) {
	recordFlyctl(t)
	config := filepath.Join(t.TempDir(), "mcp.json")
	ctx := testCommand(t, NewAdd(), "--url", "https://my-mcp.fly.dev", "--config", config, "--user", "bob", "--password", "s3cret")
	ctx = appconfig.WithConfig(ctx, &appconfig.Config{AppName: "my-mcp"})

	require.NoError(t, runAdd(ctx))
	args := entryArgs(t, config, "my-mcp")
	require.Equal(t, "bob", argAfter(args, "--user"))
	require.Equal(t, "s3cret", argAfter(args, "--password"))
}

// releaseClient answers the query for an app's released configuration.
type releaseClient struct{}

func (releaseClient) MakeRequest(_ context.Context, _ *genq.Request, resp *genq.Response) error {
	return json.Unmarshal([]byte(`{"app":{"currentReleaseUnprocessed":{"configDefinition":{"app":"other"}}}}`), resp.Data)
}

func TestAddAppFlagWinsOverAppConfig(t *testing.T) {
	for _, tc := range []struct{ flag, want string }{
		{"other", "other"},
		{"web", "web"},
		{"", "web"},
	} {
		t.Run("app="+tc.flag, func(t *testing.T) {
			calls := recordFlyctl(t)
			config := filepath.Join(t.TempDir(), "mcp.json")
			args := []string{"--flycast", "--config", config}
			if tc.flag != "" {
				args = append(args, "--app", tc.flag)
			}
			ctx := testCommand(t, NewAdd(), args...)
			ctx = appconfig.WithConfig(ctx, &appconfig.Config{AppName: "web"})
			ctx = appconfig.WithName(ctx, tc.want)
			ctx = flyutil.NewContextWithClient(ctx, &mock.Client{GenqClientFunc: func() genq.Client { return releaseClient{} }})

			require.NoError(t, runAdd(ctx))
			require.Len(t, *calls, 1)
			require.Equal(t, tc.want, argAfter((*calls)[0], "--app"))
			require.Equal(t, "http://"+tc.want+".flycast/", argAfter(entryArgs(t, config, tc.want), "--url"))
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
	require.NoError(t, os.WriteFile(filepath.Join(bin, "npx"), fmt.Appendf(nil, "#!/bin/sh\nprintf '%%s\\n' \"$@\" > '%s'\n", out), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx := testCommand(t, NewInspect(), "--zed", "--server", "my-mcp")
	writeServers(t, zedPath(t), "context_servers", map[string][]string{
		"my-mcp": {"mcp", "proxy", "--url", "https://my-mcp.fly.dev", "--user", "bob", "--password", "s3cret"},
	})

	require.NoError(t, runInspect(ctx))
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	args := strings.Split(string(data), "\n")
	require.Equal(t, "https://my-mcp.fly.dev", argAfter(args, "--url"))
	require.Equal(t, "bob", argAfter(args, "--user"))
	require.Equal(t, "s3cret", argAfter(args, "--password"))

	// `fly mcp list` prints what configExtract returns.
	entry, err := configExtract(ConfigPath{Path: zedPath(t), ConfigName: "context_servers"}, "my-mcp")
	require.NoError(t, err)
	require.NotContains(t, entry, "password")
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
	require.Len(t, *calls, 2)
	require.Equal(t, "launch", (*calls)[0][0])
	require.Equal(t, "deploy", (*calls)[1][0])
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

// claudePath is where ListConfigPaths looks for Claude's configuration.
func claudePath(t *testing.T) string {
	t.Helper()

	home, err := os.UserHomeDir()
	require.NoError(t, err)

	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "Claude", "claude_desktop_config.json")
	case "windows":
		return filepath.Join(home, "AppData", "Roaming", "Claude", "claude_desktop_config.json")
	default:
		return filepath.Join(home, ".config", "Claude", "claude_desktop_config.json")
	}
}

func destroyCalls(calls [][]string) [][]string {
	var out [][]string
	for _, c := range calls {
		if len(c) >= 2 && c[0] == "apps" && c[1] == "destroy" {
			out = append(out, c)
		}
	}

	return out
}

func withFlaps(ctx context.Context, gone map[string]bool) context.Context {
	return flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{GetAppFunc: func(_ context.Context, name string) (*flaps.App, error) {
		if gone[name] {
			return nil, fmt.Errorf("app %s not found", name)
		}

		return &flaps.App{Name: name}, nil
	}})
}

// recordDestroyFlyctl records flyctl calls and marks destroyed apps gone.
func recordDestroyFlyctl(t *testing.T) (calls *[][]string, gone map[string]bool) {
	t.Helper()
	gone = map[string]bool{}
	calls = recordFlyctl(t)
	original := flyctl
	flyctl = func(args ...string) error {
		*calls = append(*calls, args)
		if len(args) >= 3 && args[0] == "apps" && args[1] == "destroy" {
			gone[args[2]] = true
		}
		return nil
	}
	t.Cleanup(func() { flyctl = original })
	return calls, gone
}

func TestDestroyAmbiguousServerErrorsBeforeDestroy(t *testing.T) {
	calls, gone := recordDestroyFlyctl(t)
	ctx := testCommand(t, NewDestroy(), "--yes", "--server", "shared")
	ios, _, _, _ := iostreams.Test()
	ctx = iostreams.NewContext(ctx, ios)
	writeServers(t, claudePath(t), "mcpServers", map[string][]string{"shared": {"mcp", "proxy", "--url", "https://app-one.fly.dev"}})
	writeServers(t, windsurfPath(t), "mcpServers", map[string][]string{"shared": {"mcp", "proxy", "--url", "https://app-two.fly.dev"}})
	ctx = withFlaps(ctx, gone)

	err := runDestroy(ctx)
	require.Error(t, err)
	require.Contains(t, err.Error(), "app-one")
	require.Contains(t, err.Error(), "app-two")
	require.Empty(t, destroyCalls(*calls), "must error before any destroy call: %v", *calls)
	require.Empty(t, *calls)
}

func TestDestroyResolvesOnlyContainingConfig(t *testing.T) {
	calls, gone := recordDestroyFlyctl(t)
	ctx := testCommand(t, NewDestroy(), "--yes", "--server", "only-zed")
	ios, _, _, _ := iostreams.Test()
	ctx = iostreams.NewContext(ctx, ios)
	// Claude file exists but has no such server; only Zed contains it.
	writeServers(t, claudePath(t), "mcpServers", map[string][]string{"other": {"mcp", "proxy", "--url", "https://other-app.fly.dev"}})
	writeServers(t, zedPath(t), "context_servers", map[string][]string{"only-zed": {"mcp", "proxy", "--url", "https://zed-app.fly.dev"}})
	ctx = withFlaps(ctx, gone)

	require.NoError(t, runDestroy(ctx))
	d := destroyCalls(*calls)
	require.Len(t, d, 1)
	require.Equal(t, "zed-app", d[0][2])
	// Post-destroy removal is in-process on the real files: entry gone from
	// the resolved (Zed) file only, other file untouched, and no
	// `fly mcp remove` subprocess (which would re-prompt with >=2 configs).
	require.Equal(t, []string{"other"}, configServerNames(t, claudePath(t), "mcpServers"))
	require.Empty(t, configServerNames(t, zedPath(t), "context_servers"))
	for _, c := range *calls {
		if len(c) >= 2 {
			require.NotEqual(t, []string{"mcp", "remove"}, c[:2])
		}
	}
}

// TestDestroyRemovesOnlyFromResolvedFileWithMultipleServerConfigs is the
// B1 regression test: >=2 server-bearing configs, non-interactive ctx.
// The old shell-out `fly mcp remove --config <path>` re-expanded to all
// clients and failed here after destroy; in-process removeConfig must
// remove the entry from the single resolving file and leave the other
// file byte-identical.
func TestDestroyRemovesOnlyFromResolvedFileWithMultipleServerConfigs(t *testing.T) {
	calls, gone := recordDestroyFlyctl(t)
	ctx := testCommand(t, NewDestroy(), "--yes", "--server", "only-zed")
	ios, _, _, _ := iostreams.Test()
	ctx = iostreams.NewContext(ctx, ios)
	// Two server-bearing configs; only Zed contains the named server.
	writeServers(t, claudePath(t), "mcpServers", map[string][]string{"claude-srv": {"mcp", "proxy", "--url", "https://claude-app.fly.dev"}})
	writeServers(t, zedPath(t), "context_servers", map[string][]string{"only-zed": {"mcp", "proxy", "--url", "https://zed-app.fly.dev"}, "zed-other": {"mcp", "proxy", "--url", "https://zed-other.fly.dev"}})
	claudeBefore, err := os.ReadFile(claudePath(t))
	require.NoError(t, err)
	ctx = withFlaps(ctx, gone)

	require.NoError(t, runDestroy(ctx))

	d := destroyCalls(*calls)
	require.Len(t, d, 1)
	require.Equal(t, "zed-app", d[0][2])
	// Real remove path: entry removed from Zed file only (sibling kept),
	// Claude file untouched byte-for-byte, no remove subprocess, no prompt
	// (non-interactive ctx would have errored on any re-selection).
	require.Equal(t, []string{"zed-other"}, configServerNames(t, zedPath(t), "context_servers"))
	claudeAfter, err := os.ReadFile(claudePath(t))
	require.NoError(t, err)
	require.Equal(t, claudeBefore, claudeAfter)
	for _, c := range *calls {
		if len(c) >= 2 {
			require.NotEqual(t, []string{"mcp", "remove"}, c[:2])
		}
	}
}

func TestDestroySameAppInTwoFilesIsNotAmbiguous(t *testing.T) {
	calls, gone := recordDestroyFlyctl(t)
	ctx := testCommand(t, NewDestroy(), "--yes", "--server", "shared")
	ios, _, _, _ := iostreams.Test()
	ctx = iostreams.NewContext(ctx, ios)
	writeServers(t, claudePath(t), "mcpServers", map[string][]string{"shared": {"mcp", "proxy", "--url", "https://same-app.fly.dev"}})
	writeServers(t, windsurfPath(t), "mcpServers", map[string][]string{"shared": {"mcp", "proxy", "--url", "https://same-app.fly.dev"}})
	ctx = withFlaps(ctx, gone)

	require.NoError(t, runDestroy(ctx))
	d := destroyCalls(*calls)
	require.Len(t, d, 1)
	require.Equal(t, "same-app", d[0][2])
	// Entry removed in-process from the first containing file only.
	require.Empty(t, configServerNames(t, claudePath(t), "mcpServers"))
	require.Equal(t, []string{"shared"}, configServerNames(t, windsurfPath(t), "mcpServers"))
}
