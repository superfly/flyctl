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
	started chan struct{}
}

// Keep setup cancellable. Once redis-cli starts, Ctrl-C belongs to it.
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
	session := &terminalSession{parent: parent, started: make(chan struct{})}
	stop := context.AfterFunc(parent, func() {
		cause := context.Cause(parent)
		// main uses signal.NotifyContext, which identifies the signal in the cause.
		select {
		case <-session.started:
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

	session, _ := ctx.Value(terminalSessionKey{}).(*terminalSession)
	if session == nil {
		return redisCLIResult(ctx, cmd.Run(), nil, time.Time{})
	}

	// The terminal delivers Ctrl-C directly to redis-cli. Track the most
	// recent interrupt to tell a clean exit from a later failed command.
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)
	if session.parent.Err() != nil {
		return nil
	}
	if err := cmd.Start(); err != nil {
		return redisCLIResult(ctx, err, nil, time.Time{})
	}
	// An interrupt during Start may have reached only flyctl. In that
	// case leave cancellation enabled so CommandContext stops the child.
	if session.parent.Err() == nil {
		close(session.started)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var lastInterrupt time.Time
	for {
		select {
		case err := <-done:
			return redisCLIResult(ctx, err, interrupts, lastInterrupt)
		case <-interrupts:
			lastInterrupt = time.Now()
		}
	}
}

func redisCLIResult(ctx context.Context, err error, interrupts <-chan os.Signal, lastInterrupt time.Time) error {
	var exitErr *exec.ExitError
	switch {
	case err == nil, ctx.Err() != nil:
		// A canceled flyctl command isn't a redis-cli failure.
		return nil
	case !errors.As(err, &exitErr):
		return fmt.Errorf("could not run redis-cli: %w", err)
	case interrupted(ctx, exitErr, interrupts, lastInterrupt):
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

// redis-cli can catch Ctrl-C and exit 1 shortly before or after flyctl
// sees the same signal. An earlier interrupt during MONITOR or SUBSCRIBE
// must not hide a later failure.
var interruptGrace = 250 * time.Millisecond

func interrupted(ctx context.Context, err *exec.ExitError, interrupts <-chan os.Signal, lastInterrupt time.Time) bool {
	if status, ok := err.Sys().(syscall.WaitStatus); ok && status.Signaled() && status.Signal() == syscall.SIGINT {
		return true
	}

	// Windows reports STATUS_CONTROL_C_EXIT instead of a signal.
	if uint32(err.ExitCode()) == 0xc000013a {
		return true
	}
	if err.ExitCode() != 1 {
		return false
	}
	if time.Since(lastInterrupt) < interruptGrace {
		return true
	}
	select {
	case <-interrupts:
		return true
	case <-ctx.Done():
		return true
	case <-time.After(interruptGrace):
		return false
	}
}
