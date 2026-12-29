package mcp

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestListRedactsCredentials(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	serverURL := "https://url-user-secret:url-password-secret@private.fly.dev?access_token=url-token&region=iad"
	config := map[string]any{
		"mcpServers": map[string]any{
			"private": map[string]any{
				"command":     "flyctl",
				"args":        []any{"mcp", "proxy", "--url", serverURL, "--bearer-token", "stored-token"},
				"type":        "http",
				"transport":   "streamable-http",
				"accessToken": "camel-token",
				"env":         map[string]any{"API_KEY": "environment-secret"},
				"headers":     map[string]any{"Proxy-Authorization": "Basic proxy-secret"},
			},
		},
	}
	data, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, data, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "human", args: []string{"--config", configPath}},
		{name: "json", args: []string{"--config", configPath, "--json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testCommand(t, newList(), tc.args...)
			output, err := captureListStdout(func() error { return runList(ctx) })
			if err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{
				"stored-token", "camel-token", "proxy-secret", "environment-secret",
				"url-user-secret", "url-password-secret", "url-token",
			} {
				if strings.Contains(output, secret) {
					t.Fatalf("list output contains %q: %s", secret, output)
				}
			}
			for _, metadata := range []string{"private.fly.dev", "region=iad", "streamable-http"} {
				if !strings.Contains(output, metadata) {
					t.Fatalf("list output removed %q: %s", metadata, output)
				}
			}
		})
	}
}

func TestRedactListedServerKeepsOnlyConnectionMetadata(t *testing.T) {
	server := map[string]any{
		"app":         "private",
		"command":     "flyctl",
		"args":        []any{"--bearer-token", "stored-token"},
		"type":        "http",
		"transport":   "streamable-http",
		"url":         "https://url-user-secret:url-password-secret@example.test/mcp/path-secret?apiKey=query-secret&auth=auth-secret&key=key-secret&sig=signature-secret&region=iad#fragment-secret",
		"accessToken": "camel-token",
		"env":         map[string]any{"API_KEY": "environment-secret"},
		"headers":     map[string]any{"Authorization": "Bearer header-secret"},
	}

	listed := redactListedServer(server)
	if len(listed) != 4 {
		t.Fatalf("listed server has unexpected fields: %#v", listed)
	}
	encoded, err := json.Marshal(listed)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{
		"stored-token", "query-secret", "auth-secret", "key-secret", "signature-secret",
		"fragment-secret", "path-secret", "camel-token", "environment-secret", "header-secret",
		"url-user-secret", "url-password-secret",
	} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("listed server contains %q: %s", secret, encoded)
		}
	}
	for _, metadata := range []string{"private", "http", "streamable-http", "example.test", "region=iad"} {
		if !strings.Contains(string(encoded), metadata) {
			t.Fatalf("listed server removed %q: %s", metadata, encoded)
		}
	}

	original, err := json.Marshal(server)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(original), "stored-token") || !strings.Contains(string(original), "query-secret") {
		t.Fatalf("redaction mutated the source config: %s", original)
	}
}

func TestRedactListedServerOmitsUnexpectedValueShapes(t *testing.T) {
	listed := redactListedServer(map[string]any{
		"app":       map[string]any{"token": "app-secret"},
		"transport": []any{"streamable-http", "transport-secret"},
		"type":      123,
		"url":       map[string]any{"access_token": "url-secret"},
	})
	if len(listed) != 0 {
		t.Fatalf("listed server retained unexpected values: %#v", listed)
	}
}

func TestRedactListedURLFailsClosed(t *testing.T) {
	for _, rawURL := range []string{
		"https://%zz?access_token=url-token",
		"custom:secret-token@host/path",
		"secret-token@host/path",
	} {
		if got := redactListedURL(rawURL); got != "REDACTED" {
			t.Errorf("unsafe URL %q was exposed as %q", rawURL, got)
		}
	}
}

func TestRedactListedURLRemovesPath(t *testing.T) {
	for _, rawURL := range []string{
		"https://example.test/mcp/path-secret?region=iad",
		"https://example.test/mcp%2Fencoded-path-secret?region=iad",
	} {
		got := redactListedURL(rawURL)
		if strings.Contains(got, "secret") {
			t.Errorf("URL path from %q was exposed as %q", rawURL, got)
		}
		for _, metadata := range []string{"example.test", "region=iad"} {
			if !strings.Contains(got, metadata) {
				t.Errorf("URL %q removed %q", got, metadata)
			}
		}
	}
}

func captureListStdout(run func() error) (string, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return "", err
	}
	original := os.Stdout
	os.Stdout = writer
	runErr := run()
	closeErr := writer.Close()
	os.Stdout = original
	output, readErr := io.ReadAll(reader)
	_ = reader.Close()
	if runErr != nil {
		return "", runErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	if readErr != nil {
		return "", readErr
	}

	return string(output), nil
}
