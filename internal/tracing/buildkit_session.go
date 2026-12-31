package tracing

import (
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// Calls a builder makes back to flyctl to log in to a registry.
const (
	credentialsSpanName          = "moby.filesync.v1.Auth/Credentials"
	getTokenAuthoritySpanName    = "moby.filesync.v1.Auth/GetTokenAuthority"
	verifyTokenAuthoritySpanName = "moby.filesync.v1.Auth/VerifyTokenAuthority"
)

// registryAuthSpanFilter keeps routine registry login calls from being
// exported. Calls with any other outcome are still exported.
type registryAuthSpanFilter struct{ sdktrace.SpanProcessor }

func (f registryAuthSpanFilter) OnEnd(span sdktrace.ReadOnlySpan) {
	if routineRegistryAuth(span) {
		return
	}
	f.SpanProcessor.OnEnd(span)
}

func routineRegistryAuth(span sdktrace.ReadOnlySpan) bool {
	switch span.Name() {
	case credentialsSpanName:
		// The builder makes several per build, nearly always under a trace of
		// its own that we don't receive, so each one would be exported as a
		// separate trace holding a single short span.
		return rpcStatus(span.Attributes()) == "OK"
	case getTokenAuthoritySpanName, verifyTokenAuthoritySpanName:
		// flyctl's handlers return Unavailable only to decline client-side
		// tokens, which is their normal answer. The builder carries on without
		// them, but the span would be marked as an error.
		return rpcStatus(span.Attributes()) == "UNAVAILABLE"
	}

	return false
}

// rpcStatus reads the gRPC status, because server spans aren't marked as
// errors for every failure: a canceled call, for one, isn't.
func rpcStatus(attrs []attribute.KeyValue) string {
	for _, attr := range attrs {
		if attr.Key == "rpc.response.status_code" {
			return attr.Value.AsString()
		}
	}

	return ""
}
