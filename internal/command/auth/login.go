package auth

import (
	"context"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command/auth/webauth"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/prompt"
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
is on another machine, or the waiting command was stopped. Without a
terminal, a login that can't listen for the browser's callback (as in a
sandbox) prints the URL and exits non-zero without waiting: finish it
with ` + "`--code`" + `.

With ` + "`--interactive`" + ` or any of ` + "`--email`" + `, ` + "`--password`" + ` and ` + "`--otp`" + `, it logs
in with email and password instead, prompting for missing values in a
terminal. Browser login can't run in CI without a terminal; set
` + "`FLY_API_TOKEN`" + ` there instead. If ` + "`FLY_ACCESS_TOKEN`" + ` or ` + "`FLY_API_TOKEN`" + ` is
set, fly keeps using it instead of the saved login, and warns you.`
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
