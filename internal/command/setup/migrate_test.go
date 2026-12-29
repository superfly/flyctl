package setup

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigrateAgentConfigs(t *testing.T) {
	for _, client := range mcpClients {
		t.Run(client.slug, func(t *testing.T) {
			_, home, _, _, _, _ := harness(t)
			path := client.path(home)
			original := []byte(`{
				// keep this
				"` + client.container + `":{
					"old/~one":{"command":"C:\\Tools\\flyctl.exe","args":["mcp","server","--read-only"]},
					"app":{"command":"fly","args":["mcp","proxy","--url","https://app.fly.dev"]},
				},
			}`)
			if client.format == formatTOML {
				original = []byte("# keep this\n[mcp_servers.\"old/~one\"]\ncommand = 'fly'\nargs = ['mcp','server','--allow-write']\n[mcp_servers.app]\nurl = 'https://app.fly.dev'\n")
			}
			writeExisting(t, path, original, 0o600)
			plan := func(remove bool) MCPMigration {
				ps, err := PlanMCPMigration(home, nil, client.slug, remove)
				require.NoError(t, err)
				require.Len(t, ps, 1)
				return ps[0]
			}
			require.Equal(t, "conflict", plan(true).Action)
			add := plan(false)
			require.Equal(t, "add", add.Action, add.Detail)
			require.Equal(t, []string{"old/~one"}, add.Entries)
			require.Equal(t, original, readFile(t, path))
			require.NoError(t, add.Apply(t.Context()))
			require.Equal(t, original, readFile(t, add.Backup))
			if runtime.GOOS != "windows" {
				info, err := os.Stat(add.Backup)
				require.NoError(t, err)
				require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
			}
			added := readFile(t, path)
			again := plan(false)
			require.Equal(t, "configured", again.Action, again.Detail)
			require.NoError(t, again.Apply(t.Context()))
			require.Empty(t, again.Backup)
			require.Equal(t, added, readFile(t, path))
			remove := plan(true)
			require.Equal(t, "remove", remove.Action, remove.Detail)
			require.NoError(t, remove.Apply(t.Context()))
			require.NotEqual(t, add.Backup, remove.Backup)
			require.Equal(t, added, readFile(t, remove.Backup))
			clean := readFile(t, path)
			require.Contains(t, string(clean), "keep this")
			require.Contains(t, string(clean), "https://app.fly.dev")
			entries, err := readMigrationEntries(clean, client)
			require.NoError(t, err)
			require.Len(t, entries, 2)
			require.True(t, canonicalHosted(client, entries["fly"]))
			require.NotContains(t, entries, "old/~one")
		})
	}
}

func TestCodexMigrationRequiresHostedEntry(t *testing.T) {
	_, home, _, _, _, _ := harness(t)
	path := filepath.Join(home, ".codex", "config.toml")
	local := []byte("[mcp_servers.flyctl]\ncommand = 'fly'\nargs = ['mcp', 'server']")
	writeExisting(t, path, local, 0o600)
	plans, err := PlanMCPMigration(home, nil, "codex", true)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	require.Equal(t, "conflict", plans[0].Action)
	require.NoError(t, plans[0].Apply(t.Context()))
	require.Empty(t, plans[0].Backup)
	require.Equal(t, local, readFile(t, path))

	both := append(local, "\n[mcp_servers.fly]\nurl = 'https://mcp.fly.io'\n"...)
	writeExisting(t, path, both, 0o600)
	plans, err = PlanMCPMigration(home, nil, "codex", true)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	require.Equal(t, "remove", plans[0].Action)
	require.NoError(t, plans[0].Apply(t.Context()))
	require.Equal(t, both, readFile(t, plans[0].Backup))
	require.Equal(t, "[mcp_servers.fly]\nurl = 'https://mcp.fly.io'", strings.TrimSpace(string(readFile(t, path))))
}

