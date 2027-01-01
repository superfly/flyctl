// Package command implements helpers useful for when building cobra commands.
package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/skratchdot/open-golang/open"
	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/command/auth/webauth"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/macaroon"

	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/cache"
	"github.com/superfly/flyctl/internal/cmdutil/preparers"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/env"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/internal/incidents"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/metrics"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/internal/task"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/update"
	"github.com/superfly/flyctl/internal/version"
	"github.com/superfly/macaroon/flyio"
)

type Runner func(context.Context) error

const (
	// TokenTimeout defines how long a login session is valid before requiring re-authentication
	TokenTimeout = 30 * 24 * time.Hour // 30 days

	automaticUpgradeLookupTimeout = 5 * time.Second

	spritesCreateWorkflow  = "cmd.sprites.create"
	spritesDestroyWorkflow = "cmd.sprites.destroy"
)

func New(usage, short, long string, fn Runner, p ...preparers.Preparer) *cobra.Command {
	return &cobra.Command{
		Use:   usage,
		Short: short,
		Long:  long,
		RunE:  newRunE(fn, p...),
	}
}

// Preparers are split between here and the preparers package because
// tab-completion needs to run *some* of them, and importing this package from there
// would create a circular dependency. Likewise, if *all* the preparers were in the preparers module,
// that would also create a circular dependency.
// I don't like this, but it's shippable until someone else fixes it
var commonPreparers = []preparers.Preparer{
	preparers.ApplyAliases,
	determineWorkingDir,
	preparers.DetermineConfigDir,
	ensureConfigDirExists,
	ensureConfigDirPerms,
	loadCache,
	preparers.LoadConfig,
	startQueryingForNewRelease,
	promptAndAutoUpdate,
	startMetrics,
	notifyStatuspageIncidents,
}

var authPreparers = []preparers.Preparer{
	preparers.InitClient,
	killOldAgent,
	notifyHostIssues,
}

func sendOsMetric(ctx context.Context, state string) {
	// Send /runs/[os_name]/[state]
	osName := ""
	switch runtime.GOOS {
	case "darwin":
		osName = "macos"
	case "linux":
		osName = "linux"
	case "windows":
		osName = "windows"
	default:
		osName = "other"
	}
	metrics.SendNoData(ctx, fmt.Sprintf("runs/%s/%s", osName, state))
}

func newRunE(fn Runner, preparers ...preparers.Preparer) func(*cobra.Command, []string) error {
	if fn == nil {
		return nil
	}

	return func(cmd *cobra.Command, _ []string) error {
		ctx, inheritedTrace := tracing.ExtractProcessContext(cmd.Context())
		ctx = NewContext(ctx, cmd)
		ctx = flag.NewContext(ctx, cmd.Flags())

		ctx, err := prepare(ctx, commonPreparers...)
		if err != nil {
			return err
		}

		// Config supplies the export credential. Start these workflows before session preparation.
		if workflow := workflowCommand(cmd); workflow == spritesCreateWorkflow || workflow == spritesDestroyWorkflow || workflow == "cmd.orgs.list" {
			if workflow == "cmd.orgs.list" {
				// Let the workflow flush its last HTTP span before the harness stops flyctl.
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 15*time.Second)
				defer cancel()
			}
			if inheritedTrace {
				ctx = tracing.WithDeployTrace(ctx)
			}

			return tracing.RunWorkflow(ctx, workflow, "", func(ctx context.Context) error {
				return runPreparedCommand(ctx, fn, preparers)
			})
		}

		return runPreparedCommand(ctx, func(ctx context.Context) error {
			workflow := workflowCommand(cmd)
			if inheritedTrace {
				ctx = tracing.WithDeployTrace(ctx)
				// These commands (and the subprocess runner) own their trace provider.
				commandPath := strings.TrimPrefix(cmd.CommandPath(), cmd.Root().Name()+" ")
				switch commandPath {
				case "deploy", "launch", "trace run":
				default:
					if workflow == "" {
						workflow = "cmd." + strings.ReplaceAll(commandPath, " ", ".")
					}
				}
			}

			if workflow != "" {
				return tracing.RunWorkflow(ctx, workflow, appconfig.NameFromContext(ctx), fn)
			}

			return fn(ctx)
		}, preparers)
	}
}

