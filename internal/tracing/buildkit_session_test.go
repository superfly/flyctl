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

// Ensure only routine registry login calls are left out of the export: successful
// credential lookups, and flyctl declining client-side tokens.
func TestRegistryAuthSpansExport(t *testing.T) {
	credentials := strings.TrimPrefix(auth.Auth_Credentials_FullMethodName, "/")
	getAuthority := strings.TrimPrefix(auth.Auth_GetTokenAuthority_FullMethodName, "/")
	verifyAuthority := strings.TrimPrefix(auth.Auth_VerifyTokenAuthority_FullMethodName, "/")
	fetchToken := strings.TrimPrefix(auth.Auth_FetchToken_FullMethodName, "/")
	exporter := tracetest.NewInMemoryExporter()
	provider := newTracerProvider(exporter, resource.Empty())
	defer provider.Shutdown(context.Background())

	for _, call := range []struct{ name, status string }{
		{credentials, "OK"},
		{credentials, "UNAVAILABLE"},
		{credentials, "CANCELLED"},
		{credentials, ""},
		{getAuthority, "UNAVAILABLE"},
		{getAuthority, "OK"},
		{getAuthority, "UNKNOWN"},
		{verifyAuthority, "UNAVAILABLE"},
		{verifyAuthority, "CANCELLED"},
		{fetchToken, "OK"},
		{fetchToken, "UNAVAILABLE"},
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
		getAuthority + " OK",
		getAuthority + " UNKNOWN",
		verifyAuthority + " CANCELLED",
		fetchToken + " OK",
		fetchToken + " UNAVAILABLE",
	}, exported)
}
