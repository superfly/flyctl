package ips

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"

	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
)

func TestAllocatePrivateV6NormalizesNetworkName(t *testing.T) {
	for in, want := range map[string]string{
		"":           "",
		"default":    "",
		" default ":  "",
		" my-net\n":  "my-net",
		"custom-net": "custom-net",
	} {
		cmd := newAllocatev6()
		require.NoError(t, cmd.Flags().Parse([]string{"--private", "--network", in}))

		var got []string

		ctx := flag.NewContext(context.Background(), cmd.Flags())
		ctx = appconfig.WithName(ctx, "my-app")
		ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
			AssignIPFunc: func(_ context.Context, _ string, req flaps.AssignIPRequest) (*flaps.AssignIPResponse, error) {
				got = append(got, req.Network)
				return &flaps.AssignIPResponse{}, nil
			},
		})

		require.NoError(t, runAllocateIPAddressV6(ctx), "--network %q", in)
		assert.Equal(t, []string{want}, got, "--network %q", in)
	}
}
