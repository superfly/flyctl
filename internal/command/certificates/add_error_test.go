package certificates

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/iostreams"
)

// Ensure failed certificate requests retain typed API evidence and a distinct
// operation fallback, preserving cancellation and withholding success output.
func TestCertificatesAddErrorEvidence(t *testing.T) {
	for _, status := range []int{403, 422, 0} {
		cause := errors.New("private-response-body")
		wantCode := "certificate_request_failed"
		if status == 0 {
			cause = context.Canceled
			wantCode = "canceled"
		}
		apiErr := &flaps.FlapsError{ResponseStatusCode: status, OriginalError: cause}
		cmd := newCertificatesAdd()
		require.NoError(t, cmd.Flags().Parse([]string{"private.example"}))
		ios, _, out, errOut := iostreams.Test()
		ctx := iostreams.NewContext(t.Context(), ios)
		ctx = flag.NewContext(ctx, cmd.Flags())
		ctx = appconfig.WithName(ctx, "private-app")
		ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{CreateACMECertificateFunc: func(_ context.Context, app string, req fly.CreateCertificateRequest) (*fly.CertificateDetailResponse, error) {
			require.Equal(t, "private-app", app)
			require.Equal(t, "private.example", req.Hostname)
			return nil, apiErr
		}})
		err := runCertificatesAdd(ctx)
		require.ErrorIs(t, err, apiErr)
		require.Equal(t, apiErr.Error(), err.Error())
		require.Equal(t, wantCode, tracing.WorkflowErrorCodeFor(err).String())
		require.Empty(t, out.String()+errOut.String())
	}
}
