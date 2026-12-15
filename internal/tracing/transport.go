package tracing

import (
	"context"
	"io"
	"net/http"
	"net/http/httptrace"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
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
	if err != nil {
		RecordCancellation(req.Context(), trace.SpanFromContext(req.Context()))
		return resp, err
	}

	if resp != nil && resp.Body != nil {
		resp.Body = &cancellationBody{ReadCloser: resp.Body, ctx: req.Context()}
	}

	return resp, err
}

// Observe cancellation during response reads before otelhttp ends the HTTP span.
type cancellationBody struct {
	io.ReadCloser
	ctx context.Context
}

func (b *cancellationBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		RecordCancellation(b.ctx, trace.SpanFromContext(b.ctx))
	}
	return n, err
}

// NewAPITransport applies the standard tracing layers to a Fly API transport.
func NewAPITransport(base http.RoundTripper) http.RoundTripper {
	return otelhttp.NewTransport(NewTransport(base))
}
