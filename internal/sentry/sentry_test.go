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

// Run tags reach every capture, are computed once and only when an event is
// sent, never override a capture's own tags, and are replaced by a later call.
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
	t.Cleanup(func() {
		hub.BindClient(previous)
		runTagsFn.Store(nil)
	})

	calls := 0
	SetRunTags(func() map[string]string {
		calls++
		return map[string]string{"agent": "claude-code", "prompts": "off", "prompts_off_by": "", "feature": "run"}
	})
	require.Zero(t, calls, "tags are computed only when an event is sent")

	CaptureException(errors.New("fixture failure"), WithTag("feature", "deploy"))
	CaptureMessage("fixture message")

	require.Equal(t, 1, calls)
	require.Len(t, events, 2)
	for _, event := range events {
		require.Equal(t, "claude-code", event.Tags["agent"])
		require.Equal(t, "off", event.Tags["prompts"])
		require.NotContains(t, event.Tags, "prompts_off_by")
	}
	require.Equal(t, "deploy", events[0].Tags["feature"], "a capture's own tag wins")
	require.Equal(t, "run", events[1].Tags["feature"])

	// A later call replaces the tags; nothing from the first call is left.
	SetRunTags(func() map[string]string { return map[string]string{"operator": "daemon"} })
	CaptureMessage("fixture message")

	require.Len(t, events, 3)
	require.Equal(t, "daemon", events[2].Tags["operator"])
	require.NotContains(t, events[2].Tags, "agent")
	require.NotContains(t, events[2].Tags, "prompts")
}

// A panic in the tag function leaves events untagged instead of making every
// capture panic.
func TestSetRunTagsPanic(t *testing.T) {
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
	t.Cleanup(func() {
		hub.BindClient(previous)
		runTagsFn.Store(nil)
	})

	SetRunTags(func() map[string]string { panic("fixture panic") })

	require.NotPanics(t, func() {
		CaptureMessage("fixture message")
		CaptureMessage("fixture message")
	})
	require.Len(t, events, 2)
	require.NotContains(t, events[1].Tags, "operator")
}
