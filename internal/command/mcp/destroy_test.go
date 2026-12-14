package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestDestroyUsesAndRemovesSelectedConfigEntry(t *testing.T) {
	ctx := testCommand(t, NewDestroy(), "--yes", "--server", "shared", "--windsurf", "--zed")
	ios, _, _, _ := iostreams.Test()
	ctx = iostreams.NewContext(ctx, ios)
	writeServers(t, windsurfPath(t), "mcpServers", map[string][]string{
		"shared": {"mcp", "proxy", "--url", "https://wrong-app.fly.dev/mcp"},
	})
	writeServers(t, zedPath(t), "context_servers", map[string][]string{
		"shared": {"mcp", "proxy", "--url", "https://selected-app.fly.dev/mcp"},
	})

	originalSelect := selectConfigFile
	selectConfigFile = func(_ context.Context, choices []string) (int, error) {
		require.Equal(t, []string{"windsurf", "zed"}, choices)

		return 1, nil
	}
	t.Cleanup(func() { selectConfigFile = originalSelect })

	var lookups []string
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		GetAppFunc: func(_ context.Context, name string) (*flaps.App, error) {
			lookups = append(lookups, name)
			if len(lookups) == 1 {
				return &flaps.App{Name: name}, nil
			}

			return nil, flaps.ErrFlapsNotFound
		},
	})
	calls := recordFlyctl(t)

	require.NoError(t, runDestroy(ctx))
	require.Equal(t, []string{"selected-app", "selected-app"}, lookups)
	require.Equal(t, [][]string{{"apps", "destroy", "selected-app", "--yes"}}, *calls)
	require.Equal(t, []string{"mcp", "proxy", "--url", "https://wrong-app.fly.dev/mcp"}, entryArgs(t, windsurfPath(t), "shared"))
	require.NotContains(t, configServers(t, zedPath(t), "context_servers"), "shared")
}

func TestDestroyWithExplicitAppKeepsConfiguredRemoval(t *testing.T) {
	ctx := testCommand(t, NewDestroy(), "--yes", "--zed", "--server", "shared")
	ctx = appconfig.WithName(ctx, "explicit-app")

	var lookups []string
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		GetAppFunc: func(_ context.Context, name string) (*flaps.App, error) {
			lookups = append(lookups, name)
			if len(lookups) == 1 {
				return &flaps.App{Name: name}, nil
			}

			return nil, flaps.ErrFlapsNotFound
		},
	})
	calls := recordFlyctl(t)

	require.NoError(t, runDestroy(ctx))
	require.Equal(t, []string{"explicit-app", "explicit-app"}, lookups)
	require.Equal(t, [][]string{
		{"apps", "destroy", "explicit-app", "--yes"},
		{"mcp", "remove", "--zed", "--server", "shared"},
	}, *calls)
}

func TestDestroyPreservesSelectedConfigWhenVerificationFails(t *testing.T) {
	ctx := testCommand(t, NewDestroy(), "--yes", "--server", "shared", "--zed")
	writeServers(t, zedPath(t), "context_servers", map[string][]string{
		"shared": {"mcp", "proxy", "--url", "https://selected-app.fly.dev/mcp"},
	})

	verificationErr := errors.New("temporary API failure")
	lookups := 0
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		GetAppFunc: func(_ context.Context, name string) (*flaps.App, error) {
			lookups++
			if lookups == 1 {
				return &flaps.App{Name: name}, nil
			}

			return nil, verificationErr
		},
	})
	calls := recordFlyctl(t)

	err := runDestroy(ctx)
	require.ErrorIs(t, err, verificationErr)
	require.ErrorContains(t, err, "failed to verify app destruction")
	require.Equal(t, [][]string{{"apps", "destroy", "selected-app", "--yes"}}, *calls)
	require.Contains(t, configServers(t, zedPath(t), "context_servers"), "shared")
}

func configServers(t *testing.T, path, key string) map[string]any {
	t.Helper()

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var config map[string]any
	require.NoError(t, json.Unmarshal(data, &config))
	servers, ok := config[key].(map[string]any)
	require.True(t, ok)

	return servers
}
