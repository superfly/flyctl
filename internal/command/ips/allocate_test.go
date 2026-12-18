package ips

import (
	"context"
	"errors"
	"fmt"
	"strings"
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
		recordAllocationFailure(ctx, tc.typ, tc.regional, errors.New("private"))
		span.End()
		attrs := rec.Ended()[i].Attributes()
		require.Len(t, attrs, 3)
		require.Equal(t, tc.label, attrs[0].Value.AsString())
		require.Equal(t, tc.regional, attrs[1].Value.AsBool())
		require.Equal(t, "unknown", attrs[2].Value.AsString())
	}
}

// Ensure the actual allocation return path distinguishes known 422 responses
// without exposing response text, the selected app, or the private network.
func TestAllocationRefusal(t *testing.T) {
	const billing = `{"error":"Your organization has no payment method. Add a payment method to continue: https://fly.io/dashboard/private-org/billing"}`
	api := func(code int, body string) error {
		return fmt.Errorf("failed to add ip to app: %w", &flaps.FlapsError{ResponseStatusCode: code, ResponseBody: []byte(body)})
	}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{api(422, billing), "billing"},
		{api(422, billing+strings.Repeat(" ", 4096)), "unknown"},
		{api(422, `{"error":"Org has reached its IP address limit within the last hour"}`), "hourly_limit"},
		{api(422, `{"error":"reached the maximum (65536) number of ipv6 for your app!"}`), "ipv6_limit"},
		{api(422, `{"error":"Unable to assign IPv4 in ams region, please contact billing@fly.io"}`), "ipv4_unavailable"},
		{api(422, `{"error":"Your organization has no payment method. Add a payment method to continue: https://private.invalid"}`), "unknown"},
		{api(422, `{"error":"private"`), "unknown"},
		{api(403, billing), "unknown"},
		{errors.Join(api(422, billing), context.Canceled), "unknown"},
	} {
		rec := tracetest.NewSpanRecorder()
		ctx, span := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)).Tracer("test").Start(t.Context(), "allocate_ip")
		ctx = appconfig.WithName(ctx, "private-app")
		ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{AssignIPFunc: func(context.Context, string, flaps.AssignIPRequest) (*flaps.AssignIPResponse, error) {
			return nil, tc.err
		}})
		got := runAllocateIPAddress(ctx, flaps.IPAssignmentTypePrivateV6, "private-org", "private-network")
		span.End()
		require.Same(t, tc.err, got)
		values := map[string]string{}
		for _, a := range rec.Ended()[0].Attributes() {
			values[string(a.Key)] = a.Value.Emit()
		}
		require.Equal(t, map[string]string{"ip.allocation.type": "private_v6", "ip.allocation.regional": "false", "ip.allocation.refusal": tc.want}, values)
	}
}
