package auth

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"
	clientsignals "github.com/superfly/client-signals/go"
	"github.com/superfly/flyctl/internal/command/auth/webauth"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/env"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/iostreams"
)

func newLogin() *cobra.Command {
	const (
		long = `Log in to Fly.io and save the access token to your fly config, clearing
saved WireGuard peer state and other per-login settings from a previous login. By
default, it opens a login page in your browser (or prints its URL if it
can't) and waits up to 15 minutes for you to approve.

Use ` + "`--code`" + ` to finish a browser login that is waiting for approval, with
the one-time code the approval page shows: for example when the browser
is on another machine, or the waiting command was stopped.

With ` + "`--interactive`" + ` or any of ` + "`--email`" + `, ` + "`--password`" + ` and ` + "`--otp`" + `, it logs
in with email and password instead, prompting for missing values in a
terminal. Browser login can't run in CI without a terminal; set
` + "`FLY_API_TOKEN`" + ` there instead. If ` + "`FLY_ACCESS_TOKEN`" + ` or ` + "`FLY_API_TOKEN`" + ` is
set, fly keeps using it instead of the saved login, and warns you.

Run by a coding agent without a terminal, it checks the saved login first
and, if it still works, says who is logged in and exits without logging in
again. Use ` + "`--force`" + ` to log in again anyway.`
		short = "Log in to Fly.io"
	)

	cmd := command.New("login", short, long, runLogin)

	flag.Add(cmd,
		flag.Bool{
			Name:        "interactive",
			Shorthand:   "i",
			Description: "Log in with an email and password interactively",
		},
		flag.String{
			Name:        "email",
			Description: "Login email",
		},
		flag.String{
			Name:        "password",
			Description: "Login password",
		},
		flag.String{
			Name:        "otp",
			Description: "One time password",
		},
		flag.String{
			Name:        "code",
			Description: "Finish a login that is waiting for approval, with the one-time code its approval page shows",
		},
		flag.Bool{
			Name:        "force",
			Description: "Log in again even if a coding agent runs this while the saved login still works",
		},
	)

	// --code finishes a browser login another `fly auth login` started.
	for _, other := range []string{"interactive", "email", "password", "otp"} {
		cmd.MarkFlagsMutuallyExclusive("code", other)
	}

	return cmd
}

func runLogin(ctx context.Context) error {
	var (
		interactive = flag.GetBool(ctx, "interactive")
		email       = flag.GetString(ctx, "email")
		password    = flag.GetString(ctx, "password")
		otp         = flag.GetString(ctx, "otp")
		code        = flag.GetString(ctx, "code")

		err   error
		token string
	)

	switch {
	case code != "":
		var finish func()
		if token, finish, err = webauth.RedeemPendingLogin(ctx, code); err == nil {
			// Runs after SaveToken: a login still waiting elsewhere stops once
			// the pending login is gone, and expects the new token by then.
			defer finish()
		}
	case interactive, email != "", password != "", otp != "":
		token, err = runShellLogin(ctx, email, password, otp)
	default:
		if email := stillLoggedIn(ctx); email != "" {
			fmt.Fprintf(iostreams.FromContext(ctx).Out, "Already logged in as %s. Run `fly auth login --force` to log in again.\n", email)

			return nil
		}
		token, err = webauth.RunWebLogin(ctx, false)
	}
	if err != nil {
		return err
	}

	if err := webauth.SaveToken(ctx, token); err != nil {
		return err
	}

	if warning := loginTokenOverrideWarning(); warning != "" {
		io := iostreams.FromContext(ctx)
		colorize := io.ColorScheme()
		fmt.Fprintf(iostreams.FromContext(ctx).ErrOut, "\n%s %s\n", colorize.WarningIcon(), colorize.Yellow(warning))
	}

	return nil
}

// detectOperator is a variable so tests can play a coding agent.
var detectOperator = func() string { return clientsignals.DetectOnce().Operator() }

// stillLoggedInTimeout bounds the check, which must not hold up a login.
const stillLoggedInTimeout = 3 * time.Second