func runPreparedCommand(ctx context.Context, run Runner, preparers []preparers.Preparer) (err error) {
	if ctx, err = prepare(ctx, authPreparers...); err != nil {
		return
	}
	if ctx, err = prepare(ctx, preparers...); err != nil {
		return
	}

	task.FromContext(ctx).Start(ctx)
	sendOsMetric(ctx, "started")
	task.FromContext(ctx).RunFinalizer(func(ctx context.Context) {
		if !metrics.IsFlushMetricsDisabled(ctx) {
			if err := metrics.FlushMetrics(ctx); err != nil {
				fmt.Fprintln(iostreams.FromContext(ctx).ErrOut, "Error spawning metrics process: ", err)
			}
		}
	})

	if err = run(ctx); err == nil {
		finalize(ctx)
		sendOsMetric(ctx, "successful")
	} else {
		err = flapsutil.WithAppAuthorizationHint(ctx, err, appconfig.NameFromContext(ctx), appconfig.NameSourceFromContext(ctx))
	}

	return err
}

func prepare(parent context.Context, preparers ...preparers.Preparer) (ctx context.Context, err error) {
	ctx = parent

	for _, p := range preparers {
		if ctx, err = p(ctx); err != nil {
			break
		}
	}

	return
}

func finalize(ctx context.Context) {
	// todo[md] move this to a background task
	// flush the cache to disk if required
	if c := cache.FromContext(ctx); c.Dirty() {
		path := filepath.Join(state.ConfigDirectory(ctx), cache.FileName)

		if err := c.Save(path); err != nil {
			logger.FromContext(ctx).
				Warnf("failed saving cache to %s: %v", path, err)
		}
	}
}

func determineWorkingDir(ctx context.Context) (context.Context, error) {
	wd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("failed determining working directory: %w", err)
	}

	logger.FromContext(ctx).
		Debugf("determined working directory: %q", wd)

	return state.WithWorkingDirectory(ctx, wd), nil
}

func ensureConfigDirExists(ctx context.Context) (context.Context, error) {
	dir := state.ConfigDirectory(ctx)

	switch fi, err := os.Stat(dir); {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("failed creating config directory: %w", err)
		}
	case err != nil:
		return nil, fmt.Errorf("failed stat-ing config directory: %w", err)
	case !fi.IsDir():
		return nil, fmt.Errorf("the path to the config directory (%s) is occupied by not a directory", dir)
	}

	logger.FromContext(ctx).
		Debug("ensured config directory exists.")

	return ctx, nil
}

func ensureConfigDirPerms(parent context.Context) (ctx context.Context, err error) {
	defer func() {
		if err != nil {
			ctx = nil
			err = fmt.Errorf("failed ensuring config directory perms: %w", err)

			return
		}

		logger.FromContext(ctx).
			Debug("ensured config directory perms.")
	}()

	ctx = parent
	dir := state.ConfigDirectory(parent)

	var f *os.File
	if f, err = os.CreateTemp(dir, "perms.*"); err != nil {
		return
	}
	defer func() {
		if e := os.Remove(f.Name()); err == nil {
			err = e
		}
	}()

	err = f.Close()

	return
}

func loadCache(ctx context.Context) (context.Context, error) {
	logger := logger.FromContext(ctx)

	path := filepath.Join(state.ConfigDirectory(ctx), cache.FileName)

	c, err := cache.Load(path)
	if err != nil {
		c = cache.New()

		if !errors.Is(err, fs.ErrNotExist) {
			logger.Warnf("failed loading cache file from %s: %v", path, err)
		}
	}

	logger.Debug("cache loaded.")

	return cache.NewContext(ctx, c), nil
}

func startQueryingForNewRelease(ctx context.Context) (context.Context, error) {
	logger := logger.FromContext(ctx)

	cache := cache.FromContext(ctx)
	if !update.Check() || time.Since(cache.LastCheckedAt()) < time.Hour {
		logger.Debug("skipped querying for new release")

		return ctx, nil
	}

	channel := cache.Channel()

	queryRelease := func(parent context.Context) {
		logger.Debug("started querying for new release")

		ctx, cancel := context.WithTimeoutCause(parent, time.Second, fmt.Errorf("checking for a new flyctl release: %w", context.DeadlineExceeded))
		defer cancel()

		switch r, err := update.LatestRelease(ctx, channel); {
		case err == nil:
			if r == nil {
				break
			}

			// The API won't return yanked versions, but we don't have a good way
			// to yank homebrew releases. If we're under homebrew, we'll validate through the API
			if update.IsUnderHomebrew() {
				if relErr := update.ValidateRelease(ctx, r.Version); relErr != nil {
					logger.Debugf("latest release %s is invalid: %v", r.Version, relErr)

					break
				}
			}

			cache.SetLatestRelease(channel, r)

			// Check if the current version has been yanked.
			if cache.IsCurrentVersionInvalid() == "" {
				currentRelErr := update.ValidateRelease(ctx, buildinfo.Version().String())
				if currentRelErr != nil {
					var invalidRelErr *update.InvalidReleaseError
					if errors.As(currentRelErr, &invalidRelErr) {
						cache.SetCurrentVersionInvalid(invalidRelErr)
					}
				}
			}

			logger.Debugf("querying for release resulted to %v", r.Version)
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			break
		default:
			logger.Warnf("failed querying for new release: %v", err)
		}
	}

	// If it's been more than a week since we've checked for a new release,
	// check synchronously. Otherwise, check asynchronously.
	if time.Since(cache.LastCheckedAt()) > (24 * time.Hour * 7) {
		queryRelease(ctx)
	} else {
		task.FromContext(ctx).Run(queryRelease)
	}

	return ctx, nil
}

