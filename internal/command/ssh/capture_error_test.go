package ssh

import (
	"context"
	"errors"
	"fmt"
	"net"
	"syscall"
	"testing"

	getsentry "github.com/getsentry/sentry-go"
	pkgerrors "github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/ssh"
	gossh "golang.org/x/crypto/ssh"
)

func TestCaptureSSHError(t *testing.T) {
	var captured []*getsentry.Event
	client, err := getsentry.NewClient(getsentry.ClientOptions{BeforeSend: func(event *getsentry.Event, _ *getsentry.EventHint) *getsentry.Event {
		captured = append(captured, event)
		return nil
	}})
	require.NoError(t, err)
	hub := getsentry.CurrentHub()
	previous := hub.Client()
	hub.BindClient(client)
	t.Cleanup(func() { hub.BindClient(previous) })
	app := &flaps.App{Name: "test-app"}
	run := func(exit func(gossh.Channel)) error {
		c := &ssh.Client{Client: remoteTestClient(t, exit)}

		return pkgerrors.Wrap(c.Shell(t.Context(), &ssh.SessionIO{}, "false", ssh.SessionTarget{}), "ssh shell")
	}
	rejected := run(nil)
	require.ErrorIs(t, rejected, ssh.ErrExecRejected)
	missing := run(func(gossh.Channel) {})
	require.ErrorAs(t, missing, new(*gossh.ExitMissingError))
	nonzero := run(sendExitStatus(3))
	var exitErr *gossh.ExitError
	require.ErrorAs(t, nonzero, &exitErr)
	require.Equal(t, 3, exitErr.ExitStatus())

	t.Run("rejected command", func(t *testing.T) {
		captureError(t.Context(), rejected, app)
		require.Len(t, captured, 1)
		require.Equal(t, getsentry.LevelWarning, captured[0].Level)
		require.Equal(t, []string{"ssh-console", "exec-rejected"}, captured[0].Fingerprint)
		require.Equal(t, "ssh-console", captured[0].Tags["feature"])
		require.Equal(t, app.Name, captured[0].Contexts["app"]["name"])
	})
	t.Run("missing exit status", func(t *testing.T) {
		captured = nil
		captureError(t.Context(), missing, app)
		require.Len(t, captured, 1)
		require.Equal(t, getsentry.LevelError, captured[0].Level)
		require.Equal(t, []string{"ssh-console", "missing-exit-status"}, captured[0].Fingerprint)
	})

	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"exit error", &gossh.ExitError{}, 0},
		{"nonzero exit", nonzero, 0},
		{"rejection text alone", errors.New(ssh.ErrExecRejected.Error()), 1},
		{"rejection alongside a failure", errors.Join(rejected, errors.New("broken pipe")), 1},
		{"wrapped cancellation", fmt.Errorf("connect: %w", context.Canceled), 0},
		{"cancellation joined with a cleanup error", fmt.Errorf("ssh shell: %w", errors.Join(context.Canceled, errors.New("close: broken pipe"))), 0},
		{"transport", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, 1},
		{"unexpected exec failure", tracing.WithWorkflowErrorCode(errors.New("ssh: unexpected response to channel request"), tracing.WorkflowErrorSSHExecStart), 1},
		{"auth", errors.New("ssh: unable to authenticate"), 1},
		{"session closed by ctrl-c", pkgerrors.Wrap(flyerr.Expected(errors.New("session forcibly closed; the remote process may still be running (interrupt signal received)")), "ssh shell"), 0},
		{"session closed by a deadline", pkgerrors.Wrap(errors.New("session forcibly closed; the remote process may still be running (context deadline exceeded)"), "ssh shell"), 1},
		{"matching text is not sufficient", errors.New("ssh shell: Process exited with status 1"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captured = nil
			captureError(context.Background(), tc.err, app)
			require.Len(t, captured, tc.want)
			for _, event := range captured {
				require.Equal(t, getsentry.LevelError, event.Level)
				require.Empty(t, event.Fingerprint)
			}
		})
	}
}
