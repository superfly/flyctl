package ips

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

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

// Ensure allocation diagnostics never export arbitrary address types or network values.
func TestAllocationFailureScope(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)).Tracer("test")
	for i, tc := range []struct {
		typ      flaps.IPAssignmentType
		regional bool
		label    string
	}{
		{flaps.IPAssignmentTypeSharedV4, false, "shared_v4"},
		{flaps.IPAssignmentTypeV4, true, "dedicated_v4"},
		{flaps.IPAssignmentTypePrivateV6, false, "private_v6"},
		{flaps.IPAssignmentTypeV6, true, "public_v6"},
		{"private-network", false, "unknown"},
	} {
		ctx, span := tracer.Start(t.Context(), "workflow.allocate_ip")
		recordAllocationFailure(ctx, tc.typ, tc.regional)
		span.End()
		attrs := rec.Ended()[i].Attributes()
		require.Len(t, attrs, 2)
		require.Equal(t, tc.label, attrs[0].Value.AsString())
		require.Equal(t, tc.regional, attrs[1].Value.AsBool())
	}
}
