package sprites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	sprites "github.com/superfly/sprites-go"
	"golang.org/x/sync/errgroup"

	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/iostreams"
)

// detachChar is Ctrl+\. Typing it in a TTY session disconnects and leaves the
// session running on the sprite.
const detachChar = 0x1C

// interruptedExitCode is what a shell reports for a command ended by Ctrl+C.
const interruptedExitCode = 130

// interruptGrace is how long a start that was in flight when interrupted gets
// to finish, so a command that did start can be told to stop, and how long a
// command stopped other than by Ctrl+C gets to exit. It is a variable so tests
// need not wait for it.
var interruptGrace = 5 * time.Second

const (
	// A command that cannot connect is retried this many times in total,
	// waiting startRetryDelay and then twice as long each time.
	defaultStartAttempts = 5
	startRetryMaxDelay   = 16 * time.Second

	// startAttemptsEnv overrides defaultStartAttempts. The sprite CLI reads
	// the same variable.
	startAttemptsEnv = "SPRITE_EXEC_MAX_RETRIES"
)

// startRetryDelay is the wait before the first retry. It is a variable so
// tests need not wait for it.
var startRetryDelay = time.Second

func startAttempts() int {
	if n, err := strconv.Atoi(os.Getenv(startAttemptsEnv)); err == nil && n > 0 {
		return n
	}

	return defaultStartAttempts
}

// httpStatusRegex finds the status code in the SDK's plain-text errors.
var httpStatusRegex = regexp.MustCompile(`(?i)\b(?:status|HTTP)[ :]+(\d{3})\b`)

// isTransient reports whether a failure to start a command is safe to retry.
// That means the request provably never reached the sprite: the connection
// could not be made, or a proxy answered that nothing was there to take it.
// A timeout or a reset connection is not retried, because the command may
// already be running and running it again could do its work twice.
func isTransient(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}

	unavailable := func(status int) bool {
		return status == http.StatusBadGateway || status == http.StatusServiceUnavailable
	}

	var apiErr *sprites.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode != sprites.ErrCodeFileTooLarge && unavailable(apiErr.StatusCode)
	}

	msg := err.Error()

	if m := httpStatusRegex.FindStringSubmatch(msg); m != nil {
		status, _ := strconv.Atoi(m[1])
		return unavailable(status)
	}

	msg = strings.ToLower(msg)

	for _, sign := range []string{"connection refused", "no such host", "temporary failure in name resolution"} {
		if strings.Contains(msg, sign) {
			return true
		}
	}

	return false
}

// httpStatus returns the HTTP status the API answered a failed request with, or
// 0 if it gave no answer.
func httpStatus(err error) int {
	var apiErr *sprites.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode
	}

	m := httpStatusRegex.FindStringSubmatch(err.Error())
	if m == nil {
		return 0
	}

	status, _ := strconv.Atoi(m[1])

	return status
}

// terminalEnv is the local environment forwarded to TTY sessions so the remote
// terminal behaves like the local one.
var terminalEnv = []string{"TERM", "COLORTERM", "LANG", "LC_ALL"}

