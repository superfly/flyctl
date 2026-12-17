package mcp

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestWindowsClaudeConfigPaths(t *testing.T) {
	const name = "claude_desktop_config.json"
	home := t.TempDir()
	classic := filepath.Join(home, "AppData", "Roaming", "Claude", name)
	local := filepath.Join(home, "Local [redirected]")
	packaged := func(root, family string) string {
		return filepath.Join(root, "Packages", family, "LocalCache", "Roaming", "Claude", name)
	}
	msix := packaged(local, "Claude_pzs8sxrjxfjjc")
	store := filepath.Join(local, "Claude-Data", "anthropicpbc.claude_fnn82j28hfe8t", name)
	fallback := packaged(filepath.Join(home, "AppData", "Local"), "Claude_pzs8sxrjxfjjc")
	check := func(root, want string) {
		t.Helper()
		got, err := windowsClaudeTarget(home, root, classic)
		if want == "" {
			require.ErrorContains(t, err, "--config")
			return
		}
		require.NoError(t, err)
		require.Equal(t, want, got)
	}

	check(local, classic)
	writeServers(t, packaged(local, "Claude_otherpublisher"), "mcpServers", nil)
	check(local, classic)
	require.NoError(t, os.MkdirAll(filepath.Dir(msix), 0o700))
	check(local, msix)
	writeServers(t, fallback, "mcpServers", nil)
	check("", fallback)
	check(local, "")
	require.NoError(t, os.Remove(fallback))
	writeServers(t, store, "mcpServers", nil)
	check(local, store)
	writeServers(t, fallback, "mcpServers", nil)
	check(local, "")
	writeServers(t, classic, "mcpServers", nil)
	check("", "")
}

func TestUpdateConfigRejectsNull(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(path, []byte("null"), 0o600))
	require.ErrorContains(t, UpdateConfig(t.Context(), path, "mcpServers", "demo", "flyctl", nil), "expected a JSON object")
}

func TestWindowsClaudeCommands(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows client paths")
	}
	home := t.TempDir()
	local := filepath.Join(home, "Local [redirected]")
	classic := filepath.Join(home, "AppData", "Roaming", "Claude", "claude_desktop_config.json")
	packaged := filepath.Join(local, "Packages", "Claude_pzs8sxrjxfjjc", "LocalCache", "Roaming", "Claude", "claude_desktop_config.json")
	// Run each command against the same temporary installation.
	command := func(cmd *cobra.Command, args ...string) context.Context {
		ctx := testCommand(t, cmd, args...)
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("LOCALAPPDATA", local)

		return ctx
	}
	calls := recordFlyctl(t)
	writeServers(t, packaged, "mcpServers", map[string][]string{"weather": {"mcp", "server"}})
	add := command(NewAdd(), "--claude", "--url", "https://example.invalid", "--bearer-token=false")
	require.NoError(t, runAdd(appconfig.WithConfig(add, &appconfig.Config{AppName: "demo"})))
	require.Contains(t, entryArgs(t, packaged, "demo"), "https://example.invalid")
	require.Equal(t, []string{"mcp", "server"}, entryArgs(t, packaged, "weather"))
	require.NoFileExists(t, classic)

	remove := command(NewRemove(), "--server", "demo", "--config", packaged)
	require.NoError(t, runRemove(remove))
	require.NotContains(t, configServers(t, packaged, "mcpServers"), "demo")
	require.NoError(t, runAdd(appconfig.WithConfig(add, &appconfig.Config{AppName: "demo"})))

	writeServers(t, classic, "mcpServers", map[string][]string{"old": {"mcp", "server"}})
	list := command(newList(), "--claude", "--json")
	listed, err := captureListStdout(func() error { return runList(list) })
	require.NoError(t, err)
	require.Contains(t, listed, "\"demo\"")
	require.Contains(t, listed, "\"old\"")

	migrate := command(newMigrate(), "--agent", "claude", "--dry-run")
	streams, _, out, _ := iostreams.Test()
	require.NoError(t, runMigrate(iostreams.NewContext(migrate, streams)))
	require.Contains(t, out.String(), "weather")
	require.Contains(t, out.String(), "old")

	add = command(NewAdd(), "--claude", "--url", "https://example.invalid")
	require.ErrorContains(t, runAdd(appconfig.WithConfig(add, &appconfig.Config{AppName: "blocked"})), "--config")
	launch := command(NewLaunch(), "--claude", "npx @org/weather")
	require.ErrorContains(t, runLaunch(launch), "--config")
	destroy := command(NewDestroy(), "--claude", "--server", "demo", "--yes")
	require.ErrorContains(t, runDestroy(appconfig.WithName(destroy, "demo")), "--config")
	require.Empty(t, *calls)

	remove = command(NewRemove(), "--server", "demo", "--config", packaged)
	require.NoError(t, runRemove(remove))
	require.NotContains(t, configServers(t, packaged, "mcpServers"), "demo")
	require.Equal(t, []string{"mcp", "server"}, entryArgs(t, classic, "old"))

	// The explicitly selected file is empty. No built-in client should
	// supply an app that could be destroyed in its place.
	for _, file := range []string{packaged, filepath.Join(home, "custom.json")} {
		writeServers(t, file, "mcpServers", nil)
		destroy = command(NewDestroy(), "--config", file, "--server", "demo", "--yes")
		writeServers(t, zedPath(t), "context_servers", map[string][]string{"demo": {"mcp", "proxy", "--url", "https://other.fly.dev"}})
		destroy = flapsutil.NewContextWithClient(destroy, &mock.FlapsClient{
			GetAppFunc: func(context.Context, string) (*flaps.App, error) {
				t.Fatal("unexpected app lookup")

				return nil, nil
			},
		})
		require.ErrorContains(t, runDestroy(destroy), "Error finding MCP server configuration")
	}
	require.Empty(t, *calls)

	require.NoError(t, os.Remove(classic))
	require.NoError(t, os.WriteFile(packaged, []byte("null"), 0o600))
	invalid := command(NewAdd(), "--claude", "--url", "https://example.invalid")
	require.ErrorContains(t, runAdd(appconfig.WithConfig(invalid, &appconfig.Config{AppName: "demo"})), packaged)
	require.ErrorContains(t, runLaunch(command(NewLaunch(), "--config", packaged, "--server", "demo", "npx weather")), packaged)
	require.Empty(t, *calls)

	// Both child commands must receive the exact path checked up front.
	t.Chdir(t.TempDir())
	writeServers(t, packaged, "mcpServers", map[string][]string{"weather": {"mcp", "server"}})
	require.NoError(t, runLaunch(command(NewLaunch(), "--claude", "npx @org/weather")))
	require.Len(t, *calls, 3)
	require.Equal(t, "weather-2", argAfter((*calls)[1], "--name"))
	require.Equal(t, packaged, argAfter((*calls)[1], "--config"))
	require.NotContains(t, (*calls)[1], "--claude")

	destroy = command(NewDestroy(), "--claude", "--server", "weather", "--yes")
	checks := 0
	destroy = flapsutil.NewContextWithClient(destroy, &mock.FlapsClient{
		GetAppFunc: func(context.Context, string) (*flaps.App, error) {
			checks++
			if checks == 1 {
				return &flaps.App{Name: "demo"}, nil
			}

			return nil, flaps.ErrFlapsNotFound
		},
	})
	require.NoError(t, runDestroy(appconfig.WithName(destroy, "demo")))
	require.Len(t, *calls, 5)
	require.Equal(t, []string{"mcp", "remove", "--config", packaged, "--server", "weather"}, (*calls)[4])
}
