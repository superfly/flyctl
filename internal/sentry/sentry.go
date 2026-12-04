// Package sentry implements sentry-related functionality.
package sentry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/getsentry/sentry-go/attribute"
	"github.com/logrusorgru/aurora"
	"go.opentelemetry.io/otel/trace"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/buildinfo"
)

var initError error // set during init

// Re-export an alias here for use convenience
type Context = sentry.Context

func init() {
	// Set the timeout on the default HTTPSyncTransport to 3 seconds
	// This is used over initializing the struct directly as we can't
	// set non-exported fields such as transport.limits to a non-nil
	// value, which can result in panics in sentry-go.
	transport := sentry.NewHTTPSyncTransport()
	transport.Timeout = 3 * time.Second

	opts := sentry.ClientOptions{
		Dsn: "https://89fa584dc19b47a6952dd94bf72dbab4@sentry.io/4492967",
		// TODO: maybe set Debug to buildinfo.IsDev?
		// Debug:       true,
		Environment: buildinfo.Environment(),
		Release:     "v" + buildinfo.Version().String(),
		Transport:   transport,
		BeforeSend: func(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
			if buildinfo.IsDev() {
				return nil
			}

			return event
		},
	}

	initError = sentry.Init(opts)

	sentry.ConfigureScope(func(scope *sentry.Scope) {
		scope.AddEventProcessor(applyRunTags)
	})
}

// runTagsFn returns the tags for every event of this run; see SetRunTags.
var runTagsFn atomic.Pointer[func() map[string]string]

// SetRunTags sets the tags every event this process sends carries, for facts
// about the whole run, such as which coding agent ran flyctl. fn runs at most
// once, when the first event is captured (even one BeforeSend then drops), so
// runs that capture nothing pay nothing for it. Each call replaces the
// previous fn. A tag a capture sets itself wins, and empty values are left
// out. If fn panics, events carry no run tags: a panic here would otherwise
// repeat on every capture, including the one reporting a crash.
func SetRunTags(fn func() map[string]string) {
	once := sync.OnceValue(func() (tags map[string]string) {
		defer func() {
			if recover() != nil {
				tags = nil
			}
		}()

		return fn()
	})
	runTagsFn.Store(&once)
}

// applyRunTags is an event processor on the global scope. Captures clone the
// current hub, and a clone keeps its scope's event processors.
func applyRunTags(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
	fn := runTagsFn.Load()
	if fn == nil {
		return event
	}

	for k, v := range (*fn)() {
		if v == "" {
			continue
		}
		if event.Tags == nil {
			event.Tags = map[string]string{}
		}
		if _, ok := event.Tags[k]; !ok {
			event.Tags[k] = v
		}
	}

	return event
}

type CaptureOption func(scope *sentry.Scope)

func WithExtra(key string, val any) CaptureOption {
	return func(scope *sentry.Scope) {
		// Use SetAttributes with type-appropriate attribute builders
		// based on the value type, following the migration from SetExtra
		// as recommended in https://github.com/getsentry/sentry-go/pull/1274
		switch v := val.(type) {
		case string:
			scope.SetAttributes(attribute.String(key, v))
		case int:
			scope.SetAttributes(attribute.Int(key, v))
		case int64:
			scope.SetAttributes(attribute.Int64(key, v))
		case float64:
			scope.SetAttributes(attribute.Float64(key, v))
		case bool:
			scope.SetAttributes(attribute.Bool(key, v))
		case []string:
			scope.SetAttributes(attribute.StringSlice(key, v))
		case []int:
			scope.SetAttributes(attribute.IntSlice(key, v))
		case []int64:
			scope.SetAttributes(attribute.Int64Slice(key, v))
		case []float64:
			scope.SetAttributes(attribute.Float64Slice(key, v))
		case []bool:
			scope.SetAttributes(attribute.BoolSlice(key, v))
		default:
			// For other types (e.g., structs, pointers), convert to string representation.
			// This provides a fallback for unsupported types but may produce less structured
			// data than the native type-specific attributes above.
			scope.SetAttributes(attribute.String(key, fmt.Sprintf("%v", v)))
		}
	}
}

func WithContext(key string, val sentry.Context) CaptureOption {
	return func(scope *sentry.Scope) {
		scope.SetContext(key, val)
	}
}

func WithContexts(contexts map[string]sentry.Context) CaptureOption {
	return func(scope *sentry.Scope) {
		scope.SetContexts(contexts)
	}
}

func WithTag(key, value string) CaptureOption {
	return func(scope *sentry.Scope) {
		scope.SetTag(key, value)
	}
}

func WithTraceID(ctx context.Context) CaptureOption {
	return func(scope *sentry.Scope) {
		span := trace.SpanContextFromContext(ctx)
		if span.HasTraceID() {
			scope.SetTag("trace_id", span.TraceID().String())
		}
		if span.IsValid() {
			scope.SetPropagationContext(sentry.PropagationContext{
				TraceID: sentry.TraceID(span.TraceID()),
				SpanID:  sentry.SpanID(span.SpanID()),
			})
		}
	}
}

