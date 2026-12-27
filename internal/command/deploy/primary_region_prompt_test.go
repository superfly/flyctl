//go:build !windows

package deploy

import (
	"context"
	"os"
	"testing"

	"github.com/AlecAivazis/survey/v2/terminal"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestDeprecatedRegionPrompt(t *testing.T) {
	for _, key := range []string{"CI", "GITHUB_ACTIONS", "CONTINUOUS_INTEGRATION", "BUILD_NUMBER", "RUN_ID"} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}
	for _, tc := range []struct {
		name, keys string
		prompt     bool
	}{
		{"accept", "y\r", true},
		{"decline by default", "\r", true},
		{"interrupt", "\x03", true},
		{"--yes", "", false},
		{"CI", "", false},
		{"no prompt", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			md := testMachineDeploymentForSetMachines(t, "rolling", nil, nil)
			md.appConfig.PrimaryRegion = "xyz"
			ios, out, _ := mock.PromptIO(tc.keys)
			md.io = ios
			cmd := New()
			switch tc.name {
			case "--yes":
				require.NoError(t, cmd.ParseFlags([]string{"--yes"}))
			case "CI":
				t.Setenv("CI", "true")
			case "no prompt":
				ios.SetNeverPrompt(true)
			}
			ctx := flagctx.NewContext(iostreams.NewContext(t.Context(), ios), cmd.Flags())
			require.NoError(t, md.setMachinesForDeployment(ctx))
			md.flapsClient.(*mock.FlapsClient).GetRegionsFunc = func(context.Context) (*flaps.RegionData, error) { return deprecatedRegions, nil }
			err := md.checkPrimaryRegion(ctx)
			if tc.prompt {
				require.Contains(t, out.String(), "Try deploying to xyz")
			} else {
				require.Empty(t, out.String())
			}
			switch tc.keys {
			case "\r":
				require.True(t, flyerr.IsExpected(err))
				require.Contains(t, flyerr.GetErrorSuggestion(err), "--primary-region")
			case "\x03":
				require.ErrorIs(t, err, terminal.InterruptErr)
			default:
				require.NoError(t, err)
			}
			require.Equal(t, "xyz", md.appConfig.PrimaryRegion)
		})
	}
}