func newExec() *cobra.Command {
	const (
		short = "Run a command in a sprite"

		long = `Run a command in a sprite and exit with its exit status.

Everything after the command name is passed to the command, so flags for
'fly sprites exec' itself must come before it. Use -- to make the split
explicit.

Without --tty the command's output is streamed and stdin is forwarded only
when it is piped or --stdin is passed. With --tty a pseudo-terminal is
allocated; press Ctrl+\ to detach and leave the command running, then use
'fly sprites attach' to reconnect.

Ports the command opens are forwarded to the same port on localhost while it
runs, unless --no-port-forward is passed.

--timeout stops the command once it has run that long: it is sent TERM, then
KILL if it is still running a few seconds later, and 'fly sprites exec' exits
with status 124.

If the connection drops after the command starts, it is reattached for up to
a minute and its output resumes where it left off. That is not done while
stdin is forwarded from a pipe or file, since input sent around the drop may
have been lost; 'fly sprites sessions attach' reconnects to watch its output.

In a TTY session, a program in the sprite can open an http or https URL in
your local browser, as the sprite's xdg-open does.

--http-post runs the command with a single HTTP POST request instead of a
WebSocket, for networks that block WebSockets. It works only with Sprites 2
sprites, and cannot be combined with --tty or --timeout. The command is not reattached if the connection drops,
and the ports it opens are not forwarded.

--user runs the command as another user than the image's default: a user
name, a uid, or user:group, as in an image's USER. It needs --http-post for
now, because flyctl's WebSocket exec can't pass a user yet.
`
	)

	cmd := newCommand("exec [flags] -- <command> [args...]", short, long, runExec)
	cmd.Aliases = []string{"x"}
	cmd.Args = cobra.ArbitraryArgs
	cmd.Example = `  fly sprites exec -- ls -la
  fly sprites exec --dir /app -e KEY=value -e FOO=bar -- env
  printf 'hello' | fly sprites exec --stdin -- cat
  fly sprites exec --tty -- /bin/bash
  fly sprites exec --timeout 5m -- make test
  fly sprites exec --http-post --user root -- apt-get update
  fly sprites exec -o my-org -s my-sprite -- npm start`

	// Stop parsing flags at the command name so its own flags reach it. This
	// differs from the sprite CLI, which keeps parsing and so reads
	// "exec ls -s other" as targeting the sprite "other".
	cmd.Flags().SetInterspersed(false)

	// A command that itself starts with a dash still needs "--" in front.
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return flyerr.WithSuggestion(err,
			"If this flag is meant for the command run in the sprite, put -- before the command: fly sprites exec [flags] -- <command> [args...]")
	})

	flag.Add(cmd,
		flag.String{
			Name:        "dir",
			Description: "Working directory for the command",
		},
		flag.Bool{
			Name:        "tty",
			Description: "Allocate a pseudo-terminal",
			Aliases:     []string{"pty"},
		},
		flag.StringArray{
			Name:        "env",
			Shorthand:   "e",
			Description: "Environment variable as KEY=value (can be repeated)",
		},
		flag.Bool{
			Name:        "stdin",
			Description: "Read and forward stdin (without --tty)",
		},
		flag.Bool{
			Name:        "no-stdin",
			Description: "Do not read or forward stdin (without --tty)",
		},
		flag.Bool{
			Name:        "no-port-forward",
			Description: "Do not forward ports opened by the command to localhost",
		},
		flag.StringArray{
			Name:        "file",
			Description: "Upload a local file before running, as source:dest (can be repeated)",
		},
		flag.Duration{
			Name:        "timeout",
			Description: "Stop the command after it has run this long, such as 30s or 10m",
		},
		flag.Bool{
			Name:        "http-post",
			Description: "Use an HTTP POST request instead of a WebSocket (without --tty)",
		},
		flag.String{
			Name:        "user",
			Description: "Run the command as this user, uid or user:group (needs --http-post)",
		},
	)

	return streaming(cmd)
}

func runExec(ctx context.Context, s *session) error {
	io := iostreams.FromContext(ctx)

	args := flag.Args(ctx)
	if len(args) == 0 {
		return flyerr.WithSuggestion(
			errors.New("a command is required"),
			"Use 'fly sprites console' for an interactive shell, or 'fly sprites sessions' to manage running sessions.",
		)
	}

	var (
		tty     = flag.GetBool(ctx, "tty")
		stdin   = flag.GetBool(ctx, "stdin")
		noStdin = flag.GetBool(ctx, "no-stdin")
		dir     = flag.GetString(ctx, "dir")
		post    = flag.GetBool(ctx, "http-post")
		user    = flag.GetString(ctx, "user")
	)

	switch {
	case stdin && noStdin:
		return errors.New("--stdin and --no-stdin cannot be used together")
	case stdin && tty:
		return errors.New("--stdin is not supported with --tty")
	case noStdin && tty:
		return errors.New("--no-stdin is not supported with --tty")
	case post && tty:
		return errors.New("--http-post is not supported with --tty")
	case post && flag.IsSpecified(ctx, "timeout"):
		return errors.New("--http-post is not supported with --timeout")
	case flag.IsSpecified(ctx, "user") && strings.TrimSpace(user) == "":
		return errors.New("invalid --user: must not be empty")
	case user != "" && !post:
		// The SDK's WebSocket exec has no way to send a user, and running
		// the command as the default user instead would be worse than failing.
		return errors.New("--user needs --http-post: flyctl's WebSocket exec can't pass a user yet")
	}

	timeout := flag.GetDuration(ctx, "timeout")
	if flag.IsSpecified(ctx, "timeout") && timeout < time.Millisecond {
		return fmt.Errorf("invalid --timeout %s: must be positive", timeout)
	}

	files, err := parseFileSpecs(flag.GetStringArray(ctx, "file"))
	if err != nil {
		return err
	}

	sprite, err := s.sprite(ctx, "")
	if err != nil {
		return err
	}

	// An upload may be what starts the sprite, so the wait counts from
	// before it.
	connected := noticeSlowStart(io, sprite.Name())
	defer connected()

	if err := uploadFiles(ctx, io, sprite, dir, files); err != nil {
		return err
	}

	envValues := flag.GetStringArray(ctx, "env")
	env := parseEnv(envValues)

	// Comma-separated pairs still work, as the sprite CLI took them, but a
	// value with ",NAME=" in it can't be told apart from two pairs.
	// The warning names the variables, not their values, which may be secret.
	if len(envValues) == 1 && len(env) > 1 {
		names := make([]string, len(env))
		for i, pair := range env {
			name, _, _ := strings.Cut(pair, "=")
			names[i] = "-e " + name + "=..."
		}

		fmt.Fprintf(io.ErrOut, "Warning: one --env with comma-separated pairs is deprecated; use -e once per variable: %s\n",
			strings.Join(names, " "))
	}

	opts := remoteOptions{
		args:        args,
		dir:         dir,
		env:         env,
		tty:         tty,
		portForward: !flag.GetBool(ctx, "no-port-forward"),
		timeout:     timeout,
		user:        user,
	}

	// Forward stdin when asked to, or when something is piped in.
	if !tty && !noStdin && (stdin || !io.IsStdinTTY()) {
		opts.stdin = io.In
	}

	if post {
		// The request lasts as long as the command, so the sprite's start
		// can't be told apart from the command's own run.
		connected()

		return runExecHTTP(ctx, s, sprite.Name(), opts)
	}

	opts.connected = connected

	return runRemote(ctx, sprite, opts)
}