// stillLoggedIn returns the user's email when a coding agent runs a browser
// login, without a terminal, while the saved login still works. Agents often
// log in again on reflex, then wait out a browser approval nobody is there to
// give. It returns "" whenever a login should go ahead, so nothing that
// tells the user to run `fly auth login` can be answered with this:
//   - --force, or a terminal (a person, perhaps in an IDE that looks like an agent)
//   - a token from the environment or --access-token, which the saved login can't override
//   - a saved login that is missing, a legacy (non-macaroon) token, or past the
//     session age at which other commands ask for a new login
//   - a token the API rejects, or a check that fails or times out
func stillLoggedIn(ctx context.Context) string {
	if flag.GetBool(ctx, "force") || iostreams.FromContext(ctx).IsStdinTTY() || detectOperator() != "agent" {
		return ""
	}
	if env.First(config.AccessTokenEnvKey, config.APITokenEnvKey) != "" || flag.GetString(ctx, flagnames.AccessToken) != "" {
		return ""
	}

	// The session age rule ensureLogin enforces, so an expired session can
	// always be renewed here.
	lastLogin := config.FromContext(ctx).LastLogin
	if lastLogin.IsZero() || time.Since(lastLogin) > command.TokenTimeout {
		return ""
	}

	token, err := config.ReadAccessToken(state.ConfigFile(ctx))
	if err != nil || len(tokens.Parse(token).GetMacaroonTokens()) == 0 {
		return ""
	}

	ctx, cancel := context.WithTimeout(ctx, stillLoggedInTimeout)
	defer cancel()

	user, err := flyutil.NewClientFromOptions(ctx, fly.ClientOptions{AccessToken: token}).GetCurrentUser(ctx)
	if err != nil || user == nil {
		return ""
	}

	return user.Email
}

func loginTokenOverrideWarning() string {
	warnFor := func(envVar string) string {
		return fmt.Sprintf(
			"Environment variable %s is set, so flyctl will continue using it instead of the access token just saved. Unset %s to use the new access token.",
			envVar, envVar,
		)
	}

	// Keep this precedence in sync with config.applyEnv. An explicitly empty
	// FLY_ACCESS_TOKEN prevents FLY_API_TOKEN from being selected.
	if token, ok := os.LookupEnv(config.AccessTokenEnvKey); ok {
		if token == "" {
			return ""
		}
		if apiToken := os.Getenv(config.APITokenEnvKey); apiToken != "" {
			return fmt.Sprintf(
				"Environment variables %s and %s are set. flyctl will continue using these instead of the access token just saved. Unset both variables to use the new access token.",
				config.AccessTokenEnvKey, config.APITokenEnvKey,
			)
		}

		return warnFor(config.AccessTokenEnvKey)
	}

	if token := os.Getenv(config.APITokenEnvKey); token != "" {
		return warnFor(config.APITokenEnvKey)
	}

	return ""
}

type requiredWhenNonInteractive string

func (r requiredWhenNonInteractive) Error() string {
	return fmt.Sprintf("%s must be specified when not running interactively", string(r))
}

func runShellLogin(ctx context.Context, email, password, otp string) (string, error) {
	if email == "" {
		switch err := prompt.String(ctx, &email, "Email:", "", true); {
		case err == nil:
			break
		case prompt.IsNonInteractive(err):
			return "", requiredWhenNonInteractive("email")
		default:
			return "", err
		}
	}

	if password == "" {
		switch err := prompt.Password(ctx, &password, "Password:", true); {
		case err == nil:
			break
		case prompt.IsNonInteractive(err):
			return "", requiredWhenNonInteractive("password")
		default:
			return "", err
		}
	}

	if otp == "" {
		switch err := prompt.String(ctx, &otp, "One Time Password (if any):", "", false); {
		case err == nil:
			break
		case prompt.IsNonInteractive(err):
			break
		default:
			return "", err
		}
	}

	token, err := fly.GetAccessToken(ctx, email, password, otp)
	if err != nil {
		err = fmt.Errorf("failed retrieving access token: %w", err)

		return "", err
	}

	return token, nil
}