func TestMigrationSkipsOpenCodeWithoutMCP(t *testing.T) {
	_, home, _, _, _, _ := harness(t)
	path := opencodeMCPPath(home)
	original := []byte(`{"model":"example/model"}`)
	writeExisting(t, path, original, 0o600)
	plans, err := PlanMCPMigration(home, nil, "", false)
	require.NoError(t, err)
	require.Empty(t, plans)
	require.Equal(t, original, readFile(t, path))
}

func TestCursorMigrationLocksBothConfigs(t *testing.T) {
	_, home, _, _, _, _ := harness(t)
	local := filepath.Join(home, "Cursor", "config.json")
	hosted := filepath.Join(home, ".cursor", "mcp.json")
	legacy := []LegacyMCPConfig{{Client: "cursor", Path: local, Container: "mcpServers"}}
	writeExisting(t, local, []byte(`{"mcpServers":{"flyctl":{"command":"fly","args":["mcp","server"]}}}`), 0o600)

	// Probe the actual setup locks from separate file handles, without sleeps.
	checkLocks := func(held bool) {
		t.Helper()
		for _, path := range []string{local, hosted} {
			lock, err := configLockPath(path)
			require.NoError(t, err)
			probe := flock.New(lock)
			ok, err := probe.TryLock()
			require.NoError(t, err)
			if ok {
				require.NoError(t, probe.Unlock())
			}
			assert.Equal(t, !held, ok, "lock for %s", path)
		}
	}

	t.Cleanup(func() { beforeWriteHook = nil })
	for _, remove := range []bool{false, true} {
		plans, err := PlanMCPMigration(home, legacy, "cursor", remove)
		require.NoError(t, err)
		require.Len(t, plans, 1)
		called := false
		beforeWriteHook = func() {
			called = true
			checkLocks(true)
		}
		require.NoError(t, plans[0].Apply(t.Context()))
		require.True(t, called)
		checkLocks(false)
	}
	require.JSONEq(t, `{"mcpServers":{}}`, string(readFile(t, local)))
	require.JSONEq(t, `{"mcpServers":{"fly":{"url":"https://mcp.fly.io"}}}`, string(readFile(t, hosted)))
}

func TestMigrationSecondLockFailure(t *testing.T) {
	_, home, _, _, _, _ := harness(t)
	local := filepath.Join(home, "Cursor", "config.json")
	hosted := filepath.Join(home, ".cursor", "mcp.json")
	legacy := []LegacyMCPConfig{{Client: "cursor", Path: local, Container: "mcpServers"}}
	original := []byte(`{"mcpServers":{"flyctl":{"command":"fly","args":["mcp","server"]}}}`)
	writeExisting(t, local, original, 0o600)
	writeExisting(t, hosted, []byte(`{"mcpServers":{"fly":{"url":"https://mcp.fly.io"}}}`), 0o600)
	plans, err := PlanMCPMigration(home, legacy, "cursor", true)
	require.NoError(t, err)
	require.Len(t, plans, 1)

	// The hosted path sorts first even when removing the local entry.
	second, err := configLockPath(local)
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(second, 0o700))
	require.ErrorContains(t, plans[0].Apply(t.Context()), "could not lock "+local)
	require.Empty(t, plans[0].Backup)
	require.Equal(t, original, readFile(t, local))

	first, err := configLockPath(hosted)
	require.NoError(t, err)
	require.FileExists(t, first)
	probe := flock.New(first)
	ok, err := probe.TryLock()
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, probe.Unlock())
}

func TestMigrationPreservesEditsDuringPublish(t *testing.T) {
	_, home, _, _, _, _ := harness(t)
	path := filepath.Join(home, ".claude.json")
	original := []byte(`{"mcpServers":{"local":{"command":"fly","args":["mcp","server"]},"fly":{"type":"http","url":"https://mcp.fly.io"}}}`)
	writeExisting(t, path, original, 0o600)
	plans, err := PlanMCPMigration(home, nil, "claude-code", true)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	beforeWriteHook = func() { writeExisting(t, path, []byte("{}"), 0o600) }
	t.Cleanup(func() { beforeWriteHook = nil })
	require.ErrorContains(t, plans[0].Apply(t.Context()), "changed")
	require.Equal(t, original, readFile(t, plans[0].Backup))
	require.Equal(t, "{}", string(readFile(t, path)))
}

