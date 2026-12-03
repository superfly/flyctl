package sentry

import (
	"encoding/json"
	"errors"
	"testing"

	getsentry "github.com/getsentry/sentry-go"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"go.opentelemetry.io/otel/trace"
)

// Ensure Sentry serializes the active OpenTelemetry trace and span IDs for each
// capture and keeps the trace_id tag available for existing lookups.
func TestCaptureUsesOpenTelemetryTrace(t *testing.T) {
	var events []*getsentry.Event
	client, err := getsentry.NewClient(getsentry.ClientOptions{
		BeforeSend: func(event *getsentry.Event, _ *getsentry.EventHint) *getsentry.Event {
			events = append(events, event)
			return nil
		},
	})
	require.NoError(t, err)
	hub := getsentry.CurrentHub()
	previous := hub.Client()
	hub.BindClient(client)
	t.Cleanup(func() { hub.BindClient(previous) })

	traceID := trace.TraceID{1, 2, 3, 4}
	spanID := trace.SpanID{5, 6, 7, 8}
	ctx := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: traceID,
		SpanID:  spanID,
	}))
	failure := errors.New("fixture failure")
	CaptureExceptionWithFlapsAppInfo(ctx, failure, "deploy", &flaps.App{})
	CaptureExceptionWithFlapsAppInfo(ctx, failure, "deploy", nil)
	CaptureExceptionWithAppInfo(ctx, failure, "deploy", nil)
	CaptureMessage("fixture message", WithTraceID(ctx))
	CaptureException(failure, WithTraceID(t.Context()))

	require.Len(t, events, 5)
	for i, event := range events {
		data, err := json.Marshal(event.Contexts["trace"])
		require.NoError(t, err)
		var native struct {
			TraceID string `json:"trace_id"`
			SpanID  string `json:"span_id"`
		}
		require.NoError(t, json.Unmarshal(data, &native))
		if i == 4 {
			require.NotEqual(t, traceID.String(), native.TraceID)
			require.NotContains(t, event.Tags, "trace_id")
			continue
		}
		require.Equal(t, traceID.String(), native.TraceID, "event %d", i)
		require.Equal(t, spanID.String(), native.SpanID, "event %d", i)
		require.Equal(t, traceID.String(), event.Tags["trace_id"], "event %d", i)
	}
}

// Run tags set once at startup reach every capture, which clones the hub.
func TestSetRunTags(t *testing.T) {
	var events []*getsentry.Event
	client, err := getsentry.NewClient(getsentry.ClientOptions{
		BeforeSend: func(event *getsentry.Event, _ *getsentry.EventHint) *getsentry.Event {
			events = append(events, event)
			return nil
		},
	})
	require.NoError(t, err)
	hub := getsentry.CurrentHub()
	previous := hub.Client()
	hub.BindClient(client)
	hub.PushScope()
	t.Cleanup(func() {
		hub.PopScope()
		hub.BindClient(previous)
	})

	SetRunTags(map[string]string{"agent": "claude-code", "prompts": "off", "prompts_off_by": ""})
	CaptureException(errors.New("fixture failure"), WithTag("feature", "deploy"))
	CaptureMessage("fixture message")

	require.Len(t, events, 2)
	for _, event := range events {
		require.Equal(t, "claude-code", event.Tags["agent"])
		require.Equal(t, "off", event.Tags["prompts"])
		require.NotContains(t, event.Tags, "prompts_off_by")
	}
	require.Equal(t, "deploy", events[0].Tags["feature"])
}
