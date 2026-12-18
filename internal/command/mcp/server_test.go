package mcp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	mcpGo "github.com/mark3labs/mcp-go/mcp"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
	mcpServer "github.com/superfly/flyctl/internal/command/mcp/server"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flag/flagnames"
)

func TestServerPolicyFlags(t *testing.T) {
	for _, test := range []struct {
		name     string
		args     []string
		want     serverPolicy
		wantArgs []string
		wantErr  string
	}{
		{name: "legacy", want: serverPolicyLegacy},
		{name: "read-only", args: []string{"--read-only"}, want: serverPolicyReadOnly, wantArgs: []string{"--read-only"}},
		{name: "allow-write", args: []string{"--allow-write"}, want: serverPolicyAllowWrite, wantArgs: []string{"--allow-write"}},
		{name: "conflict", args: []string{"--read-only", "--allow-write"}, wantErr: "cannot be used together"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := testCommand(t, newServer(), test.args...)
			got, err := selectedServerPolicy(ctx)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)

				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
			assert.Equal(t, test.wantArgs, serverPolicyArgs(got))
		})
	}
}

func TestLocalServerRemainsCallableButHidden(t *testing.T) {
	cmd := newServer()

	require.NotNil(t, cmd.RunE)
	require.True(t, cmd.Hidden)
	require.NotNil(t, cmd.Flags().Lookup("read-only"))
	require.NotNil(t, cmd.Flags().Lookup("allow-write"))
}

func TestLocalServerMigrationWarning(t *testing.T) {
	for _, test := range []struct {
		name   string
		policy serverPolicy
		legacy bool
	}{
		{name: "read-only", policy: serverPolicyReadOnly},
		{name: "allow-write", policy: serverPolicyAllowWrite},
		{name: "legacy", policy: serverPolicyLegacy, legacy: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			warning := localServerMigrationWarning(test.policy)
			require.Contains(t, warning, "fly mcp migrate")
			require.Contains(t, warning, "supported clients")
			require.Contains(t, warning, "remove or disable this local entry")
			require.Contains(t, warning, "after confirming")
			require.Contains(t, warning, "hosted Fly MCP server")
			require.Equal(t, test.legacy, strings.Contains(warning, "exposes mutating tools"))
		})
	}
}

func TestLocalServerEmitsMigrationWarningOnlyOnStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("temporarily replacing process stdio is not supported on Windows")
	}

	stdin, stdinWriter, err := os.Pipe()
	require.NoError(t, err)
	require.NoError(t, stdinWriter.Close())
	stdoutReader, stdout, err := os.Pipe()
	require.NoError(t, err)
	stderrReader, stderr, err := os.Pipe()
	require.NoError(t, err)
	originalStdin, originalStdout, originalStderr := os.Stdin, os.Stdout, os.Stderr
	os.Stdin, os.Stdout, os.Stderr = stdin, stdout, stderr
	t.Cleanup(func() {
		os.Stdin, os.Stdout, os.Stderr = originalStdin, originalStdout, originalStderr
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		_ = stdoutReader.Close()
		_ = stderrReader.Close()
	})

	ctx := testCommand(t, newServer(), "--read-only")
	require.NoError(t, runServer(ctx))
	require.NoError(t, stdout.Close())
	require.NoError(t, stderr.Close())
	stdoutData, err := io.ReadAll(stdoutReader)
	require.NoError(t, err)
	stderrData, err := io.ReadAll(stderrReader)
	require.NoError(t, err)

	require.Empty(t, stdoutData)
	require.Contains(t, string(stderrData), "fly mcp migrate")
	require.Contains(t, string(stderrData), "supported clients")
	require.Contains(t, string(stderrData), "remove or disable this local entry")
	require.Contains(t, string(stderrData), "after confirming")
	require.Contains(t, string(stderrData), "Starting flyctl MCP server")
}

