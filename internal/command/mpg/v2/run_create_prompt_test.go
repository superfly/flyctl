//go:build !windows

package cmdv2

import (
	"context"
	"testing"

	"github.com/AlecAivazis/survey/v2/terminal"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestRunCreate_InteractiveRegionOptions(t *testing.T) {
	ctx, _ := createTestContext(t, "")
	streams, stdout, _ := mock.PromptIO("\x03") // Interrupt after the picker renders.
	ctx = iostreams.NewContext(ctx, streams)
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		GetRegionsFunc: func(context.Context) (*flaps.RegionData, error) {
			return &flaps.RegionData{Regions: sampleRegions()}, nil
		},
	})

	err := RunCreate(ctx, "my-org", sampleParams(), samplePlan())
	require.ErrorIs(t, err, terminal.InterruptErr)
	menu := stdout.String()
	require.Contains(t, menu, "Select a region for your Managed Postgres cluster")
	require.Contains(t, menu, "(iad)")
	require.Contains(t, menu, "(lax)")
	require.NotContains(t, menu, "(ord)")
	require.NotContains(t, menu, "(sfo)")
}
