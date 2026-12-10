package mcp

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flag/flagnames"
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
