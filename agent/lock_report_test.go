package agent_test

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	getsentry "github.com/getsentry/sentry-go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/agent/internal/proto"
	"github.com/superfly/flyctl/internal/buildinfo"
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

func TestAgentReadyDuringStartLockContention(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a Unix socket")
	}
	t.Chdir(t.TempDir())
	t.Setenv(agent.SocketPathEnvKey, "test.sock")
	t.Setenv(agent.IsolatedEnvKey, "0")
	t.Setenv(agent.TokenModeEnvKey, "1")
	ios, _, _, _ := iostreams.Test()
	ctx, cancel := context.WithTimeout(testBringUpContext(t, ios), 5*time.Second)
	defer cancel()
	unlock, err := filemu.Lock(ctx, "test.sock.start.lock")
	require.NoError(t, err)
	defer unlock()

	listener, err := net.Listen("unix", "test.sock")
	require.NoError(t, err)
	defer listener.Close()
	ready, err := json.Marshal(agent.PingResponse{Version: buildinfo.Version().String(), TokenMode: true})
	require.NoError(t, err)
	go func() {
		for _, reply := range []string{"err starting", "ok " + string(ready)} {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			request, err := proto.Read(conn)
			if err == nil && string(request) == "ping" {
				_ = proto.Write(conn, reply)
			}
			_ = conn.Close()
		}
	}()

	reports := 0
	client, err := getsentry.NewClient(getsentry.ClientOptions{BeforeSend: func(*getsentry.Event, *getsentry.EventHint) *getsentry.Event {
		reports++
		return nil
	}})
	require.NoError(t, err)
	hub := getsentry.CurrentHub()
	previous := hub.Client()
	hub.BindClient(client)
	defer hub.BindClient(previous)

	c, err := agent.Establish(ctx, nil)
	require.NoError(t, err)
	require.NotNil(t, c)
	require.Zero(t, reports)
}