// envPairStart matches the start of a KEY= pair that follows a comma.
var envPairStart = regexp.MustCompile(`,\s*[A-Za-z_][A-Za-z0-9_]*=`)

// parseEnv turns --env values into KEY=value pairs. Given once, the value may
// hold several comma-separated pairs, as the sprite CLI accepts. Given more
// than once, each value is one pair taken literally, which is the way to pass
// a value that itself contains ",NAME=" text, such as a connection string.
func parseEnv(values []string) []string {
	if len(values) == 1 {
		return splitEnv(values[0])
	}

	var env []string

	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			env = append(env, value)
		}
	}

	return env
}

// splitEnv splits comma-separated KEY=value pairs. A comma only separates
// pairs when another KEY= follows it, so a value may contain plain commas.
func splitEnv(value string) []string {
	var env []string

	for {
		loc := envPairStart.FindStringIndex(value)
		if loc == nil {
			break
		}

		if pair := strings.TrimSpace(value[:loc[0]]); pair != "" {
			env = append(env, pair)
		}

		value = value[loc[0]+1:]
	}

	if pair := strings.TrimSpace(value); pair != "" {
		env = append(env, pair)
	}

	return env
}

type fileSpec struct {
	source string
	dest   string
}

func parseFileSpecs(values []string) ([]fileSpec, error) {
	specs := make([]fileSpec, 0, len(values))

	for _, value := range values {
		// Skip the colon of a Windows drive letter, as in C:\dir\file:/dest.
		skip := 0
		if runtime.GOOS == "windows" && len(value) > 2 && value[1] == ':' && strings.Contains(value[2:], ":") &&
			(value[2] == '\\' || value[2] == '/') && isLetter(value[0]) {
			skip = 2
		}

		source, dest, ok := strings.Cut(value[skip:], ":")
		source = value[:skip] + source

		if !ok || source == "" || dest == "" {
			return nil, fmt.Errorf("invalid --file %q: expected source:dest", value)
		}

		specs = append(specs, fileSpec{source: source, dest: dest})
	}

	return specs, nil
}

func isLetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// uploadFiles writes local files into the sprite before a command runs.
// Relative destinations are resolved against dir, or the sprite user's home
// directory when it is empty.
func uploadFiles(ctx context.Context, io *iostreams.IOStreams, sprite *sprites.Sprite, dir string, files []fileSpec) error {
	if len(files) == 0 {
		return nil
	}

	// Without --dir, resolve relative destinations where `file push` does.
	if dir == "" {
		dir = remoteHome
	}

	fsys := sprite.FilesystemAt(dir)

	var mu sync.Mutex

	g, gctx := errgroup.WithContext(ctx)

	for _, file := range files {
		g.Go(func() error {
			info, err := os.Stat(file.source)
			if err != nil {
				return fmt.Errorf("failed to read %s: %w", file.source, err)
			}

			data, err := os.ReadFile(file.source)
			if err != nil {
				return fmt.Errorf("failed to read %s: %w", file.source, err)
			}

			// Keep the local permissions, so an uploaded script stays
			// executable.
			if err := fsys.WriteFileContext(gctx, file.dest, data, info.Mode().Perm()); err != nil {
				return uploadError(err, file.source, file.dest, len(data))
			}

			mu.Lock()
			defer mu.Unlock()

			fmt.Fprintf(io.ErrOut, "Uploaded %s -> %s (%d bytes)\n", file.source, file.dest, len(data))

			return nil
		})
	}

	return g.Wait()
}