func TestMigrationRefusesChangesAfterPreview(t *testing.T) {
	_, home, _, _, _, _ := harness(t)
	path := filepath.Join(home, ".claude.json")
	original := []byte(`{"mcpServers":{"flyctl":{"command":"fly","args":["mcp","server"]}}}`)
	writeExisting(t, path, original, 0o600)
	plans, err := PlanMCPMigration(home, nil, "claude-code", false)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, plans[0].Apply(ctx), context.Canceled)
	require.Equal(t, original, readFile(t, path))
	t.Setenv("FLY_CONFIG_DIR", "")
	require.ErrorContains(t, plans[0].Apply(t.Context()), "FLY_CONFIG_DIR")
	require.Equal(t, original, readFile(t, path))
	t.Setenv("FLY_CONFIG_DIR", filepath.Join(home, ".fly"))
	writeExisting(t, path, []byte("{}"), 0o600)
	require.ErrorContains(t, plans[0].Apply(t.Context()), "changed")
	require.Empty(t, plans[0].Backup)
	require.Equal(t, "{}", string(readFile(t, path)))
}

func TestMigrationProxyFlagOrder(t *testing.T) {
	for _, tc := range []struct {
		args   []any
		manual bool
	}{
		{[]any{"--stream", "--url", "http://127.0.0.1:8080/mcp", "--timeout", "10"}, true},
		{[]any{"--url=http://localhost:8080/sse", "--sse=true"}, true},
		{[]any{"--stream", "--url", "https://app.fly.dev"}, false},
		{[]any{"--url", "http://localhost:8080", "--bearer-token", "--stream"}, false},
		{[]any{"--url", "http://localhost:8080", "--sse=false"}, false},
	} {
		args := append([]any{"mcp", "proxy"}, tc.args...)
		local, manual := localMCP(map[string]any{"command": "fly", "args": args})
		assert.False(t, local)
		assert.Equal(t, tc.manual, manual)
	}
}

func TestMigrationSkipsAmbiguousEntries(t *testing.T) {
	_, home, _, _, _, _ := harness(t)
	path := filepath.Join(home, ".claude.json")
	const local = `"local":{"command":"fly","args":["mcp","server"]}`
	for _, test := range []struct{ body, action string }{
		{`{"mcpServers":{broken-secret}`, "error"},
		{`{"mcpServers":{` + local + `,` + local + `}}`, "error"},
		{`{"mcpServers":{` + local + `,"fly":{"command":"other"}}}`, "conflict"},
		{`{"mcpServers":{` + local + `,"fly":{"type":"http","url":"https://mcp.fly.io","command":"fly"}}}`, "conflict"},
		{`{"mcpServers":{"fly":{"command":"fly","args":["mcp","server"]}}}`, "conflict"},
		{`{"mcpServers":{"flyctl":{"command":"fly","args":["mcp","proxy","--url","http://localhost:8080","--bearer-token","old-secret","--sse"]}}}`, "manual"},
		{`{"mcpServers":{"flyctl":{"command":"fly","args":["mcp","proxy","--url","http://localhost:8080","--sse","--bearer-token","old-secret"]}}}`, "manual"},
		{`{"mcpServers":{"flyctl":{"command":"fly","args":["mcp","proxy","--url","http://127.0.0.1:8080/mcp","--stream"]}}}`, "manual"},
		{`{"mcpServers":{"flyctl":{"command":"other","args":["mcp","server"]}}}`, ""},
	} {
		writeExisting(t, path, []byte(test.body), 0o600)
		ps, err := PlanMCPMigration(home, nil, "claude-code", true)
		require.NoError(t, err)
		if test.action == "" {
			require.Empty(t, ps)
			continue
		}
		require.Len(t, ps, 1)
		require.Equal(t, test.action, ps[0].Action)
		out, err := json.Marshal(ps)
		require.NoError(t, err)
		require.NotContains(t, string(out), "secret")
		require.NoError(t, ps[0].Apply(t.Context()))
		require.Equal(t, test.body, string(readFile(t, path)))
	}
}
