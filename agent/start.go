package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/azazeal/pause"

	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/internal/cmdutil"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/filemu"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/sentry"
)

type forkError struct{ error }

func (fe forkError) Unwrap() error { return fe.error }

// IsReportedStartError reports whether StartDaemon handles Sentry reporting
// for this failure. Stop at a joined error so another failure stays visible.
func IsReportedStartError(err error) bool {
	for ; err != nil; err = errors.Unwrap(err) {
		switch err.(type) {
		case alreadyStartingError, startLockError, forkError, *startError:
			return true
		}
	}

	return false
}

type separateProcessGroupKey struct{}

// WithSeparateProcessGroup keeps a private agent out of the terminal's
// foreground group when a subprocess owns Ctrl-C. The agent still exits
// on EOF from its parent.
func WithSeparateProcessGroup(ctx context.Context) context.Context {
	return context.WithValue(ctx, separateProcessGroupKey{}, true)
}

func agentCommand(ctx context.Context, executable, logFile string) *exec.Cmd {
	cmd := exec.Command(executable, "agent", "run", logFile)
	if !Isolated() || ctx.Value(separateProcessGroupKey{}) != nil {
		cmdutil.SetSysProcAttributes(cmd)
	}

	// The shared agent outlives this command: run it from the config directory so
	// it doesn't keep the caller's directory in use (Windows won't delete that),
	// unless a relative config or socket path has to resolve against it.
	if dir := flyctl.ConfigDir(); !Isolated() && filepath.IsAbs(dir) && filepath.IsAbs(PathToSocket()) {
		cmd.Dir = dir
	}

	return cmd
}

func StartDaemon(ctx context.Context) (*Client, error) {
	c, err := startDaemon(ctx)
	if _, busy := err.(alreadyStartingError); busy {
		sentry.CaptureException(err, sentry.WithTraceID(ctx))
	}

	return c, err
}

// The caller reports lock contention only if it can't reuse the other agent.
func startDaemon(ctx context.Context) (*Client, error) {
	unlock, err := lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()

	logFile, err := createLogFile()
	if err != nil {
		return nil, err
	}

	flyctl, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := agentCommand(ctx, flyctl, logFile)

	env := os.Environ()
	env = append(env, "FLY_NO_UPDATE_CHECK=1")

	// if our tokens came from the config file, let agent get them there too
	if toks := config.Tokens(ctx); toks.FromFile() == "" {
		env = append(env, fmt.Sprintf("FLY_API_TOKEN=%s", config.Tokens(ctx).All()))
	}

	// make sure the agent listens where we'll be dialing, whether the socket
	// path was set explicitly or generated in isolated mode
	if socket := SocketPathOverride(); socket != "" {
		env = append(env, SocketPathEnvKey+"="+socket)
	}

	cmd.Env = env

	if Isolated() {
		// The private agent holds the read end of its stdin pipe: when this
		// process exits, the OS closes the write end and the agent shuts
		// itself down on EOF. The write end stays open until then because
		// the reaping goroutine below keeps cmd (and its pipes) alive.
		if _, err := cmd.StdinPipe(); err != nil {
			return nil, fmt.Errorf("failed creating agent stdin pipe: %w", err)
		}
	}

	if err := cmd.Start(); err != nil {
		err = forkError{err}
		sentry.CaptureException(err, sentry.WithTraceID(ctx))

		return nil, fmt.Errorf("failed starting agent process: %w", err)
	}

	if Isolated() {
		// reap the child if it exits before we do
		go func() { _ = cmd.Wait() }()
	}

	if logger := logger.MaybeFromContext(ctx); logger != nil {
		logger.Debugf("started agent process (pid: %d, log: %s)", cmd.Process.Pid, logFile)
	}

	switch client, err := waitForClient(ctx, DefaultClient); {
	case err == nil:
		return client, nil
	case ctx.Err() != nil:
		return nil, ctx.Err()
	default:
		log := readLogFile(logFile)

		err = &startError{
			error:   expectedIfSocketPathTooLong(err, PathToSocket()),
			logFile: logFile,
			log:     log,
		}

		if log != "" {
			sentry.CaptureException(err, sentry.WithExtra("log", log), sentry.WithTraceID(ctx))
		} else {
			sentry.CaptureException(err, sentry.WithTraceID(ctx))
		}

		return nil, err
	}
}

// MaxUnixSocketPath is the portable limit on unix socket paths (sun_path is
// 108 bytes on Linux, 104 on the BSDs and macOS, NUL included).
const MaxUnixSocketPath = 103

// expectedIfSocketPathTooLong marks a start failure as expected when the
// agent could never have bound its socket. The agent process refuses such a
// path and says so in its log; this side only sees it fail to come up.
func expectedIfSocketPathTooLong(err error, socket string) error {
	// Where the agent listens on a named pipe instead, the length is no
	// explanation and the failure is reported.
	if bindsUnixSocket() && len(socket) > MaxUnixSocketPath {
		return flyerr.Expected(err)
	}

	return err
}

