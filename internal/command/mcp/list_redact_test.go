package mcp

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRedactServerEntry(t *testing.T) {
	entry := map[string]any{
		"command": "flyctl",
		"args": []any{
			"mcp", "proxy", "--url", "https://my-mcp.fly.dev",
			"--bearer-token", "legacy-token",
			"--user", "bob",
			"--password", "legacy-password",
		},
		"env": map[string]any{
			"FLY_MCP_BEARER_TOKEN": "env-token",
			"FLY_MCP_USER":         "bob",
			"FLY_MCP_PASSWORD":     "env-password",
			"OTHER":                "keep-me",
		},
		"bearer-token": "extracted-token",
		"url":          "https://my-mcp.fly.dev",
	}

	redacted := redactServerEntry(entry)

	args := redacted["args"].([]any)
	require.Equal(t, redactedValue, args[5])
	require.Equal(t, "bob", args[7])
	require.Equal(t, redactedValue, args[9])

	env := redacted["env"].(map[string]any)
	require.Equal(t, redactedValue, env["FLY_MCP_BEARER_TOKEN"])
	require.Equal(t, redactedValue, env["FLY_MCP_PASSWORD"])
	require.Equal(t, "bob", env["FLY_MCP_USER"])
	require.Equal(t, "keep-me", env["OTHER"])

	require.Equal(t, redactedValue, redacted["bearer-token"])
	require.Equal(t, "https://my-mcp.fly.dev", redacted["url"])

	// The caller's entry must not be modified.
	require.Equal(t, "legacy-token", entry["args"].([]any)[5])
}

func TestListRedactsCredentials(t *testing.T) {
	ctx := testCommand(t, newList(), "--zed", "--json")

	path := zedPath(t)
	config := map[string]any{
		"context_servers": map[string]any{
			"my-mcp": map[string]any{
				"command": "flyctl",
				"args": []any{
					"mcp", "proxy", "--url", "https://my-mcp.fly.dev",
					"--bearer-token", "legacy-token",
					"--password", "legacy-password",
				},
				"env": map[string]any{
					"FLY_MCP_BEARER_TOKEN": "env-token",
					"FLY_MCP_PASSWORD":     "env-password",
					"REGION":               "iad",
				},
			},
		},
	}
	data, err := json.Marshal(config)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, data, 0o600))

	output := captureStdout(t, func() error { return runList(ctx) })

	for _, secret := range []string{"legacy-token", "legacy-password", "env-token", "env-password"} {
		require.NotContains(t, output, secret, "list output leaked %q", secret)
	}
	require.Contains(t, output, "redacted")
	require.Contains(t, output, "iad")
}

func captureStdout(t *testing.T, run func() error) string {
	t.Helper()

	original := os.Stdout
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = writer

	runErr := run()

	require.NoError(t, writer.Close())
	os.Stdout = original
	t.Cleanup(func() { os.Stdout = original })

	output, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, runErr)

	return string(output)
}
