package tracing

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.21.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/go-logr/logr"
	clientsignals "github.com/superfly/client-signals/go"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/env"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/iostreams"
)

var tp *sdktrace.TracerProvider

const (
	tracerName       = "github.com/superfly/flyctl"
	HeaderFlyTraceId = "fly-trace-id"
	HeaderFlySpanId  = "fly-span-id"
)

func traceExporterOptions(ctx context.Context) []otlptracehttp.Option {
	const collector = "fly-otel-collector-prod.fly.dev"
	host := os.Getenv("FLY_TRACE_COLLECTOR_URL")
	if host != "" && host != collector {
		return []otlptracehttp.Option{
			otlptracehttp.WithEndpoint(host + ":4318"),
			otlptracehttp.WithInsecure(),
		}
	}

	return []otlptracehttp.Option{
		otlptracehttp.WithEndpointURL("https://" + collector + "/v1/traces"),
		otlptracehttp.WithHeaders(map[string]string{"authorization": getToken(ctx)}),
		otlptracehttp.WithHTTPClient(&http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}),
	}
}

func GetTracer() trace.Tracer {
	return otel.Tracer(tracerName)
}

func RecordError(ctx context.Context, span trace.Span, err error, description string) {
	if err == nil {
		return
	}
	recordReturnedError(ctx, span, err)
	RecordErrorEvent(ctx, span, err)
	span.SetStatus(codes.Error, description)
}

func CreateLinkSpan(ctx context.Context, res *http.Response) {
	remoteSpanCtx := SpanContextFromHeaders(res)
	_, span := GetTracer().Start(ctx, "flaps.link", trace.WithLinks(trace.Link{SpanContext: remoteSpanCtx}))
	defer span.End()
}

func SpanContextFromHeaders(res *http.Response) trace.SpanContext {
	traceIDstr := res.Header.Get(HeaderFlyTraceId)
	spanIDstr := res.Header.Get(HeaderFlySpanId)

	traceID, _ := trace.TraceIDFromHex(traceIDstr)
	spanID, _ := trace.SpanIDFromHex(spanIDstr)

	return trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: traceID,
		SpanID:  spanID,
	})
}

func CMDSpan(ctx context.Context, spanName string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	startOpts := []trace.SpanStartOption{
		trace.WithSpanKind(trace.SpanKindClient),
	}

	startOpts = append(startOpts, opts...)

	return GetTracer().Start(withErrorObservations(ctx, spanName), spanName, startOpts...)
}

func getToken(ctx context.Context) string {
	token := config.Tokens(ctx).Flaps()
	if token == "" {
		token = os.Getenv("FLY_API_TOKEN")
	}

	return token
}

func InitTraceProviderWithoutApp(ctx context.Context) (*sdktrace.TracerProvider, error) {
	return InitTraceProvider(ctx, "")
}

func InitTraceProvider(ctx context.Context, appName string) (*sdktrace.TracerProvider, error) {
	if tp != nil {
		return tp, nil
	}

	var exporter sdktrace.SpanExporter
	switch {
	case os.Getenv("LOG_LEVEL") == "trace":
		opts := []stdouttrace.Option{stdouttrace.WithPrettyPrint()}
		if baggage.FromContext(ctx).Member(deployTraceKey).Value() == "true" {
			// A traced deployer invocation reserves stdout for command output and artifacts.
			opts = append(opts, stdouttrace.WithWriter(iostreams.FromContext(ctx).ErrOut))
		}
		stdoutExp, err := stdouttrace.New(opts...)
		if err != nil {
			return nil, err
		}
		exporter = stdoutExp

	default:

		httpExporter, err := otlptracehttp.New(ctx, traceExporterOptions(ctx)...)
		if err != nil {
			return nil, fmt.Errorf("failed to connect to telemetry collector")
		}

		exporter = httpExporter
	}

	resourceAttrs := []attribute.KeyValue{
		semconv.ServiceNameKey.String("flyctl"),
		attribute.String("build.info.version", buildinfo.Version().String()),
		attribute.String("build.info.os", buildinfo.OS()),
		attribute.String("build.info.arch", buildinfo.Arch()),
		attribute.String("build.info.commit", buildinfo.Commit()),
		attribute.Bool("is_ci", env.IsCI()),
		attribute.String("fly.client.operator", clientsignals.DetectOnce().Operator()),
	}

	if appName != "" {
		resourceAttrs = append(resourceAttrs, attribute.String("app.name", appName))
	}

	resource := resource.NewWithAttributes(
		semconv.SchemaURL,
		resourceAttrs...,
	)

	tp = newTracerProvider(exporter, resource)

	otel.SetTracerProvider(tp)

	otel.SetTextMapPropagator(
		propagation.NewCompositeTextMapPropagator(
			propagation.TraceContext{},
			propagation.Baggage{},
		),
	)
	otel.SetLogger(otelLogger(ctx))

	otel.SetErrorHandler(errorHandler(ctx))

	return tp, nil
}

func newTracerProvider(exporter sdktrace.SpanExporter, res *resource.Resource) *sdktrace.TracerProvider {
	exporter = ownTraceLinkFilter{exporter}

	return sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(registryAuthSpanFilter{
			&failuresOnlySpanFilter{
				SpanProcessor: &lostRaceSpanFilter{SpanProcessor: sdktrace.NewBatchSpanProcessor(exporter)},
			},
		}),
		sdktrace.WithSpanProcessor(deploySpanProcessor{}),
		sdktrace.WithResource(res),
	)
}

func otelLogger(ctx context.Context) logr.Logger {
	io := iostreams.FromContext(ctx)

	var level slog.Level
	switch os.Getenv("LOG_LEVEL") {
	case "debug":
		level = slog.LevelDebug
	case "info":
		level = slog.LevelInfo
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}

	opts := &slog.HandlerOptions{
		Level: level,
	}
	handler := slog.NewTextHandler(io.ErrOut, opts)

	return logr.FromSlogHandler(handler)
}

func errorHandler(ctx context.Context) otel.ErrorHandler {
	logger := logger.FromContext(ctx)

	return otel.ErrorHandlerFunc(func(err error) {
		logger.Debug("trace exporter", "error", err)
	})
}

// RecordErrorEvent records the original error along with the cancellation cause
// at the point the error is observed. Causes are metadata, not additional errors:
// expected cleanup must not turn a successful operation into a failed span.
func RecordErrorEvent(ctx context.Context, span trace.Span, err error, opts ...trace.EventOption) {
	if err == nil {
		return
	}
	attrs := RecordCancellation(ctx, span)
	if len(attrs) > 0 {
		opts = append(opts, trace.WithAttributes(attrs...))
	}
	span.RecordError(err, opts...)
}

// RecordCancellation annotates a span without changing its status. Call before
// cleanup, using the operation's context (which may be a child of the span's).
func RecordCancellation(ctx context.Context, span trace.Span) []attribute.KeyValue {
	if !span.IsRecording() {
		return nil
	}
	cause := context.Cause(ctx)
	if cause == nil {
		return nil
	}
	kind := "failure"
	switch {
	case errors.Is(cause, context.DeadlineExceeded):
		kind = "deadline"
	case errors.Is(cause, context.Canceled):
		kind = "canceled"
	}
	attrs := []attribute.KeyValue{
		attribute.String("context.cause", cause.Error()),
		attribute.String("context.cause.type", kind),
	}
	span.SetAttributes(attrs...)

	return attrs
}
