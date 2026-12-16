//go:build !windows

package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/AlecAivazis/survey/v2/terminal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func TestCreateNewNetworkConfirmation(t *testing.T) {
	stop := errors.New("stop at CreateApp")
	for _, tc := range []struct {
		name        string
		answer      string
		neverPrompt bool
		yes         bool
		wantErr     error
		wantCreates int
	}{
		{name: "decline", answer: "n"},
		{name: "default to no"},
		{name: "interrupt", answer: "\x03", wantErr: terminal.InterruptErr},
		{name: "accept", answer: "y", wantErr: stop, wantCreates: 1},
		{name: "explicit yes", yes: true, wantErr: stop, wantCreates: 1},
		{name: "noninteractive", neverPrompt: true, wantErr: stop, wantCreates: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newCreate()
			args := []string{
				"--name", "my-pg", "--region", "iad", "--network", " pgnte ",
				"--vm-size", "shared-cpu-1x", "--initial-cluster-size", "1", "--volume-size", "10",
			}
			if tc.yes {
				args = append(args, "--yes")
			}
			require.NoError(t, cmd.ParseFlags(args))
			ios, stdout, stderr := mock.ConfirmationIO(tc.answer)
			ios.SetNeverPrompt(tc.neverPrompt)
			ctx := iostreams.NewContext(t.Context(), ios)
			ctx = flag.NewContext(ctx, cmd.Flags())
			ctx = config.NewContext(ctx, &config.Config{Organization: "my-org"})
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
				ListOrganizationsFunc: func(context.Context, bool) ([]uiex.Organization, error) {
					return []uiex.Organization{{Slug: "my-org"}}, nil
				},
			})
			creates := 0
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				GetRegionsFunc: func(context.Context) (*flaps.RegionData, error) {
					return &flaps.RegionData{Regions: []fly.Region{{Code: "iad"}}}, nil
				},
				ListAppsFunc: func(context.Context, flaps.ListAppsRequest) ([]flaps.App, error) {
					assert.False(t, tc.yes, "--yes should skip the network lookup")
					return []flaps.App{{Network: "pgnet"}}, nil
				},
				CreateAppFunc: func(_ context.Context, req flaps.CreateAppRequest) (*flaps.App, error) {
					creates++
					assert.Equal(t, "pgnte", req.Network)
					return nil, stop
				},
			})

			err := run(ctx)
			assert.Equal(t, tc.wantCreates, creates)
			assert.ErrorIs(t, err, tc.wantErr)
			if !tc.yes {
				assert.Contains(t, stderr.String(), `No apps in my-org are on network "pgnte"`)
			}
			const question = `Create the cluster on the new network "pgnte"?`
			if tc.neverPrompt || tc.yes {
				assert.NotContains(t, stdout.String(), question)
			} else {
				assert.Contains(t, stdout.String(), question)
			}
		})
	}
}