// remoteOptions describes a command to run in a sprite, or a session to
// attach to.
type remoteOptions struct {
	// args is the command to run. It is unused when attaching.
	args []string
	dir  string
	env  []string
	tty  bool

	// stdin is forwarded to a non-TTY command. TTY commands always read the
	// terminal.
	stdin io.Reader

	portForward bool

	// sessionID attaches to an existing session instead of starting a
	// command.
	sessionID string

	// replay asks a non-TTY session for its output from the beginning.
	replay bool

	// detachMessage is printed when the user detaches with Ctrl+\.
	detachMessage string

	// timeout, when set, stops the command once it has run this long.
	timeout time.Duration

	// user, when set, runs the command as that user. Only runExecHTTP can.
	user string

	// connected, when set, is called once the command has started, before the
	// terminal is made raw.
	connected func()
}

// runRemote runs a command in a sprite, wiring it to the local terminal, and
// returns an ExitCodeError carrying its exit status when that is not zero.
//
// If the connection drops once the session has started, it reattaches to the
// session and carries on from the last output received, unless input was
// being forwarded from a pipe or file, which could be lost or repeated.
func runRemote(ctx context.Context, sprite *sprites.Sprite, opts remoteOptions) error {
	io := iostreams.FromContext(ctx)

	// The command gets a context of its own, so that an interrupt can be
	// relayed to the remote process before the connection is dropped.
	parent := ctx

	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	defer cancel()

	// The terminal the user is typing at, when there is one and the command
	// wants a pty.
	var tty localTerminal
	if opts.tty {
		tty = openTerminal()
	}

	interactive := tty != nil

	// Before anything the remote program prints can change them.
	if interactive && io.IsStdoutTTY() {
		saveTerminal(io.Out)
	}

	detached := make(chan struct{})

	// Ctrl+\ is also typed before the terminal is raw, while connecting, when
	// it arrives as SIGQUIT. Left alone, that would dump goroutines and exit.
	var quit <-chan os.Signal
	if interactive {
		q := make(chan os.Signal, 1)
		signal.Notify(q, syscall.SIGQUIT)
		defer signal.Stop(q)
		quit = q
	}

	// restore puts the local terminal back once it has been made raw.
	restore := func() {}

	// raw is set while the terminal is raw, when lines need a carriage
	// return too.
	var raw atomic.Bool

	notify := func(msg string) {
		if raw.Load() {
			fmt.Fprint(io.ErrOut, "\r\n"+msg+"\r\n")
		} else {
			fmt.Fprintln(io.ErrOut, msg)
		}
	}

	detach := func() error {
		// Dropping the connection leaves the session running on the sprite.
		cancel()
		restore()

		msg := opts.detachMessage
		if msg == "" {
			msg = "Detached. Reconnect with 'fly sprites attach'."
		}
		fmt.Fprintln(io.ErrOut, msg)

		return nil
	}

	// What the server says about the session, for signaling it without the
	// WebSocket and for reattaching to it.
	session := &sessionInfo{id: opts.sessionID}

	env := opts.env
	if opts.tty {
		env = withTerminalEnv(env)
	}

	// Output is counted, so that a reattach can ask for what follows it. A
	// new command's output is counted from its start, and so is a replayed
	// session's. A TTY session attached to without an offset is shown its
	// recent screen, from an offset that is not known.
	cursor := &outputCursor{}
	stdout, stderr := cursor.writer(io.Out), cursor.writer(io.ErrOut)
	offsetKnown := opts.sessionID == "" || opts.replay

	// afterGap is set once a reattach has skipped output the sprite no longer
	// kept, after which reattaches go without an offset.
	var afterGap bool

	var browser *browserMonitor
	if opts.tty {
		browser = newBrowserMonitor(notify)
		stdout = teeWriter(browser, stdout)
	}

	// Input is what the user types, or what is piped in.
	var input interface{ Read([]byte) (int, error) }

	// Input from a pipe or a file can't be resumed: what was sent around a
	// drop may or may not have arrived.
	resumable := true

	switch {
	case interactive:
		// Ctrl+\ only means "detach" when it is typed. Piped input may hold
		// that byte as data.
		input = &detachReader{r: tty.Input(), detached: detached}
	case opts.tty:
		input = os.Stdin
		resumable = false
	case opts.stdin != nil:
		input = opts.stdin
		// /dev/null, as cron, CI and nohup give, holds nothing a drop can lose.
		resumable = io.IsStdinTTY() || isDevNull(opts.stdin)
	}

	var shared *remoteInput
	if input != nil && resumable {
		shared = newRemoteInput(input)
	}

	handlePorts, stopForwarding := forwardPorts(ctx, sprite, opts.portForward)
	defer stopForwarding()

	// connect makes a fresh connection, since one that failed to start
	// cannot be started again. With id it attaches to that session, from
	// offset when that is given, and shows notice once attached. reattach
	// says it replaces a connection that dropped.
	connect := func(id string, offset *int64, notice string, reattach bool) *connection {
		connCtx, connCancel := context.WithCancel(ctx)

		var cmd *sprites.Cmd
		if id != "" {
			cmd = sprite.AttachSessionContext(connCtx, id)
		} else {
			cmd = sprite.CommandContext(connCtx, opts.args[0], opts.args[1:]...)
			cmd.Dir = opts.dir
		}

		if len(env) > 0 {
			cmd.Env = env
		}

		cmd.Stdout = stdout
		cmd.Stderr = stderr

		if opts.tty {
			cmd.SetTTY(true)

			if interactive {
				if rows, cols, ok := tty.Size(); ok {
					_ = cmd.SetTTYSize(rows, cols)
				}
			}
		}

		if offset != nil {
			cmd.SetOutputOffset(*offset)
		}

		endInput := func() {}

		switch {
		case shared != nil:
			cmd.Stdin, endInput = shared.conn()
		case input != nil:
			cmd.Stdin = input
		}

		// A reattach without an offset is sent the session's recent screen,
		// so start it on a clean one rather than below what is there.
		redraw := reattach && opts.tty && offset == nil

		attached := make(chan struct{})
		var once sync.Once

		cmd.TextMessageHandler = func(data []byte) {
			session.observe(data)

			if isSessionInfo(data) {
				// This runs in the connection's read loop, so what is
				// written here comes before the session's output.
				once.Do(func() {
					if redraw && raw.Load() {
						fmt.Fprint(io.Out, "\033[2J\033[H")
					}

					if notice != "" {
						notify(notice)
					}

					if browser != nil && offset == nil && id != "" {
						browser.quiet(time.Second)
					}

					close(attached)
				})
			}

			handlePorts(data)
		}

		return &connection{
			cmd:      cmd,
			attached: attached,
			release: func() {
				endInput()
				connCancel()
			},
		}
	}

	var initialOffset *int64
	if opts.replay {
		initialOffset = new(int64)
	}

	// Connecting can fail briefly, for instance while a paused sprite wakes.
	// Only failures where the command cannot have started are retried.
	var conn *connection

	for attempt, delay := 1, startRetryDelay; ; attempt, delay = attempt+1, min(delay*2, startRetryMaxDelay) {
		conn = connect(opts.sessionID, initialOffset, "", false)

		startDone := make(chan error, 1)
		go func() { startDone <- conn.cmd.Start() }()

		var err error

		select {
		case err = <-startDone:
		case <-quit:
			conn.release()
			return detach()
		case <-parent.Done():
			// Interrupted while connecting. The request may already have
			// reached the sprite, so see the start through: if the command
			// did start, the interrupt is relayed to it below instead of
			// leaving it running unattended.
			select {
			case err = <-startDone:
			case <-time.After(interruptGrace):
				err = context.Canceled
			}

			if err != nil {
				conn.release()
				return &flyerr.ExitCodeError{Code: interruptedExitCode}
			}
		}

		if err == nil {
			break
		}

		conn.release()

		if attempt >= startAttempts() || !isTransient(err) {
			return fmt.Errorf("failed to start command: %w", err)
		}

		fmt.Fprintf(io.ErrOut, "Connection failed (%v), retrying in %s...\n", err, delay)

		select {
		case <-parent.Done():
			return &flyerr.ExitCodeError{Code: interruptedExitCode}
		case <-time.After(delay):
		}
	}

	if opts.connected != nil {
		opts.connected()
	}

	// The connection in use, which changes when the session is reattached.
	var current atomic.Pointer[sprites.Cmd]
	current.Store(conn.cmd)

	if interactive {
		restoreMode, err := tty.MakeRaw()
		if err != nil {
			conn.release()
			return fmt.Errorf("failed to set the terminal to raw mode: %w", err)
		}

		raw.Store(true)

		var once sync.Once
		restore = func() {
			once.Do(func() {
				raw.Store(false)

				// Only a terminal understands these; a redirected stdout
				// would get them as stray bytes.
				if io.IsStdoutTTY() {
					resetTerminal(io.Out)
				}

				restoreMode()
			})
		}
		defer restore()

		// The size given before the start is not applied to the new terminal,
		// so send it again now that the command is running.
		if rows, cols, ok := tty.Size(); ok {
			_ = conn.cmd.SetTTYSize(rows, cols)
		}

		stopResize := tty.WatchResize(func(rows, cols uint16) {
			_ = current.Load().SetTTYSize(rows, cols)
		})
		defer stopResize()
	}

	conn.wait()

	var timedOut <-chan time.Time
	if opts.timeout > 0 {
		timer := time.NewTimer(opts.timeout)
		defer timer.Stop()
		timedOut = timer.C
	}

	for {
		select {
		case <-timedOut:
			outcome := stopTimedOut(io, sprite, conn.cmd, session, conn.waitDone)
			conn.release()
			cancel()
			restore()

			return timeoutResult(io, opts.timeout, outcome)
		case <-detached:
			conn.release()
			return detach()
		case <-quit:
			conn.release()
			return detach()
		case <-parent.Done():
			// Interrupted locally. For a command this run started, dropping the
			// connection would leave it running, so ask it to stop and wait for
			// it to. A session this run only attached to is someone else's to
			// stop: Ctrl+C there just stops watching.
			if opts.sessionID == "" {
				if exited, err := stopRemote(parent, io, sprite, conn.cmd, session, conn.waitDone); exited {
					conn.release()
					cancel()
					restore()

					return remoteResult(err)
				}
			}

			conn.release()
			cancel()
			restore()

			return &flyerr.ExitCodeError{Code: interruptedExitCode}
		case err := <-conn.waitDone:
			conn.release()

			id := session.get()
			if id == "" || !isConnectionDrop(err) || ctx.Err() != nil {
				restore()
				return remoteResult(err)
			}

			if !resumable {
				restore()
				return stdinForwardedError(sprite, id, err)
			}

			r := &reattacher{
				id: id,
				connect: func(offset *int64, notice string) *connection {
					return connect(id, offset, notice, true)
				},
				offset:      cursor.offset,
				offsetKnown: offsetKnown,
				notify:      notify,
				detached:    detached,
				quit:        quit,
				interrupt:   parent.Done(),
				timedOut:    timedOut,
				afterGap:    afterGap,
			}

			next, outcome, rerr := r.run(err)

			switch outcome {
			case reattached:
				conn = next
				current.Store(conn.cmd)

				// Past a skipped gap the output count no longer matches the
				// sprite's, so a later reattach can't ask for an offset.
				if r.gapSkipped {
					offsetKnown, afterGap = false, true
				}

				// The sprite does not apply the size given when attaching.
				if interactive {
					if rows, cols, ok := tty.Size(); ok {
						_ = conn.cmd.SetTTYSize(rows, cols)
					}
				}
			case reattachDetached:
				return detach()
			case reattachInterrupted:
				cancel()
				restore()

				// A command this run started is not left running unattended.
				if opts.sessionID == "" {
					interruptSession(parent, io, sprite, id)
				}

				return &flyerr.ExitCodeError{Code: interruptedExitCode}
			case reattachTimedOut:
				// No connection to stop the command on: signal it by ID.
				// Nothing more will be shown, so give the terminal back first.
				restore()
				outcome := stopTimedOut(io, sprite, conn.cmd, session, nil)
				cancel()

				return timeoutResult(io, opts.timeout, outcome)
			default:
				restore()

				// The command may have ended while the connection was down,
				// taking its session, and its exit status, with it.
				if mayHaveEnded(rerr) && sessionEnded(sprite, id) {
					return sessionEndedError(id, err)
				}

				return flyerr.WithSuggestion(rerr, reattachSuggestion(sprite, id))
			}
		}
	}
}