func TestServerInspectorPolicy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("npx is faked with a shell script")
	}

	for _, test := range []struct {
		name string
		args []string
		want []string
	}{
		{name: "default", want: []string{"mcp", "server", "--read-only"}},
		{name: "allow-write", args: []string{"--allow-write"}, want: []string{"mcp", "server", "--allow-write"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			bin := t.TempDir()
			out := filepath.Join(bin, "args")
			script := fmt.Appendf(nil, "#!/bin/sh\nprintf '%%s\\n' \"$@\" > '%s'\n", out)
			require.NoError(t, os.WriteFile(filepath.Join(bin, "npx"), script, 0o755))
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			args := append([]string{"--inspector"}, test.args...)
			ctx := testCommand(t, newServer(), args...)

			require.NoError(t, runServer(ctx))
			data, err := os.ReadFile(out)
			require.NoError(t, err)
			inspectorArgs := strings.Split(strings.TrimSpace(string(data)), "\n")
			require.Equal(t, "@modelcontextprotocol/inspector@latest", inspectorArgs[0])
			require.Equal(t, test.want, inspectorArgs[len(inspectorArgs)-len(test.want):])
		})
	}
}

func TestServerInspectorArgsPreserveExplicitPolicy(t *testing.T) {
	for _, test := range []struct {
		name   string
		policy serverPolicy
		port   int
		stream bool
		sse    bool
		want   []string
	}{
		{name: "stdio default", policy: serverPolicyLegacy, want: []string{"mcp", "server", "--read-only"}},
		{name: "stdio read-only", policy: serverPolicyReadOnly, want: []string{"mcp", "server", "--read-only"}},
		{name: "stdio allow-write", policy: serverPolicyAllowWrite, want: []string{"mcp", "server", "--allow-write"}},
		{name: "stream default", policy: serverPolicyLegacy, port: 4321, stream: true, want: []string{"mcp", "server", "--port", "4321", "--stream", "--read-only"}},
		{name: "sse allow-write", policy: serverPolicyAllowWrite, port: 4321, sse: true, want: []string{"mcp", "server", "--port", "4321", "--sse", "--allow-write"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, inspectorServerArgs(test.policy, test.port, test.stream, test.sse))
		})
	}
}

func TestServerHTTPFlagsRemainAcceptedWithDeprecationWarnings(t *testing.T) {
	for _, test := range []struct {
		name  string
		args  []string
		flags []string
	}{
		{name: "stream", args: []string{"--stream"}, flags: []string{"stream"}},
		{name: "sse", args: []string{"--sse"}, flags: []string{"sse"}},
		{name: "port and bind", args: []string{"--port", "4321", "--bind-addr", "127.0.0.2"}, flags: []string{"port", "bind-addr"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := newServer()
			var stderr bytes.Buffer
			cmd.Flags().SetOutput(&stderr)

			require.NoError(t, cmd.Flags().Parse(test.args))
			for _, name := range test.flags {
				f := cmd.Flags().Lookup(name)
				require.True(t, f.Changed)
				require.NotEmpty(t, f.Deprecated)
				require.NotContains(t, cmd.Flags().FlagUsages(), "--"+name)
				require.Contains(t, stderr.String(), fmt.Sprintf("Flag --%s has been deprecated", name))
			}
		})
	}
}

func TestProxyHTTPFlagsRemainSupported(t *testing.T) {
	cmd := NewProxy()
	for _, name := range []string{"stream", "sse", flagnames.BindAddr} {
		f := cmd.Flags().Lookup(name)
		require.NotNil(t, f)
		assert.Empty(t, f.Deprecated)
		assert.Contains(t, cmd.Flags().FlagUsages(), "--"+name)
	}
}