// shouldIgnore allows a preparer to disable itself for specific commands
// E.g. `shouldIgnore([][]string{{"version", "upgrade"}, {"machine", "status"}})`
// would return true for "fly version upgrade" and "fly machine status"
func shouldIgnore(ctx context.Context, cmds [][]string) bool {
	cmd := FromContext(ctx)

	for _, ignoredCmd := range cmds {
		match := true
		currentCmd := cmd
		// The shape of the ignoredCmd slice is something like ["version", "upgrade"],
		// but we're walking up the tree from the end, so we have to iterate that in reverse
		for i := len(ignoredCmd) - 1; i >= 0; i-- {
			if !currentCmd.HasParent() || currentCmd.Use != ignoredCmd[i] {
				match = false

				break
			}
			currentCmd = currentCmd.Parent()
		}
		// Ensure that we have the root node, so that a filter on ["y"] wouldn't be tripped by "fly x y"
		if match {
			if !currentCmd.HasParent() {
				return true
			}
		}
	}

	return false
}

func promptAndAutoUpdate(ctx context.Context) (context.Context, error) {
	cfg := config.FromContext(ctx)
	if shouldIgnore(ctx, [][]string{
		{"version"},
		{"version", "upgrade"},
		{"settings", "autoupdate"},
	}) {
		return ctx, nil
	}

	logger.FromContext(ctx).Debug("checking for updates...")

	if !update.Check() {
		return ctx, nil
	}

	var (
		current   = buildinfo.Version()
		cache     = cache.FromContext(ctx)
		logger    = logger.FromContext(ctx)
		io        = iostreams.FromContext(ctx)
		colorize  = io.ColorScheme()
		latestRel = cache.LatestRelease()
		silent    = cfg.JSONOutput
	)

	if latestRel == nil {
		return ctx, nil
	}

	versionInvalidMsg := cache.IsCurrentVersionInvalid()
	if versionInvalidMsg != "" && !silent {
		fmt.Fprintf(io.ErrOut, "The current version of flyctl is invalid: %s\n", versionInvalidMsg)
	}

	latest, err := version.Parse(latestRel.Version)
	if err != nil {
		logger.Warnf("error parsing version number '%s': %s", latestRel.Version, err)

		return ctx, err
	}

	if !latest.Newer(current) {
		if versionInvalidMsg != "" && !silent {
			// Continuing from versionInvalidMsg above
			fmt.Fprintln(io.ErrOut, "but there is not a newer version available. Proceed with caution!")
		}

		return ctx, nil
	}

	promptForUpdate := false

	// The env.IsCI check is technically redundant (it should be done in update.Check), but
	// it's nice to be extra cautious.
	if cfg.AutoUpdate && !env.IsCI() && update.CanUpdateThisInstallation() {
		if versionInvalidMsg != "" || current.SignificantlyBehind(latest) {
			latestRel, err = releaseForAutomaticUpgrade(ctx, cache, versionInvalidMsg != "", update.LatestRelease)
			if err != nil {
				return nil, fmt.Errorf("failed to refresh the release before updating: %w", err)
			}
			if latestRel == nil {
				if !silent {
					fmt.Fprintln(io.ErrOut, "Unable to check for a fresh flyctl release; continuing without updating.")
				}

				return ctx, nil
			}
			// A release may have been withdrawn since the cache was populated.
			latest, err = version.Parse(latestRel.Version)
			if err != nil {
				return nil, fmt.Errorf("invalid refreshed flyctl version: %w", err)
			}
			if !latest.Newer(current) || (versionInvalidMsg == "" && !current.SignificantlyBehind(latest)) {
				if versionInvalidMsg != "" {
					return nil, errors.New("the installed flyctl version is invalid and no newer release is available")
				}
				cache.SetLatestRelease(cache.Channel(), latestRel)

				return ctx, nil
			}
			if !silent {
				fmt.Fprintln(io.ErrOut, colorize.Green(fmt.Sprintf("Automatically updating %s -> %s.", current, latestRel.Version)))
			}

			err := update.UpgradeInPlace(ctx, io, latestRel, silent)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if errors.Is(err, update.ErrReleaseUnavailable) && cache.IsCurrentVersionInvalid() == "" {
					if !silent {
						fmt.Fprintln(io.ErrOut, "GitHub is unavailable, continuing without updating flyctl.")
					}

					return ctx, nil
				}

				return nil, fmt.Errorf("failed to update, and the current version is severely out of date: %w", err)
			}
			// Does not return on success
			err = update.Relaunch(ctx, silent)

			return nil, fmt.Errorf("failed to relaunch after updating: %w", err)
		} else if runtime.GOOS != "windows" {
			// Background auto-update has terrible UX on windows,
			// with flickery powershell progress bars and UAC prompts.
			// For Windows, we just prompt for updates, and only auto-update when severely outdated (the before-command update)
			if err := update.BackgroundUpdate(); err != nil {
				fmt.Fprintf(io.ErrOut, "failed to autoupdate: %s\n", err)
			} else {
				promptForUpdate = false
			}
		}
	}
	if !silent {
		if !cfg.AutoUpdate && versionInvalidMsg != "" {
			// Continuing from versionInvalidMsg above
			fmt.Fprintln(io.ErrOut, "Proceed with caution!")
		}
		if promptForUpdate {
			fmt.Fprintln(io.ErrOut, colorize.Yellow(fmt.Sprintf("Update available %s -> %s.", current, latestRel.Version)))
			fmt.Fprintln(io.ErrOut, colorize.Yellow(fmt.Sprintf("Run \"%s\" to upgrade.", colorize.Bold(buildinfo.Name()+" version upgrade"))))
		}
	}

	return ctx, nil
}

