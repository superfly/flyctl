package deploy

import (
	"context"
	"errors"
	"testing"

	gatewaypb "github.com/moby/buildkit/frontend/gateway/pb"
	pkgerrors "github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/build/imgsrc"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func TestCanRetryBuild(t *testing.T) {
	ctx := context.Background()

	// The builder couldn't be reached over WireGuard: HTTPS might work.
	assert.True(t, canRetryBuild(ctx, errors.New("failed building options: tunnel unavailable")))

	// An unconfirmed create may have allocated a builder already.
	assert.False(t, canRetryBuild(ctx, pkgerrors.Wrap(imgsrc.ErrBuilderIdentity, "starting heartbeat")))

	// The builder ran the build and a RUN step failed: HTTPS would fail the same way.
	runFailed := pkgerrors.Wrap(&gatewaypb.ExitError{ExitCode: 1}, `process "/bin/sh -c npm run build" did not complete successfully`)
	assert.False(t, canRetryBuild(ctx, pkgerrors.Wrap(runFailed, "error building")))

	// A registry transport error has already had its one chance to recover the push.
	assert.False(t, canRetryBuild(ctx, pkgerrors.Wrap(imgsrc.ErrRegistryBlobTimeout, "push failed")))
	assert.False(t, canRetryBuild(ctx, pkgerrors.Wrap(imgsrc.ErrRegistryLayerWrite, "push failed")))

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	assert.False(t, canRetryBuild(canceled, errors.New("error building: context canceled")))
}

func TestHTTPSFailoverError(t *testing.T) {
	wireguardErr := errors.New("remote builder app unavailable")

	// An older builder refused the HTTPS retry, so the WireGuard error is the one to fix.
	refused := errors.New(`connection error: desc = "transport: Error while dialing: unable to upgrade to h2c, received 500"`)
	err := httpsFailoverError(wireguardErr, refused)
	require.ErrorIs(t, err, wireguardErr)
	assert.Equal(t, "remote builder app unavailable\nRetrying the build over HTTPS failed too: "+refused.Error(), err.Error())

	// The retry reached the builder and failed there: that's the error that matters now.
	buildFailed := errors.New("error building: failed to solve: exit code: 1")
	assert.Equal(t, buildFailed, httpsFailoverError(wireguardErr, buildFailed))

	assert.NoError(t, httpsFailoverError(wireguardErr, nil))
}

// Ensure a refused HTTPS upgrade remains distinguishable from a skipped
// failover or a second build failure without copying daemon messages.
func TestBuilderFailoverTrace(t *testing.T) {
	refused := errors.New("private: unable to upgrade to h2c, received 500")
	for _, tc := range []struct {
		mode    string
		enabled bool
		err     error
		outcome string
	}{
		{"none", false, refused, "skipped"},
		{"https", true, refused, "https_unsupported"},
		{"https", true, errors.New("private: builder failed"), "failed"},
		{"https", true, nil, "succeeded"},
	} {
		_, span := sdktrace.NewTracerProvider().Tracer("test").Start(t.Context(), "deploy")
		recordBuilderFailover(span, true, tc.enabled, true, false, tc.mode, tc.err)
		span.End()
		events := span.(sdktrace.ReadOnlySpan).Events()
		require.Len(t, events, 1)
		require.Contains(t, events[0].Attributes, attribute.String("builder.failover.outcome", tc.outcome))
		require.Contains(t, events[0].Attributes, attribute.Bool("builder.failover.https_eligible", tc.enabled))
		for _, a := range events[0].Attributes {
			require.NotContains(t, a.Value.AsString(), "private")
		}
	}
}
