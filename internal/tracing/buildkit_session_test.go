package tracing

import (
	"context"
	"strings"
	"testing"

	"github.com/moby/buildkit/session/auth"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Ensure only successful credential lookups are left out of the export.
func TestCredentialsSpansExport(t *testing.T) {
	credentials := strings.TrimPrefix(auth.Auth_Credentials_FullMethodName, "/")
	fetchToken := strings.TrimPrefix(auth.Auth_FetchToken_FullMethodName, "/")
	exporter := tracetest.NewInMemoryExporter()
	provider := newTracerProvider(exporter, resource.Empty())
	defer provider.Shutdown(context.Background())

	for _, call := range []struct{ name, status string }{
		{credentials, "OK"},
		{credentials, "UNAVAILABLE"},
		{credentials, "CANCELLED"},
		{credentials, ""},
		{fetchToken, "OK"},
	} {
		_, span := provider.Tracer("test").Start(t.Context(), call.name)
		if call.status != "" {
			span.SetAttributes(attribute.String("rpc.response.status_code", call.status))
		}
		span.End()
	}
	require.NoError(t, provider.ForceFlush(t.Context()))

	var exported []string
	for _, span := range exporter.GetSpans() {
		exported = append(exported, span.Name+" "+attrValue(span.Attributes, "rpc.response.status_code"))
	}
	require.Equal(t, []string{
		credentials + " UNAVAILABLE",
		credentials + " CANCELLED",
		credentials + " ",
		fetchToken + " OK",
	}, exported)
}