func releaseForAutomaticUpgrade(ctx context.Context, c cache.Cache, updateRequired bool, lookup func(context.Context, string) (*update.Release, error)) (*update.Release, error) {
	lookupCtx, cancel := context.WithTimeout(ctx, automaticUpgradeLookupTimeout)
	defer cancel()

	release, err := lookup(lookupCtx, c.Channel())
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		if updateRequired {
			return nil, err
		}

		return nil, nil
	}
	if release == nil {
		if updateRequired {
			return nil, errors.New("Fly returned no release")
		}

		return nil, nil
	}

	return release, nil
}

func killOldAgent(ctx context.Context) (context.Context, error) {
	path := filepath.Join(state.ConfigDirectory(ctx), "agent.pid")

	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return ctx, nil // no old agent running or can't access that file
	} else if err != nil {
		return nil, fmt.Errorf("failed reading old agent's PID file: %w", err)
	}

	pid, err := strconv.Atoi(string(data))
	if err != nil {
		return nil, fmt.Errorf("failed determining old agent's PID: %w", err)
	}

	logger := logger.FromContext(ctx)
	unlink := func() (err error) {
		if err = os.Remove(path); err != nil {
			err = fmt.Errorf("failed removing old agent's PID file: %w", err)

			return
		}

		logger.Debug("removed old agent's PID file.")

		return
	}

	p, err := os.FindProcess(pid)
	if err != nil {
		return nil, fmt.Errorf("failed retrieving old agent's process: %w", err)
	} else if p == nil {
		return ctx, unlink()
	}

	if err := p.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return nil, fmt.Errorf("failed killing old agent process: %w", err)
	}

	logger.Debugf("killed old agent (PID: %d)", pid)

	if err := unlink(); err != nil {
		return nil, err
	}

	time.Sleep(time.Second) // we've killed and removed the pid file

	return ctx, nil
}

func startMetrics(ctx context.Context) (context.Context, error) {
	metrics.RecordCommandContext(ctx)
	recordTokenScopedIDs(ctx)

	task.FromContext(ctx).RunFinalizer(func(ctx context.Context) {
		metrics.FlushPending()
	})

	return ctx, nil
}

// recordTokenScopedIDs attributes this command to an org, and where possible an
// app, using only what our tokens are already scoped to. Doing it from the
// tokens rather than by looking the app up keeps this free, and covers the many
// commands that only ever deal in an app name. Tokens spanning several orgs
// report nothing instead of guessing, so these are frequently empty.
func recordTokenScopedIDs(ctx context.Context) {
	orgID, appID := config.ScopedIDs(config.Tokens(ctx))

	var orgStr, appStr string
	if orgID != 0 {
		orgStr = strconv.FormatUint(orgID, 10)
	}

	if appID != 0 {
		appStr = strconv.FormatUint(appID, 10)
	}

	metrics.SetAppOrgIDs(appStr, orgStr)
}

func notifyStatuspageIncidents(ctx context.Context) (context.Context, error) {
	if shouldIgnore(ctx, [][]string{
		{"incidents", "list"},
	}) {
		return ctx, nil
	}

	if !incidents.Check() {
		return ctx, nil
	}

	incidents.QueryStatuspageIncidents(ctx)

	return ctx, nil
}

