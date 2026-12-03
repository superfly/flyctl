package webauth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"time"

	"github.com/azazeal/pause"
	"github.com/briandowns/spinner"
	"github.com/skratchdot/open-golang/open"
	"github.com/superfly/fly-go"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/env"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/metrics"
	"github.com/superfly/flyctl/internal/spritestate"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/iostreams"
)

const tokensHelpURL = "https://docs.fly.io/security/tokens"

// loginTimeout is how long a login waits for the browser approval. The
// server keeps a CLI session for the same 15 minutes.
const loginTimeout = 15 * time.Minute

// errCI is returned on CI, where nobody will ever approve a browser login:
// fail at once rather than wait out the timeout.
func errCI(command string) error {
	return fmt.Errorf("fly auth %s cannot run on CI. Set FLY_API_TOKEN to a token instead: %s", command, tokensHelpURL)
}

// errHeadlessNoListener describes a run where no path for the completion
// code is available: no terminal to paste it into, no loopback listener for
// the browser to post it to, and no saved login for --code to finish.
func errHeadlessNoListener(command string) error {
	return fmt.Errorf("fly auth %s needs either an interactive terminal or a free loopback port for the browser to call back on, and has neither. Set FLY_API_TOKEN to a token instead: %s", command, tokensHelpURL)
}

// codeOnlyNotice is for a login with no terminal and no loopback listener,
// as in a sandbox that forbids listening: the approval page shows a code,
// and only `fly auth login --code` can finish the login with it.
func codeOnlyNotice(url string) string {
	return fmt.Sprintf("Open this URL in a browser and approve the login:\n\n    %s\n\n", url) +
		"This terminal is not interactive and can't listen for the browser, so this command can't wait for the approval.\n" +
		fmt.Sprintf("After approving, within %d minutes, finish with: fly auth login --code <code shown after approving>\n", int(loginTimeout.Minutes())) +
		"Don't run `fly auth login` again before then: a new login replaces this one, and this one's code stops working.\n\n"
}

// errLoginNeedsCode ends a run that printed codeOnlyNotice: the login
// is not finished yet, so the command must not look like it succeeded.
var errLoginNeedsCode = errors.New("the login isn't finished: approve it at the URL above, then run `fly auth login --code <code>` with the code the page shows")

// errHeadlessLegacyServer describes a server that predates PKCE: the only
// login flow it offers is unsafe to run without someone watching.
func errHeadlessLegacyServer(command string) error {
	return fmt.Errorf("fly auth %s needs an interactive terminal against this server. Set FLY_API_TOKEN to a token instead: %s", command, tokensHelpURL)
}

// headlessNotice explains, to whoever is reading a non-interactive run, why
// the command might appear to hang: the browser has to be on this machine,
// and an agent has to keep the command alive for longer than its usual
// command timeout.
func headlessNotice(command, url string) string {
	return fmt.Sprintf("Open this URL in a browser and approve the %s:\n\n    %s\n\n", command, url) +
		"This terminal is not interactive, so the code cannot be pasted here.\n" +
		fmt.Sprintf("The %s completes on its own once approved in a browser on this machine, within %d minutes.\n", command, int(loginTimeout.Minutes())) +
		"Keep this command running until then. Agents: run it in the background, since command timeouts are usually shorter.\n" +
		"If the browser is on another machine, or this command was stopped, finish with: fly auth login --code <code shown after approving>\n" +
		"This command exits on its own once that succeeds.\n\n"
}

func SaveToken(ctx context.Context, token string) error {

	if ac, err := agent.DefaultClient(ctx); err == nil {
		_ = ac.Kill(ctx)
	}

	if err := persistAccessToken(ctx, token); err != nil {
		return err
	}

	// Record the login timestamp
	if err := config.SetLastLogin(state.ConfigFile(ctx), time.Now()); err != nil {
		return fmt.Errorf("failed persisting login timestamp: %w", err)
	}

	user, err := flyutil.NewClientFromOptions(ctx, fly.ClientOptions{
		AccessToken: token,
	}).GetCurrentUser(ctx)

	// The sprites default organization survives a login only as the user
	// who chose it; an unknown user loses it.
	var userID string
	if err == nil {
		userID = user.ID
	}

	// The lookup may have failed because ctx ended, and dropping the default
	// must still happen then. It is a quick local file update.
	if dir := state.ConfigDirectory(ctx); spritestate.Used(dir) {
		if keepErr := spritestate.KeepDefaultOrgFor(context.WithoutCancel(ctx), dir, userID); keepErr != nil {
			fmt.Fprintf(iostreams.FromContext(ctx).ErrOut, "Warning: failed to update the saved Sprites organization: %v\n", keepErr)
		}
	}

	if err != nil {
		return fmt.Errorf("failed retrieving current user: %w", err)
	}

	io := iostreams.FromContext(ctx)
	colorize := io.ColorScheme()
	fmt.Fprintf(io.Out, "successfully logged in as %s\n", colorize.Bold(user.Email))

	return nil
}

