package prompt

import (
	"context"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
)

func TestMultiRegionFromFlag(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		want        []string
		wantErr     string
	}{
		{"codes", "ord,iad", []string{"iad", "ord"}, ""},
		{"spaces and trailing comma", " ord, iad,", []string{"iad", "ord"}, ""},
		{"typo", "odr", nil, "region odr not found"},
		{"typo next to a valid code", "ord,iadd", nil, "region iadd not found"},
		{"upper case", "ORD,Iad", []string{"iad", "ord"}, ""},
		// Dropping it would remove an existing replica in fly redis update.
		{"excluded region", "ord,lhr", nil, "region lhr can't be used for --replica-regions"},
		{"only an excluded region", "lhr", nil, "region lhr can't be used for --replica-regions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := regionFlagContext(t, "replica-regions", tc.value)

			regions, err := MultiRegion(ctx, "", false, nil, []string{"lhr"}, "replica-regions")
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)

				return
			}
			require.NoError(t, err)
			var codes []string
			for _, r := range *regions {
				codes = append(codes, r.Code)
			}
			require.ElementsMatch(t, tc.want, codes)
		})
	}
}

// A replica already in a deprecated region must be keepable via
// --replica-regions; a deprecated region that isn't already in use must not
// become selectable.
func TestMultiRegionDeprecatedCurrentRegion(t *testing.T) {
	ctx := regionFlagContext(t, "replica-regions", "ord,xyz")

	regions, err := MultiRegion(ctx, "", false, []string{"xyz"}, []string{"lhr"}, "replica-regions")
	require.NoError(t, err)

	var codes []string
	for _, r := range *regions {
		codes = append(codes, r.Code)
	}
	require.ElementsMatch(t, []string{"ord", "xyz"}, codes)

	ctx = regionFlagContext(t, "replica-regions", "xyz")

	_, err = MultiRegion(ctx, "", false, nil, []string{"lhr"}, "replica-regions")
	require.EqualError(t, err, "region xyz can't be used for --replica-regions")
}

func TestRegionFromFlag(t *testing.T) {
	ctx := regionFlagContext(t, "region", " OrD ")
	region, err := Region(ctx, false, RegionParams{})
	require.NoError(t, err)
	require.Equal(t, "ord", region.Code)
}

// PlatformRegions caches the first response, so both prompts share a region list.
func regionFlagContext(t *testing.T, name, value string) context.Context {
	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	flags.String(name, value, "")
	ctx := flag.NewContext(t.Context(), flags)
	return flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		GetRegionsFunc: func(context.Context) (*flaps.RegionData, error) {
			return &flaps.RegionData{Regions: []fly.Region{
				{Code: "iad", Name: "Ashburn"}, {Code: "lhr", Name: "London"}, {Code: "ord", Name: "Chicago"},
				{Code: "xyz", Name: "Deprecatedville", Deprecated: true},
			}}, nil
		},
	})
}

func TestRegionKeepsBlankConfiguredRegion(t *testing.T) {
	ctx := regionFlagContext(t, "region", "")
	ctx = config.NewContext(ctx, &config.Config{Region: " \t"})
	_, err := Region(ctx, false, RegionParams{})
	require.EqualError(t, err, "region  \t not found")
}