func notifyHostIssues(ctx context.Context) (context.Context, error) {
	if shouldIgnore(ctx, [][]string{
		{"incidents", "hosts", "list"},
	}) {
		return ctx, nil
	}

	if !incidents.Check() {
		return ctx, nil
	}

	appCtx, err := LoadAppNameIfPresent(ctx)
	if err == nil {
		incidents.QueryHostIssues(appCtx)
	}

	return ctx, nil
}

func ExcludeFromMetrics(ctx context.Context) (context.Context, error) {
	metrics.Enabled = false

	return ctx, nil
}

// RequireSession is a Preparer which makes sure a session exists.
func RequireSession(ctx context.Context) (context.Context, error) {
	return requireSession(ctx, false)
}

// RequireFlapsSession checks the credentials the Machines client will actually send.
func RequireFlapsSession(ctx context.Context) (context.Context, error) {
	return requireSession(ctx, true)
}

func requireSession(ctx context.Context, requireFlapsTokens bool) (context.Context, error) {
	ctx, err := ensureLogin(ctx)
	if err != nil {
		return nil, err
	}
	if err := monitorSessionTokens(ctx, requireFlapsTokens); err != nil {
		return nil, err
	}

	return ctx, nil
}

func ensureLogin(ctx context.Context) (context.Context, error) {
	client := flyutil.ClientFromContext(ctx)
	cfg := config.FromContext(ctx)

	// Check if user is authenticated
	if !client.Authenticated() {
		return handleReLogin(ctx, "not_authenticated")
	}

	if !hasExternallySuppliedToken(ctx) {
		// Check if the token has expired due to age
		// If LastLogin is zero, it means the user has an old config without the timestamp
		if cfg.LastLogin.IsZero() {
			logger.FromContext(ctx).Debug("no login timestamp found, prompting for re-login")

			return handleReLogin(ctx, "no_timestamp")
		}

		// Check if the token has expired based on the timeout
		if time.Since(cfg.LastLogin) > TokenTimeout {
			logger.FromContext(ctx).Debugf("token expired (%v since login, timeout is %v)", time.Since(cfg.LastLogin), TokenTimeout)

			return handleReLogin(ctx, "expired")
		}
	}

	return ctx, nil
}

// hasExternallySuppliedToken reports whether the user supplied an auth token
// via the FLY_ACCESS_TOKEN / FLY_API_TOKEN env vars or the --access-token
// flag. These are non-interactive auth paths (CI/CD use cases) and must
// bypass the interactive session-age re-login prompt — otherwise CI runs
// without a LastLogin timestamp fail with ErrNoAuthToken even when the
// caller explicitly provided a valid token.
func hasExternallySuppliedToken(ctx context.Context) bool {
	if env.First(config.AccessTokenEnvKey, config.APITokenEnvKey) != "" {
		return true
	}
	if config.AccessTokenFromFile(ctx) {
		return true
	}

	return flag.GetString(ctx, flagnames.AccessToken) != ""
}

// handleReLogin prompts the user to log in and handles the re-login flow
// reason can be: "not_authenticated", "no_timestamp", or "expired"
func handleReLogin(ctx context.Context, reason string) (context.Context, error) {
	io := iostreams.FromContext(ctx)

	// Ensure we have a session, and that the user hasn't set any flags that would lead them to expect consistent output or a lack of prompts
	if io.IsInteractive() &&
		!env.IsCI() &&
		!flag.GetBool(ctx, "now") &&
		!flag.GetBool(ctx, "json") &&
		!flag.GetBool(ctx, "quiet") &&
		!flag.GetBool(ctx, "yes") {

		// Display styled message based on reason
		colorize := io.ColorScheme()

		if reason == "no_timestamp" || reason == "expired" {
			// User has been away - show welcome back message
			fmt.Fprintf(io.Out, "%s\n", colorize.Purple("Welcome back!"))
			fmt.Fprintf(io.Out, "Your session has expired, please log in to continue using flyctl.\n\n")
		}

		// Ask before we start opening things
		var promptMessage string
		if reason == "not_authenticated" {
			promptMessage = "You must be logged in to do this. Would you like to sign in?"
		} else {
			promptMessage = "Would you like to sign in?"
		}

		confirmed, err := prompt.ConfirmYes(ctx, promptMessage)
		if err != nil {
			return nil, err
		}
		if !confirmed {
			return nil, reloginError(reason)
		}

		loginCtx, closeSession := fly.WithCLISessionClient(ctx)
		token, err := webauth.RunWebLogin(loginCtx, false)
		if err == nil {
			err = webauth.SaveToken(loginCtx, token)
		}
		closeSession()
		if err != nil {
			return nil, err
		}

		// Reload the config
		logger.FromContext(ctx).Debug("reloading config after login")
		if ctx, err = prepare(ctx, preparers.LoadConfig); err != nil {
			return nil, err
		}

		// first reset the clients
		ctx = flyutil.NewContextWithClient(ctx, nil)
		ctx = uiexutil.NewContextWithClient(ctx, nil)
		ctx = flapsutil.NewContextWithClient(ctx, nil)

		// Re-run the auth preparers to update the client with the new token
		logger.FromContext(ctx).Debug("re-running auth preparers after login")
		if ctx, err = prepare(ctx, authPreparers...); err != nil {
			return nil, err
		}

		return ctx, nil
	} else {
		return nil, reloginError(reason)
	}
}