func TestCommandRegistryAccessPolicy(t *testing.T) {
	full, err := commandsForPolicy(serverPolicyLegacy)
	require.NoError(t, err)
	require.Len(t, full, 65)

	explicitWrite, err := commandsForPolicy(serverPolicyAllowWrite)
	require.NoError(t, err)
	assert.Equal(t, commandNames(full), commandNames(explicitWrite))

	readOnly, err := commandsForPolicy(serverPolicyReadOnly)
	require.NoError(t, err)
	require.Len(t, readOnly, 24)
	assert.ElementsMatch(t, []string{
		"fly-apps-list",
		"fly-apps-releases",
		"fly-certs-list",
		"fly-ips-list",
		"fly-ips-private",
		"fly-logs",
		"fly-machine-egress-ip-list",
		"fly-machine-leases-view",
		"fly-machine-list",
		"fly-machine-status",
		"fly-orgs-list",
		"fly-orgs-show",
		"fly-pages-analytics",
		"fly-pages-sites-list",
		"fly-pages-sites-show",
		"fly-pages-usage",
		"fly-platform-regions",
		"fly-platform-status",
		"fly-platform-vm-sizes",
		"fly-secrets-list",
		"fly-status",
		"fly-volumes-list",
		"fly-volumes-show",
		"fly-volumes-snapshots-list",
	}, commandNames(readOnly))
	for _, cmd := range readOnly {
		assert.Equal(t, mcpServer.ToolAccessReadOnly, cmd.Access, cmd.ToolName)
	}

	for _, cmd := range full {
		tool := mcpGo.NewTool(cmd.ToolName, toolAccessOptions(cmd.Access)...)
		require.NotNil(t, tool.Annotations.ReadOnlyHint, cmd.ToolName)
		if cmd.Access == mcpServer.ToolAccessReadOnly {
			assert.True(t, *tool.Annotations.ReadOnlyHint, cmd.ToolName)
			require.NotNil(t, tool.Annotations.DestructiveHint, cmd.ToolName)
			assert.False(t, *tool.Annotations.DestructiveHint, cmd.ToolName)
		} else {
			assert.False(t, *tool.Annotations.ReadOnlyHint, cmd.ToolName)
		}
	}
}

func TestServerConfigPreservesExplicitPolicy(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		want []string
	}{
		{name: "default", want: []string{"mcp", "server", "--read-only"}},
		{name: "read-only", args: []string{"--read-only"}, want: []string{"mcp", "server", "--read-only"}},
		{name: "allow-write", args: []string{"--allow-write"}, want: []string{"mcp", "server", "--allow-write"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mcp.json")
			args := append(append([]string{}, test.args...), "--config", path)
			ctx := testCommand(t, newServer(), args...)
			require.NoError(t, runServer(ctx))
			assert.Equal(t, test.want, entryArgs(t, path, "flyctl"))
		})
	}
}

func TestServerConfigPreservesExistingPolicyByDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	writeServers(t, path, "mcpServers", map[string][]string{
		"flyctl": {"mcp", "server"},
	})
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	ctx := testCommand(t, newServer(), "--config", path)

	require.NoError(t, runServer(ctx))
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestServerConfigDoesNotReplaceUnreadableConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not meaningful on windows")
	}

	path := filepath.Join(t.TempDir(), "mcp.json")
	contents := []byte(`{"mcpServers":{"flyctl":{"command":"flyctl","args":["mcp","server"]}},"unrelated":true}`)
	require.NoError(t, os.WriteFile(path, contents, 0o600))
	require.NoError(t, os.Chmod(path, 0))
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	ctx := testCommand(t, newServer(), "--config", path)

	require.ErrorContains(t, runServer(ctx), "failed to read existing configuration")
	require.NoError(t, os.Chmod(path, 0o600))
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, contents, after)
}

