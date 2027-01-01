package tracing

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Exercise the actual fly-go and HTTP spans of a lease refresh, and ensure
// that with WithFailuresOnly they are exported only when the request fails.
func TestFailuresOnlyExport(t *testing.T) {
	t.Setenv("FLY_FLAPS_BASE_URL", "http://flaps.test")
	both := []string{"POST", "flaps.machine_refresh_lease"}
	for _, tc := range []struct {
		name         string
		failuresOnly bool
		status       int // 0 means there is no response
		want         []string
	}{
		{name: "success", failuresOnly: true, status: http.StatusCreated},
		{name: "not found", failuresOnly: true, status: http.StatusNotFound, want: both},
		{name: "server error", failuresOnly: true, status: http.StatusServiceUnavailable, want: both},
		{name: "no response", failuresOnly: true, want: both},
		{name: "success of an ordinary call", status: http.StatusCreated, want: both},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exporter := tracetest.NewInMemoryExporter()
			provider := newTracerProvider(exporter, resource.Empty())
			defer provider.Shutdown(context.Background())
			defer otel.SetTracerProvider(otel.GetTracerProvider())
			otel.SetTracerProvider(provider)

			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if tc.status == 0 {
					return nil, errors.New("connection failed")
				}
				body := io.NopCloser(strings.NewReader(`{"status":"success","data":{"nonce":"n1"}}`))

				return &http.Response{StatusCode: tc.status, Header: make(http.Header), Body: body, Request: req}, nil
			})
			ctx := fly.WithoutHTTPRetries(t.Context())
			client, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{Transport: NewTransport(transport)})
			require.NoError(t, err)
			if tc.failuresOnly {
				ctx = WithFailuresOnly(ctx)
			}
			ttl := 13
			_, err = client.RefreshLease(ctx, "app", "machine", &ttl, "n1")
			require.Equal(t, tc.status == http.StatusCreated, err == nil, "refresh error: %v", err)

			require.NoError(t, provider.ForceFlush(t.Context()))
			var exported []string
			for _, span := range exporter.GetSpans() {
				exported = append(exported, span.Name)
			}
			require.Equal(t, tc.want, exported)
		})
	}
}

// Ensure a call that worked only after a retry is still exported.
func TestFailuresOnlyExportsRetriedCalls(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := newTracerProvider(exporter, resource.Empty())
	defer provider.Shutdown(context.Background())
	tracer := provider.Tracer("test")

	ctx := WithFailuresOnly(t.Context())
	_, retried := tracer.Start(ctx, "retried")
	retried.AddEvent("http.retry_decision")
	retried.End()
	_, clean := tracer.Start(ctx, "clean")
	clean.End()

	require.NoError(t, provider.ForceFlush(t.Context()))
	spans := exporter.GetSpans()
	require.Len(t, spans, 1)
	require.Equal(t, "retried", spans[0].Name)
}