// errSessionExpired stands in for fly.ErrNoAuthToken when a token is saved
// but its login is too old, or predates login timestamps: "no access token
// available" would be wrong, and logging in again fixes it.
var errSessionExpired = errors.New("your flyctl session has expired. Run `fly auth login` to log in again")

// noTokenSuggestion follows fly.ErrNoAuthToken, whose message already names
// `flyctl auth login`. Someone without an account, or an agent setting one
// up, needs signup instead, and a headless run needs a token in the env.
const noTokenSuggestion = "New to Fly.io? Run `fly auth signup` to create an account.\n" +
	"For CI or other non-interactive runs, set FLY_API_TOKEN to a token created on a logged-in machine with `fly tokens create deploy` (one app) or `fly tokens create org`."

// reloginError is the error for a command that needs a login and won't get
// one interactively.
func reloginError(reason string) error {
	if reason == "not_authenticated" {
		return flyerr.WithSuggestion(fly.ErrNoAuthToken, noTokenSuggestion)
	}

	return errSessionExpired
}

const ssoTokensHelpURL = "https://docs.fly.io/security/tokens"

// monitorSessionTokens starts token monitoring and fails the command when an
// SSO sign-in was requested but not completed, rather than letting it go on
// to an unauthorized API call.
func monitorSessionTokens(ctx context.Context, requireFlapsTokens bool) error {
	var (
		mu    sync.Mutex
		shown string
	)

	t := config.Tokens(ctx)
	_, dischargeErr := config.MonitorTokens(ctx, t, func(ctx context.Context, url string) error {
		mu.Lock()
		shown = url
		mu.Unlock()

		return tryOpenUserURL(ctx, url)
	})

	mu.Lock()
	url := shown
	mu.Unlock()

	ssoErr := incompleteSSO(ctx, url, func() (bool, error) {
		return flyio.DischargeClient().NeedsDischarge(t.All())
	})
	if requireFlapsTokens && dischargeErr != nil && allMissingDischarges(t.Flaps()) {
		return errors.Join(ssoErr, fmt.Errorf("failed to refresh third-party discharge tokens: %w", dischargeErr))
	}

	return ssoErr
}

// allMissingDischarges reports whether every permission macaroon in the Machines
// credential needs at least one more discharge.
func allMissingDischarges(header string) bool {
	raw, err := macaroon.Parse(header)
	if err != nil {
		return false
	}
	perms, _, _, discharges, err := macaroon.FindPermissionAndDischargeTokens(raw, flyio.LocationPermission)
	if err != nil || len(perms) == 0 {
		return false
	}
	for _, perm := range perms {
		if len(perm.AllThirdPartyTickets(discharges...)) == 0 {
			return false
		}
	}

	return true
}

// incompleteSSO returns an error when url was shown for an SSO sign-in and the
// tokens still need a discharge.
func incompleteSSO(ctx context.Context, url string, needsDischarge func() (bool, error)) error {
	if url == "" {
		return nil
	}

	needs, err := needsDischarge()
	if err != nil {
		logger.FromContext(ctx).Debugf("failed checking for undischarged tokens: %s", err)

		return nil
	}
	if !needs {
		return nil
	}

	return fmt.Errorf("SSO sign-in was not completed. Open %s in a browser and run this command again, or set FLY_API_TOKEN to a token instead: %s", url, ssoTokensHelpURL)
}

// tryOpenUserURL is the UserURLCallback for SSO discharges. Returning nil keeps
// the discharge client polling for the sign-in; returning an error stops it.
func tryOpenUserURL(ctx context.Context, url string) error {
	io := iostreams.FromContext(ctx)

	if env.IsCI() {
		fmt.Fprintf(io.ErrOut, "This organization requires SSO, which needs a sign-in in a browser at:\n\n    %s\n\n", url)

		return fmt.Errorf("SSO sign-in cannot complete on CI. Set FLY_API_TOKEN to a token instead: %s", ssoTokensHelpURL)
	}

	// The URL gets a line of its own so the reader can pass it on to someone.
	fmt.Fprintf(io.ErrOut, "This organization requires SSO. Open this URL in a browser and sign in:\n\n    %s\n\n", url)
	fmt.Fprintf(io.ErrOut,
		"Finishing in a browser on any machine completes this command, within %d minutes.\n"+
			"Keep this command running until then. Agents: run it in the background, since command timeouts are usually shorter.\n\n",
		int(config.InteractiveDischargeTimeout.Minutes()),
	)

	if io.IsInteractive() {
		if err := open.Run(url); err != nil {
			fmt.Fprintf(io.ErrOut, "failed opening browser. Copy the url above into a browser and continue\n")
		}
	}

	return nil
}

