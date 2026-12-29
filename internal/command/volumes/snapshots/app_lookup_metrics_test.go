package snapshots

import (
	"context"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/metrics"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestSnapshotCommandsRecordAppFromVolume(t *testing.T) {
	for _, tc := range []struct {
		cmd *cobra.Command
		run func(context.Context) error
	}{
		{newCreate(), create},
		{newList(), runList},
	} {
		t.Run(tc.cmd.Name(), func(t *testing.T) {
			require.NoError(t, tc.cmd.ParseFlags([]string{"vol_1"}))
			ios, _, out, _ := iostreams.Test()
			ctx := iostreams.NewContext(t.Context(), ios)
			ctx = config.NewContext(ctx, &config.Config{JSONOutput: true})
			ctx = flag.NewContext(ctx, tc.cmd.Flags())

			metrics.SetAppName("previous-app")
			ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
				GetAppNameFromVolumeFunc: func(_ context.Context, id string) (*string, error) {
					require.Equal(t, "vol_1", id)
					return fly.Pointer("resolved-app"), nil
				},
			})

			// Record the app before the request, which can itself fail.
			var called string
			check := func(operation, app, id string) {
				called = operation
				require.Equal(t, "vol_1", id)
				require.Equal(t, "resolved-app", app)
				require.Equal(t, app, metrics.AppName())
			}
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				CreateVolumeSnapshotFunc: func(_ context.Context, app, id string) error {
					check("create", app, id)
					return nil
				},
				GetVolumeSnapshotsFunc: func(_ context.Context, app, id string) ([]fly.VolumeSnapshot, error) {
					check("list", app, id)
					return []fly.VolumeSnapshot{{ID: "vs_1"}}, nil
				},
			})

			require.NoError(t, tc.run(ctx))
			require.Equal(t, tc.cmd.Name(), called)
			require.Equal(t, "resolved-app", metrics.AppName())
			if called == "list" {
				require.Contains(t, out.String(), "vs_1")
			}
		})
	}
}
