package tracing

import (
	"context"
	"io"
	"net/http"
	"net/http/httptrace"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

func NewTransport(inner http.RoundTripper) http.RoundTripper {
	if inner == nil {
		inner = http.DefaultTransport
	}
	return &InstrumentedTransport{
		inner: inner,
	}
}

type InstrumentedTransport struct {
	inner http.RoundTripper
}

func (t *InstrumentedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	gp := otel.GetTextMapPropagator()
	ctx := req.Context()
	if span := trace.SpanFromContext(ctx); span.IsRecording() {
		hooks, finish := transportTrace(req, span)
		defer finish()
		ctx = httptrace.WithClientTrace(ctx, hooks)
	}
	req = req.Clone(ctx)

	gp.Inject(req.Context(), propagation.HeaderCarrier(req.Header))

	resp, err := t.inner.RoundTrip(withDNSTrace(req))
	observeLookup(ctx, err)
	if err != nil {
		recordHTTPFailure(req.Context(), "round_trip", err)
		RecordCancellation(req.Context(), trace.SpanFromContext(req.Context()))
		return resp, err
	}

	if resp != nil {
		recordHTTPResponse(ctx, resp)
	}
	if resp != nil && resp.Body != nil {
		resp.Body = &cancellationBody{ReadCloser: resp.Body, ctx: req.Context()}
	}

	return resp, err
}

// Observe cancellation during response reads before otelhttp ends the HTTP span.
type cancellationBody struct {
	io.ReadCloser
	ctx  context.Context
	read int64
}

func (b *cancellationBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.read += int64(n)
	if err != nil {
		if err != io.EOF {
			recordHTTPFailure(b.ctx, "response_body", err)
			trace.SpanFromContext(b.ctx).SetAttributes(attribute.Int64("http.client.body_bytes_read", b.read))
		}
		RecordCancellation(b.ctx, trace.SpanFromContext(b.ctx))
	}

	return n, err
}

// NewAPITransport applies the standard tracing layers to a Fly API transport.
func NewAPITransport(base http.RoundTripper) http.RoundTripper {
	return otelhttp.NewTransport(NewTransport(base))
}