// interruptSession relays a local interrupt to a session by ID, for when
// there is no connection to send it on.
func interruptSession(parent context.Context, io *iostreams.IOStreams, sprite *sprites.Sprite, id string) {
	name := remoteSignalName(context.Cause(parent))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := sprite.SignalSession(ctx, id, name); err != nil {
		fmt.Fprintf(io.ErrOut, "Could not relay the interrupt to session %s: %v\n", id, err)
		return
	}

	fmt.Fprintf(io.ErrOut, "Sent %s to session %s.\n", name, id)
}

// isSessionInfo reports whether a text message is the server's session_info.
func isSessionInfo(data []byte) bool {
	var msg struct {
		Type string `json:"type"`
	}

	return json.Unmarshal(data, &msg) == nil && msg.Type == "session_info"
}

// remoteResult turns what waiting for a remote command returned into this
// command's result.
func remoteResult(err error) error {
	var exitErr *sprites.ExitError

	switch {
	case err == nil:
		return nil
	case errors.As(err, &exitErr):
		return &flyerr.ExitCodeError{Code: remoteExitCode(exitErr)}
	default:
		return err
	}
}

// remoteExitCode is a remote command's exit status as a process exit status.
// A status outside 0-255, which a process can't exit with, becomes 255
// rather than wrapping around (os.Exit(-1) is 4294967295 on Windows).
func remoteExitCode(exitErr *sprites.ExitError) int {
	if code := exitErr.ExitCode(); code >= 0 && code <= 255 {
		return code
	}

	return 255
}