// LoadAppConfigIfPresent is a Preparer which loads the application's
// configuration file from the path the user has selected via command line args
// or the current working directory.
func LoadAppConfigIfPresent(ctx context.Context) (context.Context, error) {
	// Shortcut to avoid unmarshaling and querying Web when
	// LoadAppConfigIfPresent is chained with RequireAppName
	if cfg := appconfig.ConfigFromContext(ctx); cfg != nil {
		metrics.IsUsingGPU = cfg.IsUsingGPU()

		return ctx, nil
	}

	logger := logger.FromContext(ctx)
	configPaths := appConfigFilePaths(ctx)
	for _, path := range configPaths {
		switch cfg, err := appconfig.LoadConfig(path); {
		case err == nil:
			logger.Debugf("app config loaded from %s", path)
			cfg.SetWorkingDirectory(state.MaybeWorkingDirectory(ctx))
			if err := cfg.SetMachinesPlatform(); err != nil {
				logger.Warnf("WARNING the config file at '%s' is not valid: %s", path, err)
				var typeErr *json.UnmarshalTypeError
				if strings.HasSuffix(path, ".json") && flag.FromContext(ctx).Lookup("machine-config") != nil &&
					errors.As(err, &typeErr) && typeErr.Field == "restart" && typeErr.Value == "object" {
					logger.Warn("--config expects app configuration; use --machine-config for Machine JSON.")
				}
			}
			metrics.IsUsingGPU = cfg.IsUsingGPU()

			return appconfig.WithConfig(ctx, cfg), nil // we loaded a configuration file
		case errors.Is(err, fs.ErrNotExist):
			logger.Debugf("no app config found at %s; skipped.", path)

			continue
		default:
			return nil, fmt.Errorf("failed loading app config from %s: %w", path, err)
		}
	}

	// If the user explicitly specified a config file path and we couldn't find it, return an error
	if configPath := flag.GetAppConfigFilePath(ctx); configPath != "" {
		return nil, fmt.Errorf("config file not found at specified path: %s (also tried: %s)", configPath, filepath.Join(configPath, appconfig.DefaultConfigFileName))
	}

	return ctx, nil
}

// appConfigFilePaths returns the possible paths at which we may find a fly.toml
// in order of preference. it takes into consideration whether the user has
// specified a command-line path to a config file.
func appConfigFilePaths(ctx context.Context) (paths []string) {
	if p := flag.GetAppConfigFilePath(ctx); p != "" {
		paths = append(paths, p, filepath.Join(p, appconfig.DefaultConfigFileName))

		return
	}

	wd := state.WorkingDirectory(ctx)
	paths = append(paths,
		filepath.Join(wd, appconfig.DefaultConfigFileName),
		filepath.Join(wd, strings.Replace(appconfig.DefaultConfigFileName, ".toml", ".json", 1)),
		filepath.Join(wd, strings.Replace(appconfig.DefaultConfigFileName, ".toml", ".yaml", 1)),
	)

	return
}

var ErrRequireAppName = fmt.Errorf("the config for your app is missing an app name, add an app field to the fly.toml file or specify with the -a flag")

// RequireAppName is a Preparer which makes sure the user has selected an
// application name via command line arguments, the environment or an application
// config file (fly.toml). It embeds LoadAppConfigIfPresent.
func RequireAppName(ctx context.Context) (context.Context, error) {
	return requireAppName(ctx, flag.GetApp(ctx))
}

// RequireAppNameForConfigSave allows --config to name a new output file.
// Existing paths, including directories and symlinks, still go through the loader.
func RequireAppNameForConfigSave(ctx context.Context) (context.Context, error) {
	path := flag.GetAppConfigFilePath(ctx)
	if _, file := filepath.Split(path); file != "" && file != "." && file != ".." {
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			return selectAppName(ctx, flag.GetApp(ctx))
		}
	}

	return RequireAppName(ctx)
}

// RequireAppNameNoFlag is a Preparer which makes sure the user has selected an
// application name via the environment or an application
// config file (fly.toml). It embeds LoadAppConfigIfPresent.
//
// Identical to RequireAppName but does not check for the --app flag.
func RequireAppNameNoFlag(ctx context.Context) (context.Context, error) {
	return requireAppName(ctx, "")
}

func requireAppName(ctx context.Context, flagApp string) (context.Context, error) {
	ctx, err := LoadAppConfigIfPresent(ctx)
	if err != nil {
		return nil, err
	}

	return selectAppName(ctx, flagApp)
}

