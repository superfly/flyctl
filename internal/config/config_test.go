package config

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flag/flagnames"
)

// TestSendMetricsPrecedence tests that the env var overrides the config file if present
func TestSendMetricsPrecedence(t *testing.T) {
	tests := []struct {
		name          string
		envValue      string
		setEnv        bool
		configValue   bool
		expectedValue bool
	}{
		{
			name:          "env=1, config=true -> true",
			envValue:      "1",
			setEnv:        true,
			configValue:   true,
			expectedValue: true,
		},
		{
			name:          "env=1, config=false -> true",
			envValue:      "1",
			setEnv:        true,
			configValue:   false,
			expectedValue: true,
		},
		{
			name:          "env=0, config=true -> false",
			envValue:      "0",
			setEnv:        true,
			configValue:   true,
			expectedValue: false,
		},
		{
			name:          "env=0, config=false -> false",
			envValue:      "0",
			setEnv:        true,
			configValue:   false,
			expectedValue: false,
		},
		{
			name:          "env=unset, config=false -> false",
			envValue:      "1",
			setEnv:        false,
			configValue:   false,
			expectedValue: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			configPath := filepath.Join(tmpDir, FileName)

			// Set environment variable if asked to
			if tt.setEnv {
				t.Setenv(SendMetricsEnvKey, tt.envValue)
			}

			// Create config file
			configContent := "send_metrics: " + boolToYAML(tt.configValue) + "\n"
			err := os.WriteFile(configPath, []byte(configContent), 0644)
			require.NoError(t, err)

			// Load config
			ctx := flagctx.NewContext(context.Background(), pflag.NewFlagSet("test", pflag.ContinueOnError))
			cfg, err := Load(ctx, configPath)
			require.NoError(t, err)

			// Verify result
			assert.Equal(t, tt.expectedValue, cfg.SendMetrics,
				"Expected SendMetrics=%v with env=%s, env set=%v and config=%v",
				tt.expectedValue, tt.envValue, tt.setEnv, tt.configValue)
		})
	}
}

// TestSyntheticsAgentPrecedence tests that the env var overrides the config file if present
func TestSyntheticsAgentPrecedence(t *testing.T) {
	tests := []struct {
		name          string
		envValue      string
		setEnv        bool
		configValue   bool
		expectedValue bool
	}{
		{
			name:          "env=1, config=true -> true",
			envValue:      "1",
			setEnv:        true,
			configValue:   true,
			expectedValue: true,
		},
		{
			name:          "env=1, config=false -> true",
			envValue:      "1",
			setEnv:        true,
			configValue:   false,
			expectedValue: true,
		},
		{
			name:          "env=0, config=true -> false",
			envValue:      "0",
			setEnv:        true,
			configValue:   true,
			expectedValue: false,
		},
		{
			name:          "env=0, config=false -> false",
			envValue:      "0",
			setEnv:        true,
			configValue:   false,
			expectedValue: false,
		},
		{
			name:          "env=unset, config=false -> false",
			envValue:      "1",
			setEnv:        false,
			configValue:   false,
			expectedValue: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			configPath := filepath.Join(tmpDir, FileName)

			// Set environment variable if asked to
			if tt.setEnv {
				t.Setenv(SyntheticsAgentEnvKey, tt.envValue)
			}

			// Create config file
			configContent := "synthetics_agent: " + boolToYAML(tt.configValue) + "\n"
			err := os.WriteFile(configPath, []byte(configContent), 0644)
			require.NoError(t, err)

			// Load config
			ctx := flagctx.NewContext(context.Background(), pflag.NewFlagSet("test", pflag.ContinueOnError))
			cfg, err := Load(ctx, configPath)
			require.NoError(t, err)

			// Verify result
			assert.Equal(t, tt.expectedValue, cfg.SyntheticsAgent,
				"Expected SyntheticsAgent=%v with env=%s, env set=%v and config=%v",
				tt.expectedValue, tt.envValue, tt.setEnv, tt.configValue)
		})
	}
}

