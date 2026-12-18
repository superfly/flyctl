package mcp

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/logger"
)

func TestUnmarshalJSONC(t *testing.T) {
	t.Run("plain JSON, no comments", func(t *testing.T) {
		input := []byte(`{"name": "Alice", "n": 42}`)
		var got map[string]any
		if err := unmarshalJSONC(input, &got); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got["name"] != "Alice" || got["n"].(float64) != 42 {
			t.Errorf("unexpected unmarshal result: %v", got)
		}
	})

	t.Run("with line comments", func(t *testing.T) {
		input := []byte(`{
            // top-level comment
            "name": "Alice", // trailing comment
            "n": 42
        }`)
		var got map[string]any
		if err := unmarshalJSONC(input, &got); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got["name"] != "Alice" || got["n"].(float64) != 42 {
			t.Errorf("unexpected unmarshal result: %v", got)
		}
	})

	t.Run("with block comments", func(t *testing.T) {
		input := []byte(`{
            /* top-level block comment */
            "name": "Alice",
            /* multi-line
               block comment */
            "n": 42
        }`)
		var got map[string]any
		if err := unmarshalJSONC(input, &got); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got["name"] != "Alice" || got["n"].(float64) != 42 {
			t.Errorf("unexpected unmarshal result: %v", got)
		}
	})

	t.Run("with trailing commas", func(t *testing.T) {
		input := []byte(`{
            "name": "Alice",
            "items": [1, 2, 3,],
            "n": 42,
        }`)
		var got map[string]any
		if err := unmarshalJSONC(input, &got); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got["name"] != "Alice" || got["n"].(float64) != 42 {
			t.Errorf("unexpected unmarshal result: %v", got)
		}
		if items, ok := got["items"].([]any); !ok || len(items) != 3 {
			t.Errorf("expected items=[1,2,3], got %v", got["items"])
		}
	})

	t.Run("realistic Zed-style settings", func(t *testing.T) {
		// Mirrors the actual #4430 reproducer: a settings.json with both
		// comment styles AND trailing commas in the same file.
		input := []byte(`// Settings for Zed
{
    /* MCP server registry */
    "context_servers": {
        "test-mcp": {
            "command": "/bin/echo",
            "args": ["hello"], // arg list
        }, // trailing comma in object too
    },
}`)
		var got map[string]any
		if err := unmarshalJSONC(input, &got); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		servers, ok := got["context_servers"].(map[string]any)
		if !ok {
			t.Fatalf("missing context_servers map")
		}
		if _, ok := servers["test-mcp"].(map[string]any); !ok {
			t.Errorf("missing test-mcp entry: %v", servers)
		}
	})

	t.Run("malformed input returns error", func(t *testing.T) {
		input := []byte(`{ this is not valid json or jsonc`)
		var got map[string]any
		if err := unmarshalJSONC(input, &got); err == nil {
			t.Fatal("expected error for malformed input, got nil")
		}
	})
}

func TestUpdateConfigDoesNotReplaceUnreadableConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not meaningful on windows")
	}

	path := filepath.Join(t.TempDir(), "mcp.json")
	contents := []byte(`{"mcpServers":{"other":{"command":"other"}},"unrelated":true}`)
	require.NoError(t, os.WriteFile(path, contents, 0o600))
	require.NoError(t, os.Chmod(path, 0o200))
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	if _, err := os.ReadFile(path); err == nil {
		t.Skip("this user can read write-only files")
	}

	err := UpdateConfig(t.Context(), path, "mcpServers", "app", "flyctl", []string{"mcp", "proxy", "--url", "https://app.fly.dev"})
	require.ErrorContains(t, err, "failed to read existing configuration")
	require.NoError(t, os.Chmod(path, 0o600))
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, contents, after)
}

func TestUpdateConfig_writesConfigAt0600_freshFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not meaningful on windows")
	}
	path := filepath.Join(t.TempDir(), "client", "mcp.json")

	if err := UpdateConfig(context.Background(), path, "", "flyctl", "flyctl", []string{"mcp", "server"}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat config: %v", err)
	}
	if got, want := info.Mode().Perm(), os.FileMode(0o600); got != want {
		t.Errorf("config mode = %o, want %o", got, want)
	}
}

func TestUpdateConfig_appliesPermsToExistingFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not meaningful on windows")
	}
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, []byte(`{"mcpServers": {}}`), 0o644); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	if err := UpdateConfig(context.Background(), path, "", "flyctl", "flyctl", []string{"mcp", "server"}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat config: %v", err)
	}
	if got, want := info.Mode().Perm(), os.FileMode(0o600); got != want {
		t.Errorf("config mode = %o, want %o", got, want)
	}
}

func TestRemoveConfig_appliesPermsToExistingFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not meaningful on windows")
	}
	path := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(path, []byte(`{"mcpServers": {"flyctl": {"command": "flyctl"}}}`), 0o644); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	ctx := logger.NewContext(context.Background(), logger.New(io.Discard, logger.Error, false))

	if err := removeConfig(ctx, path, "mcpServers", "flyctl"); err != nil {
		t.Fatalf("removeConfig: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat config: %v", err)
	}
	if got, want := info.Mode().Perm(), os.FileMode(0o600); got != want {
		t.Errorf("config mode = %o, want %o", got, want)
	}
}

func TestUpdateConfig_rewriteIsInvisibleThroughOldHandle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows refuses to rename over a file that another handle has open")
	}
	path := filepath.Join(t.TempDir(), "mcp.json")
	seed := `{"mcpServers": {}}`
	if err := os.WriteFile(path, []byte(seed), 0o644); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	// A reader that opened the world-readable file before the rewrite must
	// not see the token that the rewrite adds.
	old, err := os.Open(path)
	if err != nil {
		t.Fatalf("open old: %v", err)
	}
	defer old.Close()

	if err := UpdateConfig(context.Background(), path, "", "flyctl", "flyctl", []string{"mcp", "server"}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}

	seen, err := io.ReadAll(old)
	if err != nil {
		t.Fatalf("read through old handle: %v", err)
	}
	if string(seen) != seed {
		t.Errorf("old handle saw %q, want the seed contents", seen)
	}
}