func selectAppName(ctx context.Context, flagApp string) (context.Context, error) {
	name, source := flagApp, "--app"
	if name == "" {
		name, source = env.First("FLY_APP"), "FLY_APP"
	}
	if name == "" {
		if cfg := appconfig.ConfigFromContext(ctx); cfg != nil {
			name, source = cfg.AppName, "app configuration"
		}
	}
	if name == "" {
		return nil, ErrRequireAppName
	}
	metrics.SetAppName(name)

	return appconfig.WithNameSource(ctx, name, source), nil
}

// LoadAppNameIfPresent is a Preparer which adds app name if the user has used --app or there appConfig
// but unlike RequireAppName it does not error if the user has not specified an app name.
func LoadAppNameIfPresent(ctx context.Context) (context.Context, error) {
	localCtx, err := RequireAppName(ctx)

	if errors.Is(err, ErrRequireAppName) {
		return appconfig.WithName(ctx, ""), nil
	}

	return localCtx, err
}

// LoadAppNameIfPresentNoFlag is like LoadAppNameIfPresent, but it does not check for the --app flag.
func LoadAppNameIfPresentNoFlag(ctx context.Context) (context.Context, error) {
	localCtx, err := RequireAppNameNoFlag(ctx)

	if errors.Is(err, ErrRequireAppName) {
		return appconfig.WithName(ctx, ""), nil
	}

	return localCtx, err
}

func ChangeWorkingDirectoryToFirstArgIfPresent(ctx context.Context) (context.Context, error) {
	wd := flag.FirstArg(ctx)
	if wd == "" {
		return ctx, nil
	}

	return ChangeWorkingDirectory(ctx, wd)
}

func ChangeWorkingDirectory(ctx context.Context, wd string) (context.Context, error) {
	if !filepath.IsAbs(wd) {
		p, err := filepath.Abs(wd)
		if err != nil {
			return nil, fmt.Errorf("failed converting %s to an absolute path: %w", wd, err)
		}
		wd = p
	}

	if err := os.Chdir(wd); err != nil {
		return nil, fmt.Errorf("failed changing working directory: %w", err)
	}

	return state.WithWorkingDirectory(ctx, wd), nil
}

// Match canonical Cobra names so aliases emit the same trace root.
func workflowCommand(cmd *cobra.Command) string {
	if cmd.Parent() != nil && cmd.Parent().Parent() != nil &&
		cmd.Parent().Parent().Parent() == cmd.Root() &&
		cmd.Parent().Parent().Name() == "mpg" && cmd.Parent().Name() == "users" && cmd.Name() == "rotate-password" {
		return "cmd.mpg.users.rotate-password"
	}
	if cmd.Parent() == nil || cmd.Parent().Parent() == nil || cmd.Parent().Parent().Parent() != nil {
		return ""
	}
	switch cmd.Parent().Name() + " " + cmd.Name() {
	case "sprites create":
		return spritesCreateWorkflow
	case "sprites destroy":
		return spritesDestroyWorkflow
	case "orgs list":
		if os.Getenv("FLY_PREFLIGHT_ORG_CHECK") == "1" {
			return "cmd.orgs.list"
		}
	case "apps create":
		return "cmd.apps.create"
	case "apps destroy":
		return "cmd.apps.destroy"
	case "machine run":
		shell, _ := cmd.Flags().GetBool("shell")
		buildOnly, _ := cmd.Flags().GetBool("build-only")
		if !shell && !buildOnly {
			return "cmd.machine.run"
		}
	case "machine start":
		return "cmd.machine.start"
	case "machine update":
		return "cmd.machine.update"
	case "mpg restore":
		return "cmd.mpg.restore"
	case "volumes create":
		snapshot, _ := cmd.Flags().GetString("snapshot-id")
		if snapshot != "" {
			return "cmd.volumes.restore"
		}

		return "cmd.volumes.create"
	case "volumes extend":
		return "cmd.volumes.extend"
	case "certs add":
		return "cmd.certs.add"
	case "ips allocate-v4":
		shared, _ := cmd.Flags().GetBool("shared")
		if !shared {
			return "cmd.ips.allocate"
		}
	case "ips allocate-v6":
		private, _ := cmd.Flags().GetBool("private")
		if !private {
			return "cmd.ips.allocate"
		}
	case "ssh console":
		return "cmd.ssh.console"
	case "scale count":
		return "cmd.scale.count"
	case "mpg create":
		return "cmd.mpg.create"
	case "mpg attach":
		return "cmd.mpg.attach"
	case "mpg connect":
		return "cmd.mpg.connect"
	case "secrets set":
		return "cmd.secrets.set"
	}

	return ""
}
