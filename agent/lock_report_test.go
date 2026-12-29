package agent_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	getsentry "github.com/getsentry/sentry-go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/internal/filemu"
	"github.com/superfly/flyctl/iostreams"
)

func TestAgentLockReportedOnce(t *testing.T) {
	traceID := trace.TraceID{1, 2, 3, 4}
	var reported []error
	client, err := getsentry.NewClient(getsentry.ClientOptions{BeforeSend: func(event *getsentry.Event, hint *getsentry.EventHint) *getsentry.Event {
		require.Equal(t, traceID.String(), event.Tags["trace_id"])
		reported = append(reported, hint.OriginalException)

		return nil
	}})
	require.NoError(t, err)
	hub := getsentry.CurrentHub()
	previous := hub.Client()
	hub.BindClient(client)
	t.Cleanup(func() { hub.BindClient(previous) })

	ios, _, _, _ := iostreams.Test()
	ctx := testBringUpContext(t, ios)
	ctx = trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: traceID, SpanID: trace.SpanID{1},
	}))
	t.Setenv(agent.TokenModeEnvKey, "1")
	dir := t.TempDir()
	t.Setenv(agent.SocketPathEnvKey, filepath.Join(dir, "missing", "agent.sock"))
	_, err = agent.StartDaemon(ctx)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Len(t, reported, 1)
	require.ErrorIs(t, reported[0], os.ErrNotExist)

	bringUp := func(want error) {
		t.Helper()
		reported = nil
		_, _, err := agent.BringUpAgent(ctx, nil, testBringUpApp(), "", true)
		require.ErrorIs(t, err, want)
		require.Len(t, reported, 1)
		require.ErrorIs(t, reported[0], want)
	}
	bringUp(os.ErrNotExist)

	socket := filepath.Join(dir, "agent.sock")
	t.Setenv(agent.SocketPathEnvKey, socket)
	unlock, err := filemu.Lock(ctx, socket+".start.lock")
	require.NoError(t, err)
	defer unlock()
	bringUp(context.DeadlineExceeded)
}