// openBrowser is a variable so tests can see which URL would be opened.
var openBrowser = open.Run

// remoteSession reports whether this terminal is probably on a different
// machine from the browser that will open: over SSH, or inside a remote
// development environment that forwards "open a URL" to the user's own
// machine. The browser's loopback isn't ours there. It errs towards yes,
// which only costs the redirect, and names what it saw for the debug log.
func remoteSession() (bool, string) {
	for _, key := range remoteSessionEnv {
		if _, ok := os.LookupEnv(key); ok {
			return true, key + " is set"
		}
	}
	// Remote editors (VS Code tunnels, among others) open URLs on the user's
	// machine through a helper named in $BROWSER.
	if os.Getenv("BROWSER") != "" {
		return true, "BROWSER is set"
	}
	// A Linux session with no display opens a browser, if at all, somewhere
	// else: a container, or a forwarded remote session.
	if goos == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return true, "no DISPLAY or WAYLAND_DISPLAY"
	}

	return false, ""
}

// goos is a variable so tests can check the Linux rules anywhere.
var goos = runtime.GOOS

// remoteSessionEnv are variables set in sessions where the browser that
// opens is probably not on this machine. SSH variables can outlive the SSH
// session inside a reattached tmux or screen; that only costs the redirect.
var remoteSessionEnv = []string{
	"SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY",
	"CODESPACES", "REMOTE_CONTAINERS",
	// WSL opens the browser on Windows, whose 127.0.0.1 reaches this
	// listener only while localhost forwarding is on.
	"WSL_DISTRO_NAME", "WSL_INTEROP",
	"GITPOD_WORKSPACE_ID", "CODER", "DEVPOD",
}

func RunWebLogin(ctx context.Context, signup bool) (string, error) {
	args := map[string]any{
		"signup": signup,
		"target": "auth",
	}

	var (
		lockOrg      = os.Getenv("FLY_TOKEN_LOCK_ORG")
		lockApp      = os.Getenv("FLY_TOKEN_LOCK_APP")
		lockInstance = os.Getenv("FLY_TOKEN_LOCK_INSTANCE")
		metadata     map[string]any
	)

	if lockOrg != "" || lockApp != "" || lockInstance != "" {
		metadata = map[string]any{}
		args["metadata"] = metadata
	}
	if lockOrg != "" {
		metadata["lock_organization"] = lockOrg
	}
	if lockApp != "" {
		metadata["lock_app"] = lockApp
	}
	if lockInstance != "" {
		metadata["lock_instance"] = lockInstance
	}

	io := iostreams.FromContext(ctx)
	logger := logger.FromContext(ctx)

	command := "login"
	if signup {
		command = "signup"
	}

	headless := !io.IsStdinTTY()
	if headless && env.IsCI() {
		return "", errCI(command)
	}

	pkce, err := newPKCELogin(args)
	if err != nil {
		return "", err
	}

	// No terminal means no pasting. Without the loopback callback too, only
	// `fly auth login --code` can bring the code back, so a login saves
	// itself for that and stops. Signup ends on pages of its own, so it
	// still needs a terminal or the callback.
	codeOnly := headless && pkce.port == 0 && !signup
	if headless && pkce.port == 0 && signup {
		pkce.close()

		return "", errHeadlessNoListener(command)
	}

	auth, err := fly.StartCLISession(state.Hostname(ctx), args)
	if err != nil {
		pkce.close()

		return "", err
	}

	// The pre-PKCE flow hands the token to whoever polls with the session
	// id, so never run it unattended.
	if headless && !auth.PKCE {
		pkce.close()

		return "", errHeadlessLegacyServer(command)
	}

	// Save the login so `fly auth login --code` can finish it if this
	// process is stopped or the browser can't reach the callback.
	pendingPath := pendingLoginPath(ctx)
	expiresAt := time.Now().Add(loginTimeout)
	var watch *pendingWatch
	if auth.PKCE {
		pending := pendingLogin{ID: auth.ID, Verifier: pkce.verifier, ExpiresAt: expiresAt}
		if err := savePendingLogin(pendingPath, pending); err != nil {
			if codeOnly {
				pkce.close()

				return "", fmt.Errorf("can't save this login for `fly auth login --code` (%v), and %w", err, errHeadlessNoListener(command))
			}
			fmt.Fprintf(io.ErrOut, "Could not save this login (%v), so `fly auth login --code` won't be able to finish it.\n", err)
		} else {
			configFile := state.ConfigFile(ctx)
			token, _ := config.ReadAccessToken(configFile)
			watch = &pendingWatch{path: pendingPath, configFile: configFile, id: auth.ID, token: token}
		}
	}

	// The URL flyctl opens itself asks the server to hand the code over by
	// redirecting the browser to the loopback callback. The URL it prints
	// doesn't: a link someone copies may be opened on another machine, where
	// that redirect would dead-end.
	openURL := auth.URL
	if auth.PKCE && pkce.port != 0 && !headless {
		if remote, why := remoteSession(); remote {
			logger.Debugf("not asking for the login redirect: %s", why)
		} else if marked := pkce.redirectURL(auth.URL, auth.ID); marked != "" {
			openURL = marked
		}
	}

	if codeOnly {
		pkce.close()
		// The instructions come first, in case opening a browser blocks.
		fmt.Fprint(io.ErrOut, codeOnlyNotice(auth.URL))
		_ = openBrowser(openURL)

		return "", errLoginNeedsCode
	}

	colorize := io.ColorScheme()
	openErr := openBrowser(openURL)
	switch {
	case headless:
		// Whether or not a browser opened, the reader may have to pass the
		// URL on to someone, so the notice gives it a line of its own.
		fmt.Fprint(io.ErrOut, headlessNotice(command, auth.URL))
	case openErr != nil:
		fmt.Fprintf(io.ErrOut,
			"failed opening browser. Copy the url (%s) into a browser and continue\n\n",
			colorize.Bold(auth.URL),
		)
	default:
		fmt.Fprintf(io.Out, "Opening %s ...\n\n", colorize.Bold(auth.URL))
	}

	var token string
	if auth.PKCE {
		token, err = waitForPKCEToken(ctx, io, logger, auth.ID, pkce, !headless, watch)
		// Finished, or past its 15 minutes: nothing is left for --code to do.
		// A login stopped earlier, by Ctrl-C or a caller's own deadline, keeps
		// its file, which is what --code resumes.
		if err == nil || time.Now().After(expiresAt) {
			removePendingLogin(pendingPath, auth.ID)
		}
	} else {
		// Server predates the PKCE flow
		pkce.close()
		token, err = waitForCLISession(ctx, logger, io.ErrOut, auth.ID)
		if err == nil && token != "" {
			metrics.SetLoginMethod(metrics.LoginMethodPoll)
		}
	}

	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "", errors.New("Login expired, please try again")
	case err != nil:
		return "", err
	case token == "":
		return "", errors.New("failed to log in, please try again")
	}

	return token, nil
}