func WithStatusCode(status int) CaptureOption {
	return WithTag("status_code", fmt.Sprintf("%d", status))
}

func WithRequestID(requestID string) CaptureOption {
	return WithTag("request_id", requestID)
}

func CaptureException(err error, opts ...CaptureOption) {
	if ignore(err) {
		return
	}

	capture(err, opts...)
}

// capture sends err without filtering it. The app-info helpers filter the
// whole error themselves and then report only the FlapsError inside it;
// filtering that narrowed error again would let one expected FlapsError drop
// an event whose other parts are real failures.
func capture(err error, opts ...CaptureOption) {
	if !isInitialized() {
		return
	}

	// A shared hub's scope stack can mix options from concurrent captures.
	hub := sentry.CurrentHub().Clone()
	hub.WithScope(func(s *sentry.Scope) {
		for _, opt := range opts {
			opt(s)
		}

		_ = hub.CaptureException(err)
	})
}

func CaptureMessage(msg string, opts ...CaptureOption) {
	if !isInitialized() {
		return
	}

	hub := sentry.CurrentHub().Clone()
	hub.WithScope(func(s *sentry.Scope) {
		for _, opt := range opts {
			opt(s)
		}

		_ = hub.CaptureMessage(msg)
	})
}

func CaptureExceptionWithAppInfo(ctx context.Context, err error, featureName string, appCompact *fly.AppCompact) {
	// Check the whole error here and nowhere below; see capture.
	if ignore(err) {
		return
	}

	if appCompact == nil {
		capture(
			err,
			WithTag("feature", featureName),
			WithTraceID(ctx),
		)

		return
	}

	var flapsErr *flaps.FlapsError

	// Report the FlapsError on its own unless it is itself noise: in a
	// combined error that one is not the failure, so send the whole error.
	if errors.As(err, &flapsErr) && !ignore(flapsErr) {
		capture(
			flapsErr,
			WithTag("feature", featureName),
			WithTag("app-platform-version", appCompact.PlatformVersion),
			WithContexts(map[string]sentry.Context{
				"app": map[string]any{
					"name": appCompact.Name,
				},
				"organization": map[string]any{
					"slug": appCompact.Organization.Slug,
				},
			}),
			WithTraceID(ctx),
			WithRequestID(flapsErr.FlyRequestId),
			WithStatusCode(flapsErr.ResponseStatusCode),
		)

		return
	}

	capture(
		err,
		WithTag("feature", featureName),
		WithTag("app-platform-version", appCompact.PlatformVersion),
		WithContexts(map[string]sentry.Context{
			"app": map[string]any{
				"name": appCompact.Name,
			},
			"organization": map[string]any{
				"slug": appCompact.Organization.Slug,
			},
		}),
		WithTraceID(ctx),
	)
}

func CaptureExceptionWithFlapsAppInfo(ctx context.Context, err error, featureName string, app *flaps.App) {
	// See CaptureExceptionWithAppInfo.
	if ignore(err) {
		return
	}

	if app == nil {
		capture(
			err,
			WithTag("feature", featureName),
			WithTraceID(ctx),
		)

		return
	}

	var flapsErr *flaps.FlapsError

	// Report the FlapsError on its own unless it is itself noise: in a
	// combined error that one is not the failure, so send the whole error.
	if errors.As(err, &flapsErr) && !ignore(flapsErr) {
		capture(
			flapsErr,
			WithTag("feature", featureName),
			WithContexts(map[string]sentry.Context{
				"app": map[string]any{
					"name": app.Name,
				},
				"organization": map[string]any{
					"slug": app.Organization.Slug,
				},
			}),
			WithTraceID(ctx),
			WithRequestID(flapsErr.FlyRequestId),
			WithStatusCode(flapsErr.ResponseStatusCode),
		)

		return
	}

	capture(
		err,
		WithTag("feature", featureName),
		WithContexts(map[string]sentry.Context{
			"app": map[string]any{
				"name": app.Name,
			},
			"organization": map[string]any{
				"slug": app.Organization.Slug,
			},
		}),
		WithTraceID(ctx),
	)
}

// Recover records the given panic to sentry.
func Recover(v any) {
	if !isInitialized() {
		return
	}

	_ = sentry.CurrentHub().Recover(v)

	printError(v)
}

func printError(v any) {
	var buf bytes.Buffer

	fmt.Fprintln(&buf, aurora.Red("Oops, something went wrong! Could you try that again?"))

	fmt.Fprintln(&buf)
	fmt.Fprintln(&buf, v)
	fmt.Fprintln(&buf, string(debug.Stack()))

	buf.WriteTo(os.Stdout)
}

func isInitialized() bool {
	if initError != nil {
		fmt.Fprintf(os.Stderr, "sentry.Init: %v\n", initError)

		return false
	}

	return true
}

func Flush() {
	if !isInitialized() {
		return
	}

	_ = sentry.Flush(time.Second << 1)
}
