package tracing

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// Ensure only spans that fail because their race was decided are left out of
// the export.
func TestLostRaceSpansExport(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := newTracerProvider(exporter, resource.Empty())
	defer provider.Shutdown(context.Background())
	tracer := provider.Tracer("test")
	wait := func(ctx context.Context, name string) trace.Span {
		_, span := tracer.Start(ctx, "flaps.machine_wait", trace.WithAttributes(attribute.String("case", name)))
		return span
	}
	fail := func(span trace.Span) {
		span.AddEvent("http.retry_decision", trace.WithAttributes(attribute.String("http.error.kind", "canceled")))
		span.SetStatus(codes.Error, "failed")
		span.End()
	}

	race, decided := WithRace(t.Context())
	fail(wait(race, "failed before the answer"))
	lost := wait(race, "lost")
	retried := wait(race, "retried")
	retried.AddEvent("http.retry_decision", trace.WithAttributes(attribute.String("http.error.kind", "timeout")))
	_, unrelated := tracer.Start(race, "flaps.machine_get", trace.WithAttributes(attribute.String("case", "unrelated failure")))
	ownCtx, cancelOwn := context.WithCancelCause(race)
	own := wait(ownCtx, "failed on its own")
	cancelOwn(errors.New("own failure"))
	late := wait(race, "succeeded after the answer")
	decided()
	fail(lost)
	fail(retried)
	fail(unrelated)
	fail(own)
	late.End()

	parent, interrupt := context.WithCancel(t.Context())
	race, decided = WithRace(parent)
	interrupted := wait(race, "interrupted")
	interrupt()
	decided()
	fail(interrupted)

	fail(wait(t.Context(), "outside a race"))

	require.NoError(t, provider.ForceFlush(t.Context()))
	var exported []string
	for _, span := range exporter.GetSpans() {
		exported = append(exported, attrValue(span.Attributes, "case"))
	}
	require.Equal(t, []string{
		"failed before the answer",
		"retried",
		"unrelated failure",
		"failed on its own",
		"succeeded after the answer",
		"interrupted",
		"outside a race",
	}, exported)
}

// Exercise the actual fly-go and HTTP spans. Cancel either before the
// response or while fly-go reads the error body to decide what to do next.
func TestLosingWaitResponse(t *testing.T) {
	t.Setenv("FLY_FLAPS_BASE_URL", "http://flaps.test")
	for _, tc := range []struct {
		name      string
		status    int
		dnsErr    *net.DNSError
		dialErr   error
		retryConn bool
	}{
		{name: "canceled"},
		{name: "canceled DNS", dnsErr: &net.DNSError{Err: context.Canceled.Error(), UnwrapErr: context.Canceled}},
		{name: "failed DNS", dnsErr: &net.DNSError{Err: "no such host", IsNotFound: true}},
		{name: "failed dial", dialErr: errors.New("dial failed")},
		{name: "stale connection", retryConn: true},
		{name: "forbidden", status: http.StatusForbidden},
		{name: "retry", status: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exporter := tracetest.NewInMemoryExporter()
			provider := newTracerProvider(exporter, resource.Empty())
			defer provider.Shutdown(context.Background())
			defer otel.SetTracerProvider(otel.GetTracerProvider())
			otel.SetTracerProvider(provider)

			ctx, decided := WithRace(t.Context())
			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if err := req.Context().Err(); err != nil {
					return nil, err
				}
				if tc.status == 0 {
					hooks := httptrace.ContextClientTrace(req.Context())
					hooks.GetConn("flaps.test:80")
					if tc.dnsErr != nil {
						hooks.DNSStart(httptrace.DNSStartInfo{Host: req.URL.Hostname()})
						decided()
						hooks.DNSDone(httptrace.DNSDoneInfo{Err: tc.dnsErr})

						return nil, &net.OpError{Op: "dial", Net: "tcp", Err: tc.dnsErr}
					}
					if tc.retryConn {
						hooks.GetConn("flaps.test:80")
					}
					hooks.ConnectStart("tcp", "127.0.0.1:80")
					hooks.ConnectDone("tcp", "127.0.0.1:80", tc.dialErr)
					decided()

					return nil, req.Context().Err()
				}
				body := io.NopCloser(readFunc(func([]byte) (int, error) {
					decided()

					return 0, req.Context().Err()
				}))

				return &http.Response{StatusCode: tc.status, Header: make(http.Header), Body: body, Request: req}, nil
			})
			client, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{Transport: NewTransport(transport)})
			require.NoError(t, err)
			require.Error(t, client.Wait(ctx, "app", "machine"))
			require.NoError(t, provider.ForceFlush(t.Context()))
			spans := exporter.GetSpans()
			switch {
			case tc.dnsErr != nil && tc.dnsErr.IsNotFound:
				require.Len(t, spans, 2)
				require.Equal(t, "GET", spans[0].Name)
				require.Contains(t, spans[0].Attributes, attribute.String("http.client.failure.kind", "dns_not_found"))
			case tc.retryConn || tc.dialErr != nil:
				require.Len(t, spans, 1)
				require.Equal(t, "GET", spans[0].Name)
			case tc.status == 0:
				require.Empty(t, spans)
			default:
				require.Len(t, spans, 2)
				require.Equal(t, "GET", spans[0].Name)
				require.Contains(t, spans[0].Attributes, attribute.Int("http.response.status_code", tc.status))
				require.Equal(t, "flaps.machine_wait", spans[1].Name)
				if tc.status == http.StatusServiceUnavailable {
					require.NotEmpty(t, spans[1].Events)
					require.Equal(t, "http.retry_decision", spans[1].Events[0].Name)
					require.Contains(t, spans[1].Events[0].Attributes, attribute.Bool("http.retry", true))
				}
			}
		})
	}
}