// UnixSocketsBlocked reports whether err means the system refused to create a
// unix socket at all, as some sandboxes do. No socket path works there, unlike
// a refusal to bind or connect to one path.
func UnixSocketsBlocked(err error) bool {
	var se *os.SyscallError

	return errors.As(err, &se) && se.Syscall == "socket" && errors.Is(se.Err, syscall.EPERM)
}

type alreadyStartingError struct{ error }

func (ase alreadyStartingError) Unwrap() error { return ase.error }

func (alreadyStartingError) Error() string {
	return "another process is already starting the agent"
}

type startLockError struct{ error }

func (e startLockError) Unwrap() error { return e.error }

func (e startLockError) Error() string {
	const msg = "failed to acquire agent start lock"
	// Keep the filesystem reason without including the user's socket path.
	var pe *os.PathError
	if errors.As(e.error, &pe) {
		return msg + ": " + pe.Err.Error()
	}

	return msg
}

func lockPath() string {
	// keep the lock next to the socket when one invocation-specific socket is
	// in use so that concurrent isolated invocations don't serialize on the
	// shared lock
	if socket := SocketPathOverride(); socket != "" {
		return socket + ".start.lock"
	}

	return filepath.Join(flyctl.ConfigDir(), "flyctl.agent.start.lock")
}

func lock(ctx context.Context) (unlock filemu.UnlockFunc, err error) {
	switch unlock, err = filemu.Lock(ctx, lockPath()); {
	case err == nil:
		break // all done
	case ctx.Err() != nil:
		err = ctx.Err() // parent canceled or deadlined
	default:
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, alreadyStartingError{err}
		}
		err = startLockError{err}
		sentry.CaptureException(err, sentry.WithTraceID(ctx))
	}

	return
}

func readLogFile(path string) (log string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}

	const limit = 10 * 1 << 10
	if len(data) > limit {
		data = data[:limit]
	}

	return string(data)
}

type startError struct {
	error
	logFile string
	log     string
}

func (*startError) Error() string {
	return "agent: failed to start"
}

func (se *startError) Unwrap() error { return se.error }

func (se *startError) Description() string {
	var sb strings.Builder

	fmt.Fprintln(&sb, "The agent failed to start with the following error log:")
	fmt.Fprintln(&sb)
	fmt.Fprintln(&sb, se.log)
	fmt.Fprintln(&sb)
	fmt.Fprintf(&sb, "A copy of this log has been saved at %s", se.logFile)

	return sb.String()
}

func waitForClient(ctx context.Context, dial func(context.Context) (*Client, error)) (*Client, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, 5*time.Second, fmt.Errorf("waiting for agent client: %w", context.DeadlineExceeded))
	defer cancel()

	var blocked, otherFailure bool
	for {
		pause.For(ctx, 50*time.Millisecond)
		if ctx.Err() != nil {
			break
		}

		c, err := dial(ctx)
		if err == nil {
			return c, nil
		}
		if UnixSocketsBlocked(err) {
			blocked = true
		} else {
			otherFailure = true
		}
	}

	// A sandbox explains the timeout only if every dial failed to create
	// a socket. Keep mixed failures visible even if the last dial was blocked.
	if blocked && !otherFailure {
		return nil, flyerr.Expected(ctx.Err())
	}

	return nil, ctx.Err()
}

func createLogFile() (path string, err error) {
	var dir string
	if dir, err = setupLogDirectory(); err != nil {
		return
	}

	var f *os.File
	if f, err = os.CreateTemp(dir, "*.log"); err != nil {
		err = fmt.Errorf("failed creating log file: %w", err)
	} else if err = f.Close(); err != nil {
		err = fmt.Errorf("failed closing log file: %w", err)
	} else {
		path = f.Name()
	}

	return
}

func setupLogDirectory() (dir string, err error) {
	dir = filepath.Join(flyctl.ConfigDir(), "agent-logs")

	if err = os.MkdirAll(dir, 0o700); err != nil {
		err = fmt.Errorf("failed creating agent log directory at %s: %w", dir, err)

		return
	}

	var entries []fs.DirEntry
	if entries, err = os.ReadDir(dir); err != nil {
		err = fmt.Errorf("failed reading agent log directory entries: %v", err)

		return
	}

	type agentLogFile struct {
		path    string
		modTime time.Time
	}
	var remaining []agentLogFile

	cutoff := time.Now().AddDate(0, 0, -1)

	for _, entry := range entries {
		inf, e := entry.Info()
		if e != nil || !inf.Mode().IsRegular() || !strings.HasSuffix(inf.Name(), ".log") {
			continue
		}
		p := filepath.Join(dir, inf.Name())
		if inf.ModTime().Before(cutoff) {
			_ = os.Remove(p)
		} else {
			remaining = append(remaining, agentLogFile{path: p, modTime: inf.ModTime()})
		}
	}

	const maxKeep = 10
	if len(remaining) > maxKeep {
		sort.Slice(remaining, func(i, j int) bool {
			return remaining[i].modTime.After(remaining[j].modTime)
		})
		for i := maxKeep; i < len(remaining); i++ {
			_ = os.Remove(remaining[i].path)
		}
	}

	return
}
