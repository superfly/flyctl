package redis

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/proxy"

	"github.com/superfly/flyctl/internal/command"
	tracecmd "github.com/superfly/flyctl/internal/command/trace"
	"github.com/superfly/flyctl/internal/flag"
)

func newConnect() (cmd *cobra.Command) {
	const (
		short = "Connect to a Redis database using redis-cli"
		long  = `Open a redis-cli session to an Upstash Redis database. Give the database's
name as the argument, or leave it out to pick from a list, which needs a
terminal; pass ` + "`--org`" + ` or set ` + "`FLY_ORG`" + ` to list only one organization's
databases.

The database is proxied to local port 16379 over your organization's
private network, and redis-cli connects to it with the database password
already set. redis-cli must be on your PATH. To use another client, run
` + "`fly redis proxy`" + ` instead.`

		usage = "connect [name]"
	)

	cmd = command.New(usage, short, long, runConnect, command.RequireSession)
	cmd.Args = cobra.MaximumNArgs(1)

	// The preparers start background tasks and register finalizers on the
	// command context. They need to live as long as the terminal session.
	run := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		parent := cmd.Context()
		ctx, stop := redisSessionContext(parent)
		defer stop()
		cmd.SetContext(ctx)
		defer cmd.SetContext(parent)

		return run(cmd, args)
	}

	flag.Add(cmd,
		flag.Org(),
		flag.Region(),
	)

	_ = cmd.Flags().MarkDeprecated("region", "it is ignored")

	return cmd
}

type terminalSessionKey struct{}

type terminalSession struct {
	parent  context.Context
	handoff chan struct{}
}

// Keep setup cancellable. Hand off Ctrl-C just before launching redis-cli.
// SIGTERM must still work after the first Ctrl-C cancels main's context.
func redisSessionContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent.Err() != nil || !iostreams.FromContext(parent).IsStdinTTY() {
		return parent, func() {}
	}

	ctx := agent.WithSeparateProcessGroup(context.WithoutCancel(parent))
	stopDeadline := func() {}
	if deadline, ok := parent.Deadline(); ok {
		ctx, stopDeadline = context.WithDeadline(ctx, deadline)
	}
	ctx, stopSignals := signal.NotifyContext(ctx, syscall.SIGTERM)
	ctx, cancel := context.WithCancelCause(ctx)
	session := &terminalSession{parent: parent, handoff: make(chan struct{})}
	stop := context.AfterFunc(parent, func() {
		cause := context.Cause(parent)
		// main uses signal.NotifyContext, which identifies the signal in the cause.
		select {
		case <-session.handoff:
			if cause.Error() == os.Interrupt.String()+" signal received" {
				return
			}
		default:
		}
		cancel(cause)
	})

	return context.WithValue(ctx, terminalSessionKey{}, session), func() {
		stop()
		cancel(nil)
		stopSignals()
		stopDeadline()
	}
}

func runConnect(ctx context.Context) (err error) {
	io := iostreams.FromContext(ctx)

	redisCliPath, err := exec.LookPath("redis-cli")
	if err != nil {
		return fmt.Errorf("could not find redis-cli in your $PATH; install it, or run `fly redis proxy` to use another client: %w", err)
	}

	localProxyPort := "16379"

	params, password, err := getRedisProxyParams(ctx, localProxyPort)
	if err != nil {
		return err
	}

	sessionCtx, endSession := context.WithCancel(ctx)
	defer endSession()

	err = proxy.Start(sessionCtx, params)
	if err != nil {
		return err
	}

	return runRedisCLI(ctx, io, redisCliPath, localProxyPort, password)
}

func runRedisCLI(ctx context.Context, io *iostreams.IOStreams, path, port, password string) error {
	cmd := exec.CommandContext(ctx, path, "-p", port)
	// Keep HOME, TERM and the rest: redis-cli needs HOME for its history.
	cmd.Env = append(os.Environ(), fmt.Sprintf("REDISCLI_AUTH=%s", password))
	cmd.Stdout = io.Out
	cmd.Stderr = io.ErrOut
	cmd.Stdin = io.In

	if session, ok := ctx.Value(terminalSessionKey{}).(*terminalSession); ok {
		// Hand off before checking the parent. An earlier interrupt stops
		// setup here, even if the cancellation callback hasn't run yet.
		// Once Run begins the child can already be handling Ctrl-C, so
		// the callback must never kill it for that same interrupt.
		close(session.handoff)
		if session.parent.Err() != nil {
			return nil
		}
	}

	return redisCLIResult(ctx, cmd.Run())
}

func redisCLIResult(ctx context.Context, err error) error {
	var exitErr *exec.ExitError
	switch {
	case err == nil, ctx.Err() != nil:
		// A canceled flyctl command isn't a redis-cli failure.
		return nil
	case !errors.As(err, &exitErr):
		return fmt.Errorf("could not run redis-cli: %w", err)
	case interrupted(ctx, exitErr):
		return nil
	}

	// redis-cli has already printed any error; pass its status through.
	if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return &tracecmd.ExitError{Code: 128 + int(status.Signal())}
	}
	if code := exitErr.ExitCode(); code > 0 {
		return &tracecmd.ExitError{Code: code}
	}

	return fmt.Errorf("redis-cli failed: %w", err)
}

func interrupted(ctx context.Context, err *exec.ExitError) bool {
	if status, ok := err.Sys().(syscall.WaitStatus); ok && status.Signaled() && status.Signal() == syscall.SIGINT {
		return true
	}

	// Windows reports STATUS_CONTROL_C_EXIT instead of a signal.
	if uint32(err.ExitCode()) == 0xc000013a {
		return true
	}

	// A terminal interrupt can stop MONITOR without ending redis-cli.
	// A caught interrupt followed by exit(1) is indistinguishable from
	// a resumed session failing with status 1. Preserve that status.
	if err.ExitCode() != 1 || ctx.Value(terminalSessionKey{}) != nil {
		return false
	}

	// With piped input Ctrl-C still cancels the whole command. redis-cli
	// can catch the signal and exit 1 before flyctl sees the cancellation.
	select {
	case <-ctx.Done():
		return true
	case <-time.After(250 * time.Millisecond):
		return false
	}
}
