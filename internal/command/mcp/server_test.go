package mcp

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/config"
)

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
	assert.Equal(t, "default", commandAccessToken(context.Background(), "default"))
	ctx := context.WithValue(context.Background(), authTokenKey, "request")
	assert.Equal(t, "request", commandAccessToken(ctx, "default"))
}

func TestCommandWithAccessTokenUsesProtectedOneShotFile(t *testing.T) {
	const token = "synthetic-secret-token"
	t.Setenv(config.AccessTokenFileEnvKey, "/stale/handoff")

	cmd, cleanup, err := commandWithAccessToken("flyctl", []string{"mcp", "server"}, token)
	require.NoError(t, err)
	defer cleanup()
	assert.NotContains(t, cmd.Args, token)

	var paths []string
	for _, entry := range cmd.Env {
		if path, ok := strings.CutPrefix(entry, config.AccessTokenFileEnvKey+"="); ok {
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
		if value, ok := strings.CutPrefix(entry, config.AccessTokenFileEnvKey+"="); ok {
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
	t.Setenv(config.AccessTokenFileEnvKey, "/stale/handoff")
	cmd, cleanup, err := commandWithAccessToken("flyctl", nil, "")
	require.NoError(t, err)
	defer cleanup()

	for _, entry := range cmd.Env {
		assert.False(t, strings.HasPrefix(entry, config.AccessTokenFileEnvKey+"="))
	}
}