// interruptsToDisconnect is how many local interrupts, the first included,
// it takes to stop waiting for a remote command that will not exit.
const interruptsToDisconnect = 3

// stopRemote relays a local interrupt to the command this run started and
// waits for it to exit, so that its own exit status is reported. After Ctrl+C
// it stays attached: each further Ctrl+C is relayed again, and the last of
// interruptsToDisconnect disconnects. Anything else that stops the run, such
// as SIGTERM from a supervisor, waits only interruptGrace, since nobody may be
// there to press Ctrl+C. It reports false when the command could not be
// signaled or did not exit.
func stopRemote(parent context.Context, io *iostreams.IOStreams, sprite *sprites.Sprite, cmd *sprites.Cmd, session *sessionInfo, waitDone <-chan error) (exited bool, err error) {
	cause := context.Cause(parent)
	name := remoteSignalName(cause)
	attached := isInterrupt(cause)

	// The interrupt that got here has already been taken by the process's
	// own handler; later ones arrive on this channel.
	var more chan os.Signal
	if attached {
		more = make(chan os.Signal, 1)
		signal.Notify(more, interruptSignals()...)
		defer signal.Stop(more)
	}

	var grace <-chan time.Time
	if !attached {
		grace = time.After(interruptGrace)
	}

	for sent := 1; ; sent++ {
		if err := signalRemote(cmd, sprite, session, name); err != nil {
			// The command may have exited just before the signal could be
			// sent, closing the connection. Then report its exit status.
			exited, waitErr := exitedAfter(waitDone, grace, more)
			if exited {
				return true, waitErr
			}

			if waitErr != nil {
				err = fmt.Errorf("%w (the connection ended: %v)", err, waitErr)
			}
			fmt.Fprintf(io.ErrOut, "Could not relay the interrupt to the remote command: %v\n", err)

			return false, nil
		}

		if sent == 1 {
			msg := fmt.Sprintf("Sent %s to the remote command.", name)
			if attached {
				msg += fmt.Sprintf(" Press Ctrl+C %d more times to disconnect.", interruptsToDisconnect-1)
			}
			fmt.Fprintln(io.ErrOut, msg)
		}

		select {
		case err := <-waitDone:
			return true, err
		case <-grace:
			return false, nil
		case sig := <-more:
			if sent+1 >= interruptsToDisconnect {
				fmt.Fprintln(io.ErrOut, "Disconnected. The remote command may still be running.")
				return false, nil
			}

			name = remoteSignalName(signalCause(sig))
		}
	}
}

