package apps

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"

	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func TestCreateNormalizesNetworkName(t *testing.T) {
	for in, want := range map[string]string{
		"":           "",
		"default":    "",
		" default ":  "",
		" my-net\n":  "my-net",
		"custom-net": "custom-net",
	} {
		cmd := newCreate()
		require.NoError(t, cmd.Flags().Parse([]string{"my-app", "--network", in}))

		// Stop after the request is captured; the rest of the command is
		// unrelated to the network.
		stop := errors.New("stop")
		var got []string

		ios, _, _, _ := iostreams.Test()
		ctx := iostreams.NewContext(context.Background(), ios)
		ctx = flag.NewContext(ctx, cmd.Flags())
		ctx = config.NewContext(ctx, &config.Config{Organization: "my-org"})
		ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
			ListOrganizationsFunc: func(context.Context, bool) ([]uiex.Organization, error) {
				return []uiex.Organization{{Slug: "my-org"}}, nil
			},
		})
		ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
			CreateAppFunc: func(_ context.Context, req flaps.CreateAppRequest) (*flaps.App, error) {
				got = append(got, req.Network)
				return nil, stop
			},
		})

		require.ErrorIs(t, RunCreate(ctx), stop, "--network %q", in)
		assert.Equal(t, []string{want}, got, "--network %q", in)
	}
}
