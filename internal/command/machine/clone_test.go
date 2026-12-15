package machine

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestCloneCarriesOverMountAutoExtendSettings(t *testing.T) {
	const newVolumeID = "vol_clone"

	tests := []struct {
		name   string
		attach bool
		source fly.MachineMount
		want   fly.MachineMount
	}{
		{
			name: "percentage growth",
			source: fly.MachineMount{
				Volume:                 "vol_source",
				Name:                   "pgdata",
				Path:                   "/data",
				SizeGb:                 10,
				ExtendThresholdPercent: 70,
				AddSizePercent:         20,
				MinAddSizeGb:           5,
				SizeGbLimit:            1000,
			},
			want: fly.MachineMount{
				Volume:                 newVolumeID,
				Path:                   "/data",
				ExtendThresholdPercent: 70,
				AddSizePercent:         20,
				MinAddSizeGb:           5,
				SizeGbLimit:            1000,
			},
		},
		{
			name: "fixed growth",
			source: fly.MachineMount{
				Volume:                 "vol_source",
				Name:                   "data",
				Path:                   "/data",
				SizeGb:                 10,
				ExtendThresholdPercent: 80,
				AddSizeGb:              3,
				SizeGbLimit:            100,
			},
			want: fly.MachineMount{
				Volume:                 newVolumeID,
				Path:                   "/data",
				ExtendThresholdPercent: 80,
				AddSizeGb:              3,
				SizeGbLimit:            100,
			},
		},
		{
			name: "no auto-extend",
			source: fly.MachineMount{
				Volume: "vol_source",
				Name:   "data",
				Path:   "/data",
				SizeGb: 10,
			},
			want: fly.MachineMount{
				Volume: newVolumeID,
				Path:   "/data",
			},
		},
		{
			name:   "attach existing volume in requested region",
			attach: true,
			source: fly.MachineMount{Volume: "vol_source", Path: "/data"},
			want:   fly.MachineMount{Volume: newVolumeID, Path: "/data"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := &fly.Machine{
				ID:         "source",
				Region:     "lax",
				HostStatus: fly.HostStatusOk,
				Config: &fly.MachineConfig{
					Image:      "example/image:latest",
					Mounts:     []fly.MachineMount{tt.source},
					CacheDrive: &fly.MachineCacheDrive{SizeMB: 1024, Path: "/cache"},
				},
			}

			var launched fly.LaunchMachineInput
			client := &mock.FlapsClient{
				GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
					return source, nil
				},
				GetVolumeFunc: func(_ context.Context, _, id string) (*fly.Volume, error) {
					assert.Equal(t, newVolumeID, id)
					return &fly.Volume{ID: id, Region: "fra"}, nil
				},
				CreateVolumeFunc: func(_ context.Context, _ string, input fly.CreateVolumeRequest) (*fly.Volume, error) {
					assert.False(t, tt.attach)
					assert.Equal(t, "fra", input.Region)
					return &fly.Volume{ID: newVolumeID}, nil
				},
				LaunchFunc: func(_ context.Context, _ string, input fly.LaunchMachineInput) (*fly.Machine, error) {
					launched = input
					return &fly.Machine{ID: "clone"}, nil
				},
			}

			cmd := newClone()
			args := []string{source.ID, "--region", " FRA ", "--detach"}
			if tt.attach {
				args = append(args, "--attach-volume", newVolumeID)
			}
			require.NoError(t, cmd.Flags().Parse(args))

			ios, _, _, _ := iostreams.Test()
			ctx := iostreams.NewContext(context.Background(), ios)
			ctx = flag.NewContext(ctx, cmd.Flags())
			ctx = appconfig.WithName(ctx, "my-app")
			ctx = flapsutil.NewContextWithClient(ctx, client)

			require.NoError(t, runMachineClone(ctx))

			require.NotNil(t, launched.Config)
			assert.Equal(t, "fra", launched.Region)
			assert.Equal(t, []fly.MachineMount{tt.want}, launched.Config.Mounts)
			assert.Equal(t, source.Config.CacheDrive, launched.Config.CacheDrive)
			assert.NotSame(t, source.Config.CacheDrive, launched.Config.CacheDrive)
		})
	}
}
