package postgres

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"

	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestRestoreSettingsFrom(t *testing.T) {
	yes := true
	for _, tc := range []struct {
		name          string
		config        *fly.MachineConfig
		wantAutostart bool
		wantErr       bool
	}{
		{"copies autostart", &fly.MachineConfig{Services: []fly.MachineService{{Autostart: &yes}}, Mounts: []fly.MachineMount{{SizeGb: 10}}}, true, false},
		{"no services", &fly.MachineConfig{Mounts: []fly.MachineMount{{SizeGb: 10}}}, false, false},
		{"autostart unset", &fly.MachineConfig{Services: []fly.MachineService{{}}, Mounts: []fly.MachineMount{{SizeGb: 10}}}, false, false},
		{"no volume", &fly.MachineConfig{}, false, true},
		{"no config", nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			autostart, size, err := restoreSettingsFrom(&fly.Machine{ID: "m1", Config: tc.config})
			if tc.wantErr {
				require.Error(t, err)

				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantAutostart, autostart)
			require.Equal(t, 10, size)
		})
	}
}

func TestFormatReal(t *testing.T) {
	require.Equal(t, "0.5", formatReal("0.5"))
	require.Equal(t, "not-a-number", formatReal("not-a-number"))
}

func TestListJSONWithNoClusters(t *testing.T) {
	ios, _, out, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), ios)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: true})
	ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
		GetAppsFunc: func(context.Context, *string) ([]fly.App, error) { return nil, nil },
	})

	require.NoError(t, runList(ctx))
	require.JSONEq(t, "[]", out.String())
}
