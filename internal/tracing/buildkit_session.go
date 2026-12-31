package tracing

import (
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// credentialsSpanName is the call a builder makes back to flyctl to look up
// the login for a registry.
const credentialsSpanName = "moby.filesync.v1.Auth/Credentials"

// credentialsSpanFilter keeps successful credential lookups from being
// exported. The builder makes several per build, nearly always under a trace
// of its own that we don't receive, so each one is exported as a separate trace
// holding a single short span. Lookups with any other status are still exported.
type credentialsSpanFilter struct{ sdktrace.SpanProcessor }

func (f credentialsSpanFilter) OnEnd(span sdktrace.ReadOnlySpan) {
	if span.Name() == credentialsSpanName && rpcSucceeded(span.Attributes()) {
		return
	}
	f.SpanProcessor.OnEnd(span)
}

// rpcSucceeded reads the gRPC status, because server spans aren't marked as
// errors for every failure: a canceled call, for one, isn't.
func rpcSucceeded(attrs []attribute.KeyValue) bool {
	for _, attr := range attrs {
		if attr.Key == "rpc.response.status_code" {
			return attr.Value.AsString() == "OK"
		}
	}

	return false
}
