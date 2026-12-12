package mpgutil

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
)

func TestRegions(t *testing.T) {
	ctx := flapsutil.NewContextWithClient(context.Background(), &mock.FlapsClient{
		GetRegionsFunc: func(context.Context) (*flaps.RegionData, error) {
			return &flaps.RegionData{Regions: []fly.Region{
				{Code: "iad", MPGAvailable: true},
				{Code: "ord", MPGAvailable: true, Deprecated: true},
				{Code: "sfo"},
			}}, nil
		},
	})

	// Closing regions stay valid for an explicit request only.
	all, err := AllRegions(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"iad", "ord"}, codes(all))

	open, err := AvailableRegionCodes(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"iad"}, open)

	for code, want := range map[string]bool{"iad": true, "ord": false, "sfo": false} {
		ok, err := IsValidRegion(ctx, code)
		require.NoError(t, err)
		require.Equal(t, want, ok, code)
	}
}

func codes(regions []fly.Region) []string {
	out := make([]string, 0, len(regions))
	for _, r := range regions {
		out = append(out, r.Code)
	}
	return out
}