func TestServerConfigExplicitPolicyReplacesExistingPolicy(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		want []string
	}{
		{name: "read-only", args: []string{"--read-only"}, want: []string{"mcp", "server", "--read-only"}},
		{name: "allow-write", args: []string{"--allow-write"}, want: []string{"mcp", "server", "--allow-write"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mcp.json")
			writeServers(t, path, "mcpServers", map[string][]string{
				"flyctl": {"mcp", "server"},
			})
			args := append(append([]string{}, test.args...), "--config", path)
			ctx := testCommand(t, newServer(), args...)

			require.NoError(t, runServer(ctx))
			assert.Equal(t, test.want, entryArgs(t, path, "flyctl"))
		})
	}
}

func TestServerConfigDefaultAddsNamedEntry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	writeServers(t, path, "mcpServers", map[string][]string{
		"other": {"mcp", "server"},
	})
	ctx := testCommand(t, newServer(), "--server", "local-fly", "--config", path)

	require.NoError(t, runServer(ctx))
	assert.Equal(t, []string{"mcp", "server", "--read-only"}, entryArgs(t, path, "local-fly"))
	assert.Equal(t, []string{"mcp", "server"}, entryArgs(t, path, "other"))
}

func TestServerConfigRejectsHTTPPolicyThatCannotBeStored(t *testing.T) {
	for _, transport := range []string{"--stream", "--sse"} {
		t.Run(transport, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mcp.json")
			ctx := testCommand(t, newServer(), transport, "--read-only", "--config", path)

			require.ErrorContains(t, runServer(ctx), "cannot be stored in an HTTP proxy config")
			require.NoFileExists(t, path)
		})
	}
}

func TestServerHTTPConfigKeepsProxyEntry(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		want []string
	}{
		{name: "stream", args: []string{"--stream"}, want: localProxyArgs(8080, true)},
		{name: "sse", args: []string{"--sse"}, want: localProxyArgs(8080, false)},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mcp.json")
			args := append(append([]string{}, test.args...), "--config", path)
			ctx := testCommand(t, newServer(), args...)

			require.NoError(t, runServer(ctx))
			assert.Equal(t, test.want, entryArgs(t, path, "flyctl"))
		})
	}
}

func TestServerConfigReportsUpdateFailure(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(parent, nil, 0o600))
	path := filepath.Join(parent, "mcp.json")
	ctx := testCommand(t, newServer(), "--read-only", "--config", path)

	require.ErrorContains(t, runServer(ctx), "failed to update MCP client config "+path)
	require.NoFileExists(t, path)
}

func commandNames(commands []mcpServer.FlyCommand) []string {
	names := make([]string, 0, len(commands))
	for _, cmd := range commands {
		names = append(names, cmd.ToolName)
	}

	return names
}

func TestLocalHTTPChildArgsExcludeTokens(t *testing.T) {
	const token = "synthetic-secret-token"
	for _, test := range []struct {
		args []string
		url  string
	}{
		{args: localProxyArgs(4321, true), url: "http://127.0.0.1:4321/mcp"},
		{args: localProxyArgs(4321, false), url: "http://127.0.0.1:4321/sse"},
		{args: localServerArgs(4321, true)},
		{args: localServerArgs(4321, false)},
	} {
		assert.NotContains(t, test.args, token)
		assert.NotContains(t, test.args, "--access-token")
		assert.NotContains(t, test.args, "--bearer-token")
		if test.url != "" {
			assert.Contains(t, test.args, test.url)
		}
	}
}

func TestCommandAccessToken(t *testing.T) {
	assert.Equal(t, "server", commandAccessToken(context.Background(), "server"))
	ctx := context.WithValue(context.Background(), authTokenKey, "request")
	assert.Equal(t, "request", commandAccessToken(ctx, "server"))
}

