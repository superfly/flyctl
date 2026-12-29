//go:build !windows

package redis

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	tracecmd "github.com/superfly/flyctl/internal/command/trace"
	"github.com/superfly/flyctl/iostreams"
)

// redis-cli is looked up before the user picks a database: the context has no
// API clients.
func TestConnectRequiresRedisCLI(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	ios, _, out, _ := iostreams.Test()

	err := runConnect(iostreams.NewContext(t.Context(), ios))
	require.ErrorContains(t, err, "could not find redis-cli")
	require.ErrorContains(t, err, "fly redis proxy")
	require.Empty(t, out.String())
}

func TestRunRedisCLIReportsFailure(t *testing.T) {
	script := func(body string) string {
		path := filepath.Join(t.TempDir(), "redis-cli")
		require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755))

		return path
	}
	ios, _, out, _ := iostreams.Test()

	t.Setenv("HOME", "/home/test")
	require.NoError(t, runRedisCLI(t.Context(), ios, script(`echo "$1 $2 $REDISCLI_AUTH $HOME"`), "16379", "secret"))
	require.Equal(t, "-p 16379 secret /home/test\n", out.String())

	// redis-cli's own status comes through, without another error message.
	var exit *tracecmd.ExitError
	require.ErrorAs(t, runRedisCLI(t.Context(), ios, script("exit 3"), "16379", "secret"), &exit)
	require.Equal(t, 3, exit.Code)

	require.ErrorContains(t, runRedisCLI(t.Context(), ios, filepath.Join(t.TempDir(), "missing"), "16379", "secret"), "could not run redis-cli")

	// Interrupting the session isn't a failure, whether redis-cli or flyctl
	// sees Ctrl-C first.
	require.NoError(t, runRedisCLI(t.Context(), ios, script("kill -INT $$"), "16379", "secret"))
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, runRedisCLI(canceled, ios, script("exit 3"), "16379", "secret"))

	// redis-cli catches Ctrl-C and exits 1, before flyctl cancels ctx.
	late, cancelLate := context.WithCancel(t.Context())
	defer cancelLate()
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancelLate()
	}()
	require.NoError(t, runRedisCLI(late, ios, script("exit 1"), "16379", "secret"))

	// Other signals give the shell's 128+signal status.
	require.ErrorAs(t, runRedisCLI(t.Context(), ios, script("kill -KILL $$"), "16379", "secret"), &exit)
	require.Equal(t, 137, exit.Code)
}

// redis-cli blocks on stdin until the test releases it. A terminal Ctrl-C
// should leave it running, without hiding a later failure. Ordinary
// cancellation and non-interactive commands must still stop the child.
func TestRedisCLISessionCancellation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		tty       bool
		interrupt bool
		wantExit  int
		deadline  bool
	}{
		{"terminal Ctrl-C then exit 1", true, true, 1, false},
		{"terminal Ctrl-C then exit 3", true, true, 3, false},
		{"deadline after Ctrl-C", true, true, 0, true},
		{"terminal cancellation", true, false, 0, false},
		{"piped Ctrl-C", false, true, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "redis-cli")
			started := filepath.Join(dir, "started")
			t.Setenv("READY_FILE", started)
			require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n: > \"$READY_FILE\"\nread -r line || exit 4\necho \"$line\"\nexit "+strconv.Itoa(tc.wantExit)+"\n"), 0o755))
			in, send, err := os.Pipe()
			require.NoError(t, err)
			defer in.Close()
			defer send.Close()
			ios, _, out, _ := iostreams.Test()
			ios.In = in
			ios.SetStdinTTY(tc.tty)
			base := iostreams.NewContext(t.Context(), ios)
			if tc.deadline {
				var cancelDeadline context.CancelFunc
				base, cancelDeadline = context.WithTimeout(base, 2*time.Second)
				defer cancelDeadline()
			}
			parent, cancel := context.WithCancel(base)
			defer cancel()
			if tc.interrupt {
				var stopSignal context.CancelFunc
				parent, stopSignal = signal.NotifyContext(parent, os.Interrupt)
				defer stopSignal()
			}
			ctx, stop := redisSessionContext(parent)
			defer stop()
			done := make(chan error, 1)
			go func() { done <- runRedisCLI(ctx, ios, path, "16379", "test") }()
			require.Eventually(t, func() bool { _, err := os.Stat(started); return err == nil }, 5*time.Second, 10*time.Millisecond)
			// Interrupt as soon as the child is ready. Waiting for flyctl
			// to finish Start would hide a race with the running child.
			require.NoError(t, ctx.Err())
			if tc.interrupt {
				// Deliver a real interrupt while the child is blocked. A canceled
				// parent alone cannot exercise flyctl's signal handling.
				require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGINT))
				select {
				case <-parent.Done():
				case <-time.After(3 * time.Second):
					t.Fatal("interrupt did not reach flyctl")
				}
			} else {
				cancel()
			}
			if tc.wantExit != 0 {
				_, err = send.WriteString("still here\n")
				require.NoError(t, err)
			}
			select {
			case err := <-done:
				if tc.wantExit != 0 {
					// The proxy and the command finalizers also use this context.
					require.NoError(t, ctx.Err())
					var exit *tracecmd.ExitError
					require.ErrorAs(t, err, &exit)
					require.Equal(t, tc.wantExit, exit.Code)
					require.Equal(t, "still here\n", out.String())
				} else {
					require.NoError(t, err)
					require.Empty(t, out.String())
					if tc.deadline {
						require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
					}
				}
			case <-time.After(3 * time.Second):
				t.Fatal("redis-cli did not exit")
			}
		})
	}
}

func TestRedisSessionInterruptDuringSetup(t *testing.T) {
	ios, _, _, _ := iostreams.Test()
	ios.SetStdinTTY(true)
	parent, interrupt := context.WithCancelCause(iostreams.NewContext(t.Context(), ios))
	defer interrupt(nil)
	ctx, stop := redisSessionContext(parent)
	defer stop()
	interrupt(errors.New("interrupt signal received"))
	select {
	case <-ctx.Done():
		require.ErrorIs(t, ctx.Err(), context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("interrupt did not stop setup")
	}
}

func TestRedisSessionAlreadyInterruptedAtHandoff(t *testing.T) {
	ios, _, out, _ := iostreams.Test()
	ios.SetStdinTTY(true)
	parent, interrupt := context.WithCancelCause(iostreams.NewContext(t.Context(), ios))
	defer interrupt(nil)
	ctx, stop := redisSessionContext(parent)
	defer stop()
	path := filepath.Join(t.TempDir(), "redis-cli")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho started\n"), 0o755))

	interrupt(errors.New("interrupt signal received"))
	require.NoError(t, runRedisCLI(ctx, ios, path, "16379", "test"))
	require.Empty(t, out.String())
}