// exitAfterSignalErrorWait is how long stopRemote waits, after failing to
// signal the remote command, to see whether it exited anyway.
const exitAfterSignalErrorWait = 2 * time.Second

// exitedAfter waits up to exitAfterSignalErrorWait for the remote command to
// finish, stopping early when grace runs out or another interrupt arrives on
// more. It reports whether the command exited, with nil or its
// *sprites.ExitError. Any other error from waiting, such as a dropped
// connection, isn't an exit and is returned with false.
func exitedAfter(waitDone <-chan error, grace <-chan time.Time, more <-chan os.Signal) (bool, error) {
	select {
	case err := <-waitDone:
		var exitErr *sprites.ExitError
		if err == nil || errors.As(err, &exitErr) {
			return true, err
		}

		return false, err
	case <-time.After(exitAfterSignalErrorWait):
	case <-grace:
	case <-more:
	}

	return false, nil
}

// signalRemote sends a signal to a running command. Tests replace it.
var signalRemote = signalRemoteCommand

// signalRemoteCommand sends a signal to a running command, over its WebSocket
// or, when that fails, through the API by session ID.
func signalRemoteCommand(cmd *sprites.Cmd, sprite *sprites.Sprite, session *sessionInfo, name string) error {
	err := cmd.Signal(name)
	if err == nil {
		return nil
	}

	id := session.get()
	if id == "" {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	return sprite.SignalSession(ctx, id, name)
}

// remoteSignalName is the remote signal that stands for the local one that
// caused cause: TERM for SIGTERM, INT for anything else.
func remoteSignalName(cause error) string {
	if cause != nil && strings.HasPrefix(cause.Error(), syscall.SIGTERM.String()) {
		return "TERM"
	}

	return "INT"
}

// isInterrupt reports whether cause is the process receiving os.Interrupt, as
// Ctrl+C sends.
func isInterrupt(cause error) bool {
	return cause != nil && cause.Error() == signalCause(os.Interrupt).Error()
}

// signalCause describes sig the way signal.NotifyContext does.
func signalCause(sig os.Signal) error {
	return errors.New(sig.String() + " signal received")
}

// interruptSignals are the signals that interrupt flyctl, as main sets up.
func interruptSignals() []os.Signal {
	if runtime.GOOS == "windows" {
		return []os.Signal{os.Interrupt}
	}

	return []os.Signal{os.Interrupt, syscall.SIGTERM}
}

// sessionInfo records the ID the server gives a command's session.
type sessionInfo struct {
	mu sync.Mutex
	id string
}

func (s *sessionInfo) observe(data []byte) {
	var msg struct {
		Type      string `json:"type"`
		SessionID string `json:"session_id"`
	}

	if json.Unmarshal(data, &msg) != nil || msg.Type != "session_info" || msg.SessionID == "" {
		return
	}

	s.mu.Lock()
	s.id = msg.SessionID
	s.mu.Unlock()
}

func (s *sessionInfo) get() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.id
}

