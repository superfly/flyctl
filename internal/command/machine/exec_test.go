package machine

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestMachineExecExitStatus(t *testing.T) {
	for _, tc := range []struct {
		name     string
		exitCode int32
		json     bool
		wantCode int // 0 means no error
	}{
		{name: "success", exitCode: 0},
		{name: "failure", exitCode: 3, wantCode: 3},
		{name: "failure json", exitCode: 3, json: true, wantCode: 3},
		{name: "success json", exitCode: 0, json: true},
		{name: "out of range", exitCode: 300, wantCode: 255},
		{name: "negative", exitCode: -1, wantCode: 255},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &fly.Machine{ID: "abc", State: "started", Config: &fly.MachineConfig{}}
			resp := &fly.MachineExecResponse{ExitCode: tc.exitCode, StdOut: "out\n", StdErr: "err\n"}
			client := &mock.FlapsClient{
				GetFunc: func(context.Context, string, string) (*fly.Machine, error) { return m, nil },
				ExecFunc: func(context.Context, string, string, *fly.MachineExecRequest) (*fly.MachineExecResponse, error) {
					return resp, nil
				},
			}

			cmd := newMachineExec()
			require.NoError(t, cmd.Flags().Parse([]string{m.ID, "false"}))
			ios, _, out, errOut := iostreams.Test()
			ctx := iostreams.NewContext(t.Context(), ios)
			ctx = appconfig.WithName(ctx, "test")
			ctx = flapsutil.NewContextWithClient(ctx, client)
			ctx = flag.NewContext(ctx, cmd.Flags())
			ctx = config.NewContext(ctx, &config.Config{JSONOutput: tc.json})

			err := runMachineExec(ctx)
			if tc.wantCode == 0 {
				require.NoError(t, err)
			} else {
				var exitErr *flyerr.ExitCodeError
				require.ErrorAs(t, err, &exitErr)
				require.Equal(t, tc.wantCode, exitErr.Code)
			}

			if tc.json {
				var got fly.MachineExecResponse
				require.NoError(t, json.Unmarshal(out.Bytes(), &got))
				require.Equal(t, *resp, got)
				require.Empty(t, errOut.String())
			} else {
				// stdout carries only the remote command's stdout.
				require.Equal(t, "out\n", out.String())
				require.Equal(t, "err\n", errOut.String())
			}
		})
	}
}