func TestAccessTokenFileOverridesEnvironmentAndIsConsumed(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, FileName)
	require.NoError(t, os.WriteFile(configPath, []byte("access_token: saved-token\n"), 0o600))
	t.Setenv(AccessTokenEnvKey, "environment-token")

	tokenPath := writeInternalAccessTokenFile(t, "handoff-token")
	t.Setenv(InternalAccessTokenFileEnvKey, tokenPath)

	ctx := flagctx.NewContext(context.Background(), pflag.NewFlagSet("test", pflag.ContinueOnError))
	cfg, err := Load(ctx, configPath)
	require.NoError(t, err)
	assert.Equal(t, "handoff-token", cfg.Tokens.GraphQL())
	assert.True(t, cfg.AccessTokenFromFile())
	assert.Equal(t, "token file", cfg.accessTokenSource)
	_, ok := os.LookupEnv(InternalAccessTokenFileEnvKey)
	assert.False(t, ok)
	_, err = os.Stat(tokenPath)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestAccessTokenFlagOverridesTokenFile(t *testing.T) {
	dir := t.TempDir()
	tokenPath := writeInternalAccessTokenFile(t, "handoff-token")
	t.Setenv(InternalAccessTokenFileEnvKey, tokenPath)

	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	flags.String(flagnames.AccessToken, "", "")
	require.NoError(t, flags.Set(flagnames.AccessToken, "flag-token"))
	ctx := flagctx.NewContext(context.Background(), flags)
	cfg, err := Load(ctx, filepath.Join(dir, FileName))
	require.NoError(t, err)
	assert.Equal(t, "flag-token", cfg.Tokens.GraphQL())
	assert.Equal(t, "--access-token", cfg.accessTokenSource)
}

func TestMissingAccessTokenFileFailsAfterClearingHandoff(t *testing.T) {
	t.Setenv(InternalAccessTokenFileEnvKey, filepath.Join(os.TempDir(), InternalAccessTokenFilePrefix+"missing"))
	ctx := flagctx.NewContext(context.Background(), pflag.NewFlagSet("test", pflag.ContinueOnError))

	_, err := Load(ctx, filepath.Join(t.TempDir(), FileName))
	require.Error(t, err)
	_, ok := os.LookupEnv(InternalAccessTokenFileEnvKey)
	assert.False(t, ok)
}

func TestAccessTokenFileRejectsUnexpectedPathWithoutDeletingIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "untrusted")
	require.NoError(t, os.WriteFile(path, []byte("not-a-token"), 0o600))
	t.Setenv(InternalAccessTokenFileEnvKey, path)
	ctx := flagctx.NewContext(context.Background(), pflag.NewFlagSet("test", pflag.ContinueOnError))

	_, err := Load(ctx, filepath.Join(t.TempDir(), FileName))
	require.Error(t, err)
	contents, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	assert.Equal(t, "not-a-token", string(contents))
}

func TestAccessTokenFileRejectsWrongPermissionsWithoutDeletingIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows permissions do not use Unix mode bits")
	}

	file, err := os.CreateTemp("", InternalAccessTokenFilePrefix+"*")
	require.NoError(t, err)
	path := file.Name()
	t.Cleanup(func() { _ = os.Remove(path) })
	require.NoError(t, file.Chmod(0o644))
	require.NoError(t, file.Close())
	t.Setenv(InternalAccessTokenFileEnvKey, path)
	ctx := flagctx.NewContext(context.Background(), pflag.NewFlagSet("test", pflag.ContinueOnError))

	_, err = Load(ctx, filepath.Join(t.TempDir(), FileName))
	require.Error(t, err)
	_, statErr := os.Stat(path)
	require.NoError(t, statErr)
}

func writeInternalAccessTokenFile(t *testing.T, token string) string {
	t.Helper()

	file, err := os.CreateTemp("", InternalAccessTokenFilePrefix+"*")
	require.NoError(t, err)
	path := file.Name()
	t.Cleanup(func() { _ = os.Remove(path) })
	require.NoError(t, file.Chmod(0o600))
	_, err = file.WriteString(token)
	require.NoError(t, err)
	require.NoError(t, file.Close())

	return path
}

// Helper functions

func boolToYAML(b bool) string {
	if b {
		return "true"
	}

	return "false"
}
