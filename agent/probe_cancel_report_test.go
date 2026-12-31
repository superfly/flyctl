package agent_test

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	getsentry "github.com/getsentry/sentry-go"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/agent/agenttest"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/iostreams"
)

func TestCanceledAgentProbeNotReported(t *testing.T) {
	var reported []error
	client, err := getsentry.NewClient(getsentry.ClientOptions{BeforeSend: func(_ *getsentry.Event, hint *getsentry.EventHint) *getsentry.Event {
		reported = append(reported, hint.OriginalException)

		return nil
	}})
	require.NoError(t, err)
	hub := getsentry.CurrentHub()
	previous := hub.Client()
	hub.BindClient(client)
	t.Cleanup(func() { hub.BindClient(previous) })

	ios, _, _, _ := iostreams.Test()
	parent, stop := context.WithTimeout(testBringUpContext(t, ios), 5*time.Second)
	defer stop()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	done := make(chan struct{})
	defer close(done)
	agenttest.StartWithProbe(t, "establish acme ", func() string {
		// Hold the response until the caller has closed the local connection.
		cancel()
		<-done

		return ""
	})
	_, _, err = agent.BringUpAgent(ctx, nil, testBringUpApp(), "", true)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.ErrorIs(t, err, net.ErrClosed)
	require.Empty(t, reported)
}

func TestAgentProbeExpectedDeadlineNotReported(t *testing.T) {
	var reported []error
	client, err := getsentry.NewClient(getsentry.ClientOptions{BeforeSend: func(_ *getsentry.Event, hint *getsentry.EventHint) *getsentry.Event {
		reported = append(reported, hint.OriginalException)

		return nil
	}})
	require.NoError(t, err)
	hub := getsentry.CurrentHub()
	previous := hub.Client()
	hub.BindClient(client)
	t.Cleanup(func() { hub.BindClient(previous) })

	ios, _, _, _ := iostreams.Test()
	limit := flyerr.Expected(fmt.Errorf("connecting log stream: %w", context.DeadlineExceeded))
	ctx, cancel := context.WithTimeoutCause(testBringUpContext(t, ios), 2*time.Second, limit)
	defer cancel()
	done := make(chan struct{})
	defer close(done)
	agenttest.StartWithProbe(t, "establish acme ", func() string {
		// Hold the response until the caller has given up.
		<-done

		return ""
	})
	_, _, err = agent.BringUpAgent(ctx, nil, testBringUpApp(), "", true)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Empty(t, reported)
}
