package machine

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"

	"github.com/superfly/flyctl/internal/appconfig"
	tracecmd "github.com/superfly/flyctl/internal/command/trace"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestMachineExecExitStatus(t *testing.T) {
	for _, tc := range []struct {
		name     string
		json     bool
		exitCode int32
	}{
		{"success", false, 0},
		{"failure", false, 3},
		{"json success", true, 0},
		{"json failure", true, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newMachineExec()
			require.NoError(t, cmd.ParseFlags([]string{"m1", "false"}))
			ios, _, out, errOut := iostreams.Test()
			ctx := iostreams.NewContext(flag.NewContext(t.Context(), cmd.Flags()), ios)
			ctx = config.NewContext(ctx, &config.Config{JSONOutput: tc.json})
			ctx = appconfig.WithName(ctx, "app")
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				GetAppFunc: func(_ context.Context, app string) (*flaps.App, error) { return &flaps.App{Name: app}, nil },
				GetFunc: func(_ context.Context, _, id string) (*fly.Machine, error) {
					return &fly.Machine{ID: id, State: "started", HostStatus: fly.HostStatusOk}, nil
				},
				ExecFunc: func(context.Context, string, string, *fly.MachineExecRequest) (*fly.MachineExecResponse, error) {
					return &fly.MachineExecResponse{ExitCode: tc.exitCode, StdOut: "out\n", StdErr: "err\n"}, nil
				},
			})

			err := runMachineExec(ctx)
			if tc.exitCode == 0 {
				require.NoError(t, err)
			} else {
				var exit *tracecmd.ExitError
				require.ErrorAs(t, err, &exit)
				require.Equal(t, int(tc.exitCode), exit.Code)
			}
			require.Contains(t, out.String(), "out")
			if !tc.json {
				require.Contains(t, errOut.String(), "err")
			}
		})
	}
}
