package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
)

func TestMigrateLegacyCursor(t *testing.T) {
	ctx := testCommand(t, newMigrate(), "--agent", "cursor")
	fixtureDir := t.TempDir()
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "XDG_CONFIG_HOME", "COPILOT_HOME"} {
		t.Setenv(k, "")
	}
	state := filepath.Join(fixtureDir, "state")
	t.Setenv("FLY_CONFIG_DIR", state)
	streams, _, out, _ := iostreams.Test()
	ctx = iostreams.NewContext(ctx, streams)
	var old string
	for _, c := range legacyConfigPaths(fixtureDir) {
		if c.ToolName == "cursor" {
			old = c.Path
		}
	}
	require.NotEmpty(t, old)
	current := filepath.Join(fixtureDir, ".cursor", "mcp.json")
	writeServers(t, old, "mcpServers", map[string][]string{"mine": {"mcp", "server", "--allow-write"}, "app": {"mcp", "proxy", "--bearer-token", "private-value"}})
	before, err := os.ReadFile(old)
	require.NoError(t, err)
	require.True(t, prompt.IsNonInteractive(migrateClients(ctx, fixtureDir)))
	require.Contains(t, out.String(), "mine")
	require.NotContains(t, out.String(), "private-value")
	require.NoDirExists(t, filepath.Dir(current))
	flags := flag.FromContext(ctx)
	require.NoError(t, flags.Set("json", "true"))
	out.Reset()
	require.NoError(t, migrateClients(ctx, fixtureDir))
	require.True(t, json.Valid(out.Bytes()), out.String())
	require.NotContains(t, out.String(), "private-value")
	require.NoError(t, flags.Set("yes", "true"))
	require.NoError(t, flags.Set("dry-run", "true"))
	require.NoError(t, migrateClients(ctx, fixtureDir))
	require.NoDirExists(t, filepath.Dir(current))
	require.NoDirExists(t, state)
	require.NoError(t, flags.Set("dry-run", "false"))
	require.NoError(t, migrateClients(ctx, fixtureDir))
	data, err := os.ReadFile(current)
	require.NoError(t, err)
	require.JSONEq(t, `{"mcpServers":{"fly":{"url":"https://mcp.fly.io"}}}`, string(data))
	got, err := os.ReadFile(old)
	require.NoError(t, err)
	require.Equal(t, before, got)
	require.NoError(t, flags.Set("remove-local", "true"))
	require.NoError(t, flags.Set("agent", ""))
	require.ErrorContains(t, migrateClients(ctx, fixtureDir), "--agent")
	require.NoError(t, flags.Set("agent", "cursor"))
	require.NoError(t, migrateClients(ctx, fixtureDir))
	got, err = os.ReadFile(old)
	require.NoError(t, err)
	require.NotContains(t, string(got), "mine")
	require.Contains(t, string(got), "private-value")
	require.NoError(t, migrateClients(ctx, fixtureDir))
	backups, err := filepath.Glob(filepath.Join(state, "mcp-*.bak"))
	require.NoError(t, err)
	require.Len(t, backups, 1)
	backup, err := os.ReadFile(backups[0])
	require.NoError(t, err)
	require.Equal(t, before, backup)
}

func TestMigrateUnsupportedClients(t *testing.T) {
	ctx := testCommand(t, newMigrate(), "--yes")
	fixtureDir := t.TempDir()
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "XDG_CONFIG_HOME", "COPILOT_HOME"} {
		t.Setenv(k, "")
	}
	t.Setenv("FLY_CONFIG_DIR", filepath.Join(fixtureDir, "state"))
	streams, _, out, _ := iostreams.Test()
	ctx = iostreams.NewContext(ctx, streams)
	for _, c := range legacyConfigPaths(fixtureDir) {
		if c.ToolName == "cursor" {
			continue
		}
		writeServers(t, c.Path, c.ConfigName, map[string][]string{"server-" + c.ToolName: {"mcp", "server"}})
	}
	require.NoError(t, migrateClients(ctx, fixtureDir))
	require.Contains(t, out.String(), "Claude Desktop")
	require.Contains(t, out.String(), "https://mcp.fly.io")
	for _, c := range legacyConfigPaths(fixtureDir) {
		if c.ToolName == "cursor" {
			continue
		}
		require.Contains(t, out.String(), "server-"+c.ToolName)
		data, err := os.ReadFile(c.Path)
		require.NoError(t, err)
		require.NotContains(t, string(data), "https://mcp.fly.io")
	}
	require.NoFileExists(t, filepath.Join(fixtureDir, ".claude.json"))
}
