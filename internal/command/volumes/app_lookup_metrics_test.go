package volumes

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

// With no --app, FLY_APP or fly.toml, these commands look the app up from the
// volume ID. That app has to be reported with the command's metrics like any
// other. The name is recorded once per process and never cleared, so each
// case looks up a different app name.
func TestAppLookedUpFromVolumeIsRecordedInMetrics(t *testing.T) {
	for _, tc := range []struct {
		name string
		app  string
		cmd  func() *cobra.Command
		run  func(context.Context) error
		args []string
	}{
		{name: "update", app: "app-from-update", cmd: newUpdate, run: runUpdate, args: []string{"vol_1"}},
		{name: "show", app: "app-from-show", cmd: newShow, run: runShow, args: []string{"vol_1"}},
		{name: "destroy", app: "app-from-destroy", cmd: newDestroy, run: runDestroy, args: []string{"--yes", "vol_1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := tc.cmd()
			require.NoError(t, cmd.ParseFlags(tc.args))

			ios, _, _, _ := iostreams.Test()
			ctx := iostreams.NewContext(context.Background(), ios)
			ctx = config.NewContext(ctx, &config.Config{})
			ctx = flag.NewContext(ctx, cmd.Flags())
			ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
				GetAppNameFromVolumeFunc: func(context.Context, string) (*string, error) {
					return fly.Pointer(tc.app), nil
				},
			})
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				UpdateVolumeFunc: func(_ context.Context, _, id string, _ fly.UpdateVolumeRequest) (*fly.Volume, error) {
					return &fly.Volume{ID: id}, nil
				},
				GetVolumeFunc: func(_ context.Context, _, id string) (*fly.Volume, error) {
					return &fly.Volume{ID: id}, nil
				},
				DeleteVolumeFunc: func(_ context.Context, _, id string) (*fly.Volume, error) {
					return &fly.Volume{ID: id}, nil
				},
			})

			require.NoError(t, tc.run(ctx))
			require.Equal(t, tc.app, metrics.AppName())
		})
	}
}
