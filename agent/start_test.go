package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/internal/flyerr"
)

func TestIsReportedStartError(t *testing.T) {
	cause := errors.New("startup failed")
	for _, err := range []error{
		alreadyStartingError{cause}, startLockError{cause},
		fmt.Errorf("failed starting agent process: %w", forkError{cause}),
		&startError{error: cause},
	} {
		if !IsReportedStartError(fmt.Errorf("can't establish agent: %w", err)) {
			t.Errorf("missed reported startup error %T", err)
		}
		if IsReportedStartError(errors.New(err.Error())) || IsReportedStartError(errors.Join(err, cause)) {
			t.Errorf("unexpectedly ignored another failure alongside %T", err)
		}
	}
}

func TestSetupLogDirectoryPrunesLogs(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("FLY_CONFIG_DIR", tempDir)
	flyctl.InitConfig()

	logDir := filepath.Join(tempDir, "agent-logs")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatalf("failed creating logDir: %v", err)
	}

	// Create 15 log files with different mod times
	now := time.Now()
	for i := 0; i < 15; i++ {
		f, err := os.CreateTemp(logDir, "*.log")
		if err != nil {
			t.Fatalf("failed creating temp log: %v", err)
		}
		f.Close()
		modTime := now.Add(-time.Duration(i) * time.Minute)
		if err := os.Chtimes(f.Name(), modTime, modTime); err != nil {
			t.Fatalf("failed changing modTime: %v", err)
		}
	}

	// Create a non-log file in logDir
	nonLogPath := filepath.Join(logDir, "README.txt")
	if err := os.WriteFile(nonLogPath, []byte("preserve me"), 0o600); err != nil {
		t.Fatalf("failed creating non-log file: %v", err)
	}

	dir, err := setupLogDirectory()
	if err != nil {
		t.Fatalf("setupLogDirectory failed: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("failed reading logDir: %v", err)
	}

	// 10 log files + 1 non-log file = 11 total entries
	if len(entries) != 11 {
		t.Fatalf("expected 11 entries (10 retained log files + 1 non-log file), got %d", len(entries))
	}

	if _, err := os.Stat(nonLogPath); os.IsNotExist(err) {
		t.Fatalf("non-log file was improperly pruned: %v", nonLogPath)
	}
}

// A socket path over the limit can never be bound. The agent process refuses
// it; this side only sees the agent fail to come up, and must not report that
// to Sentry as a bug either.
func TestStartFailureWithOverlongSocketPathIsExpected(t *testing.T) {
	cause := errors.New("context deadline exceeded")

	long := &startError{error: expectedIfSocketPathTooLong(cause, "/"+strings.Repeat("a", MaxUnixSocketPath))}
	if !flyerr.IsExpected(long) {
		t.Fatal("start failure with an over-long socket path is not marked expected")
	}
	if got := long.Error(); got != "agent: failed to start" {
		t.Fatalf("message changed: %q", got)
	}

	short := &startError{error: expectedIfSocketPathTooLong(cause, "/tmp/fly-agent.sock")}
	if flyerr.IsExpected(short) {
		t.Fatal("an ordinary start failure must still be reported")
	}
}

// Where the system refuses to create unix sockets, the agent can't bind and
// this side can't dial. Neither is a flyctl bug.
func TestStartFailureWithUnixSocketsBlockedIsExpected(t *testing.T) {
	blocked := dialError("socket", syscall.EPERM)
	refused := dialError("connect", syscall.EPERM)
	exhausted := dialError("socket", syscall.EMFILE)
	for _, tc := range []struct {
		name         string
		first, later error
		want         bool
	}{
		{"socket creation refused", blocked, blocked, true},
		{"connection to this path refused", refused, refused, false},
		{"out of file descriptors", exhausted, exhausted, false},
		{"agent not running", ErrAgentNotRunning, ErrAgentNotRunning, false},
		{"blocked then out of file descriptors", blocked, exhausted, false},
		{"blocked then connection refused", blocked, dialError("connect", syscall.ECONNREFUSED), false},
		{"path refused then blocked", refused, blocked, false},
		{"recovers", blocked, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				next := tc.first
				client, err := waitForClient(t.Context(), func(ctx context.Context) (*Client, error) {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					if next == nil {
						return &Client{}, nil
					}
					err := next
					next = tc.later

					return nil, err
				})
				if tc.later == nil {
					if err != nil || client == nil {
						t.Fatalf("expected a successful retry, got %v", err)
					}
					return
				}
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("waitForClient() error = %v, want the deadline", err)
				}
				if got := flyerr.IsExpected(&startError{error: err}); got != tc.want {
					t.Fatalf("expected = %v, want %v", got, tc.want)
				}
			})
		})
	}
}

func dialError(call string, errno syscall.Errno) error {
	return &net.OpError{Op: "dial", Net: "unix", Err: os.NewSyscallError(call, errno)}
}

func TestAgentCommandProcessGroup(t *testing.T) {
	ctx := t.Context()
	t.Setenv(IsolatedEnvKey, "0")
	if agentCommand(ctx, "flyctl", "agent.log").SysProcAttr == nil {
		t.Fatal("shared agent needs its own process group")
	}

	t.Setenv(IsolatedEnvKey, "1")
	if agentCommand(ctx, "flyctl", "agent.log").SysProcAttr != nil {
		t.Fatal("private agent should normally share the parent's process group")
	}
	if agentCommand(WithSeparateProcessGroup(ctx), "flyctl", "agent.log").SysProcAttr == nil {
		t.Fatal("terminal interrupts would stop the private agent")
	}
}

func TestAgentCommandWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FLY_CONFIG_DIR", dir)
	t.Setenv(SocketPathEnvKey, "")
	t.Setenv(IsolatedEnvKey, "0")
	flyctl.InitConfig()

	if got := agentCommand(t.Context(), "flyctl", "agent.log").Dir; got != dir {
		t.Fatalf("shared agent runs in %q, want the config directory %q", got, dir)
	}

	t.Setenv(SocketPathEnvKey, "agent.sock")
	if got := agentCommand(t.Context(), "flyctl", "agent.log").Dir; got != "" {
		t.Fatalf("a relative socket path must resolve in the caller's directory, but the agent runs in %q", got)
	}
}