// TODO: this does NOT break on interrupts
func waitForCLISession(parent context.Context, logger *logger.Logger, w io.Writer, id string) (token string, err error) {
	ctx, cancel := context.WithTimeoutCause(parent, loginTimeout, fmt.Errorf("waiting for CLI login: %w", context.DeadlineExceeded))
	defer cancel()

	s := spinner.New(spinner.CharSets[11], 100*time.Millisecond)
	s.Writer = w
	s.Prefix = "Waiting for session..."
	s.Start()

	for ctx.Err() == nil {
		if token, err = fly.GetAccessTokenForCLISession(ctx, id); err != nil {
			logger.Debugf("failed retrieving token: %v", err)

			pause.For(ctx, time.Second)

			continue
		}

		logger.Debug("retrieved access token.")

		s.FinalMSG = "Waiting for session... Done\n"
		s.Stop()

		break
	}

	return
}

// persistAccessToken replaces the saved login with token, clearing what
// belonged to the previous login.
func persistAccessToken(ctx context.Context, token string) (err error) {
	path := state.ConfigFile(ctx)

	// Sprites state is secondary to the login itself: trouble with it is a
	// warning, never a reason to throw away a login the user just approved.
	warn := func(msg string) {
		fmt.Fprintf(iostreams.FromContext(ctx).ErrOut, "Warning: %s\n", msg)
	}

	// Sprites API tokens saved by an earlier login belong to that login, which
	// may have been a different user. That login, still saved, can revoke them.
	// Someone who never used the sprites commands has none, and nothing here
	// runs.
	if dir := state.ConfigDirectory(ctx); spritestate.Used(dir) {
		if unlock, lockErr := spritestate.LockMintForLogin(ctx, dir); lockErr != nil {
			warn(fmt.Sprintf("Going ahead without waiting: %v", lockErr))
		} else {
			defer unlock()
		}

		for _, msg := range spritestate.RevokeForLoginChange(ctx, dir, path, true) {
			warn(msg)
		}
	}

	// Only now forget the previous login: revoking needed it.
	config.Clear(path)

	if err = config.SetAccessToken(path, token); err != nil {
		err = fmt.Errorf("failed persisting %s in %s: %w\n",
			config.AccessTokenFileKey, path, err)
	}

	return
}
