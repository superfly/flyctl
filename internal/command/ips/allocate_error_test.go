package ips

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/iostreams"
)

// Ensure failed IP allocation retains the typed API error and an operation
// fallback, while cancellation keeps its code and no success output is written.
func TestAllocateIPAddressErrorEvidence(t *testing.T) {
	for _, status := range []int{403, 422, 0} {
		cause := errors.New("private-response-body")
		wantCode := "ip_allocation_failed"
		if status == 0 {
			cause = context.Canceled
			wantCode = "canceled"
		}
		apiErr := &flaps.FlapsError{ResponseStatusCode: status, OriginalError: cause}
		cmd := newAllocatev6()
		require.NoError(t, cmd.Flags().Parse([]string{"--region", "iad"}))
		ios, _, out, errOut := iostreams.Test()
		ctx := iostreams.NewContext(t.Context(), ios)
		ctx = flag.NewContext(ctx, cmd.Flags())
		ctx = appconfig.WithName(ctx, "private-app")
		ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{AssignIPFunc: func(_ context.Context, app string, req flaps.AssignIPRequest) (*flaps.AssignIPResponse, error) {
			require.Equal(t, "private-app", app)
			require.Equal(t, flaps.IPAssignmentTypeV6, req.Type)
			require.Equal(t, "iad", req.Region)
			return nil, apiErr
		}})
		err := runAllocateIPAddressV6(ctx)
		require.ErrorIs(t, err, apiErr)
		require.Equal(t, apiErr.Error(), err.Error())
		require.Equal(t, wantCode, tracing.WorkflowErrorCodeFor(err).String())
		require.Empty(t, out.String()+errOut.String())
	}
}