// withTerminalEnv adds the local terminal's environment to env, without
// overriding anything already set there.
func withTerminalEnv(env []string) []string {
	set := make(map[string]bool, len(env))
	for _, pair := range env {
		key, _, _ := strings.Cut(pair, "=")
		set[key] = true
	}

	for _, key := range terminalEnv {
		if value := os.Getenv(key); value != "" && !set[key] {
			env = append(env, key+"="+value)
		}
	}

	return env
}

// savedModes are the terminal's private modes a remote program commonly
// changes and that the local shell may rely on: focus reporting and bracketed
// paste.
const savedModes = "1004;2004"

// saveTerminal records the local terminal's modes before a session, so that
// resetTerminal can put them back as they were rather than just off.
func saveTerminal(w io.Writer) {
	fmt.Fprint(w, "\033[?"+savedModes+"s") // XTSAVE
}

// resetTerminal undoes modes a remote program may have left set, so the local
// shell is usable after the session ends.
func resetTerminal(w io.Writer) {
	fmt.Fprint(w,
		"\033[<u",               // pop the kitty keyboard protocol, which editors push
		"\033[?1004l",           // focus reporting off
		"\033[?2004l",           // bracketed paste off
		"\033[?"+savedModes+"r", // XTRESTORE: back to as they were, where supported
		"\033[0 q",              // default cursor shape
		"\033[0m",               // reset colors and attributes
		"\033[?25h",             // show the cursor
		"\r\n",
	)
}

// detachReader passes terminal input through until it sees the detach
// character, then signals detached and ends the stream.
type detachReader struct {
	r        io.Reader
	detached chan struct{}
	once     sync.Once
}

func (d *detachReader) Read(p []byte) (int, error) {
	n, err := d.r.Read(p)

	for i := 0; i < n; i++ {
		if p[i] == detachChar {
			d.once.Do(func() { close(d.detached) })

			// Deliver what was typed before the detach character.
			return i, io.EOF
		}
	}

	return n, err
}

// forwardPorts returns a handler for the remote command's text messages that
// forwards ports it opens to the same port on localhost, and stops forwarding
// each one when it closes. The returned stop function closes every forward
// still open.
func forwardPorts(ctx context.Context, sprite *sprites.Sprite, enabled bool) (handle func([]byte), stop func()) {
	if !enabled {
		return func([]byte) {}, func() {}
	}

	// A forward is reserved before it is dialed, so that a repeated
	// notification does not dial twice, and a nil forward is one still being
	// dialed.
	type slot struct{ forward *sprites.ProxySession }

	var (
		mu      sync.Mutex
		active  = map[string]*slot{}
		stopped bool
	)

	handle = func(data []byte) {
		var msg sprites.PortNotificationMessage
		if err := json.Unmarshal(data, &msg); err != nil || msg.Port == 0 {
			return
		}

		host := msg.Address
		if host == "" {
			host = "localhost"
		}

		key := fmt.Sprintf("%s:%d", host, msg.Port)

		switch msg.Type {
		case "port_opened":
			mu.Lock()
			if _, exists := active[key]; exists || stopped {
				mu.Unlock()
				return
			}

			reserved := &slot{}
			active[key] = reserved
			mu.Unlock()

			// This runs inside the WebSocket read loop, so dial elsewhere:
			// output must keep flowing while the forward connects.
			go func() {
				// A local port that is already taken is not worth failing
				// the command over; `fly sprites proxy` can map it elsewhere.
				forwards, err := sprite.ProxyPorts(ctx, []sprites.PortMapping{{
					LocalPort:  msg.Port,
					RemotePort: msg.Port,
					RemoteHost: host,
				}})

				mu.Lock()
				defer mu.Unlock()

				// The port closed, or the command ended, while dialing.
				current := active[key] == reserved && !stopped

				if err != nil || len(forwards) == 0 {
					if current {
						delete(active, key)
					}

					return
				}

				if !current {
					for _, forward := range forwards {
						_ = forward.Close()
					}

					return
				}

				reserved.forward = forwards[0]
			}()
		case "port_closed":
			mu.Lock()
			closed := active[key]
			delete(active, key)
			mu.Unlock()

			if closed != nil && closed.forward != nil {
				_ = closed.forward.Close()
			}
		}
	}

	stop = func() {
		mu.Lock()
		defer mu.Unlock()

		stopped = true

		for key, open := range active {
			if open.forward != nil {
				_ = open.forward.Close()
			}

			delete(active, key)
		}
	}

	return handle, stop
}

// isDevNull reports whether r is the null device.
func isDevNull(r any) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}

	info, err := f.Stat()
	if err != nil {
		return false
	}

	null, err := os.Stat(os.DevNull)
	if err != nil {
		return false
	}

	return os.SameFile(info, null)
}