func TestHandoffAccessTokenPreservesCredentialOrigin(t *testing.T) {
	t.Run("saved login stays child-owned", func(t *testing.T) {
		ctx := accessTokenContext(t, "", "saved-token")
		assert.Empty(t, handoffAccessToken(ctx))
	})

	t.Run("environment token stays inherited", func(t *testing.T) {
		t.Setenv(config.AccessTokenEnvKey, "environment-token")
		ctx := accessTokenContext(t, "", "environment-token")
		assert.Empty(t, handoffAccessToken(ctx))
	})

	t.Run("explicit flag is handed off", func(t *testing.T) {
		ctx := accessTokenContext(t, "flag-token", "saved-token")
		assert.Equal(t, "flag-token", handoffAccessToken(ctx))
	})

	t.Run("internal parent handoff is propagated", func(t *testing.T) {
		dir := t.TempDir()
		tokenFile, err := os.CreateTemp("", config.InternalAccessTokenFilePrefix+"*")
		require.NoError(t, err)
		tokenPath := tokenFile.Name()
		t.Cleanup(func() { _ = os.Remove(tokenPath) })
		require.NoError(t, tokenFile.Chmod(0o600))
		_, err = tokenFile.WriteString("parent-token")
		require.NoError(t, err)
		require.NoError(t, tokenFile.Close())
		t.Setenv(config.InternalAccessTokenFileEnvKey, tokenPath)

		ctx := accessTokenContext(t, "", "saved-token")
		cfg, err := config.Load(ctx, filepath.Join(dir, config.FileName))
		require.NoError(t, err)
		ctx = config.NewContext(ctx, cfg)
		assert.Equal(t, "parent-token", handoffAccessToken(ctx))
	})
}

func accessTokenContext(t *testing.T, flagToken, configToken string) context.Context {
	t.Helper()

	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	flags.String(flagnames.AccessToken, "", "")
	if flagToken != "" {
		require.NoError(t, flags.Set(flagnames.AccessToken, flagToken))
	}
	ctx := flagctx.NewContext(context.Background(), flags)

	return config.NewContext(ctx, &config.Config{Tokens: tokens.Parse(configToken)})
}

func TestCommandWithAccessTokenUsesProtectedOneShotFile(t *testing.T) {
	const token = "synthetic-secret-token"
	t.Setenv(config.InternalAccessTokenFileEnvKey, "/stale/handoff")

	cmd, cleanup, err := commandWithAccessToken("flyctl", []string{"mcp", "server"}, token)
	require.NoError(t, err)
	defer cleanup()
	assert.NotContains(t, cmd.Args, token)

	var paths []string
	for _, entry := range cmd.Env {
		if path, ok := strings.CutPrefix(entry, config.InternalAccessTokenFileEnvKey+"="); ok {
			paths = append(paths, path)
		}
	}
	require.Len(t, paths, 1)
	assert.NotEqual(t, "/stale/handoff", paths[0])
	contents, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	assert.Equal(t, token, string(contents))
	if runtime.GOOS != "windows" {
		info, err := os.Stat(paths[0])
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	cleanup()
	_, err = os.Stat(paths[0])
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestCommandWithAccessTokenCleanupAfterStartFailure(t *testing.T) {
	cmd, cleanup, err := commandWithAccessToken(
		filepath.Join(t.TempDir(), "missing-flyctl"),
		[]string{"mcp", "server"},
		"synthetic-secret-token",
	)
	require.NoError(t, err)

	var path string
	for _, entry := range cmd.Env {
		if value, ok := strings.CutPrefix(entry, config.InternalAccessTokenFileEnvKey+"="); ok {
			path = value
		}
	}
	require.NotEmpty(t, path)
	require.Error(t, cmd.Start())
	cleanup()
	_, err = os.Stat(path)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestCommandWithoutAccessTokenDropsStaleHandoff(t *testing.T) {
	t.Setenv(config.InternalAccessTokenFileEnvKey, "/stale/handoff")
	cmd, cleanup, err := commandWithAccessToken("flyctl", nil, "")
	require.NoError(t, err)
	defer cleanup()

	for _, entry := range cmd.Env {
		assert.False(t, strings.HasPrefix(entry, config.InternalAccessTokenFileEnvKey+"="))
	}
}
