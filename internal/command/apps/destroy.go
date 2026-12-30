package apps

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/gql"
	"github.com/superfly/flyctl/internal/command/deploy/statics"
	"github.com/superfly/flyctl/internal/flag/completion"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/uiexutil"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/superfly/flyctl/iostreams"

	"github.com/superfly/flyctl/internal/appsecrets"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/launch/apptemplate"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/prompt"
)

func newDestroy() *cobra.Command {
	const (
		long = `Permanently destroy the apps named as arguments. This can't be undone. If an
app has a Tigris bucket for statics, the bucket is deleted too.

You're asked to confirm each app, and declining stops the command. Pass
--yes to skip the prompts; without a terminal, --yes is required.

--template-app destroys an app that fly launch --template made on this
computer, with the database, Redis, bucket or Sprite made for it.`

		short = "Permanently destroy one or more apps"
		usage = "destroy <app name(s)>"
	)

	destroy := command.New(usage, short, long, runDestroy,
		command.RequireSession)

	destroy.Args = cobra.ArbitraryArgs

	flag.Add(destroy,
		flag.Yes(),
		flag.String{
			Name:        "template-app",
			Description: "Destroy an app that fly launch --template made on this computer, and every service it made",
		},
	)

	destroy.ValidArgsFunction = completion.Adapt(completion.CompleteApps)

	destroy.Aliases = []string{"delete", "remove", "rm"}

	return destroy
}

func runDestroy(ctx context.Context) error {
	app := flag.GetString(ctx, "template-app")
	if app == "" {
		return RunDestroy(ctx)
	}
	if len(flag.Args(ctx)) > 0 {
		return errors.New("name the app with --template-app or as an argument, not both")
	}

	return apptemplate.Destroy(ctx, app)
}

// TODO: make internal once the destroy package is removed
func RunDestroy(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	colorize := io.ColorScheme()
	apps := flag.Args(ctx)
	client := flyutil.ClientFromContext(ctx)
	flapsClient := flapsutil.ClientFromContext(ctx)

	if len(apps) == 0 {
		return fmt.Errorf("no app names provided")
	}

	for _, appName := range apps {

		if !flag.GetYes(ctx) {
			const msg = "Destroying an app is not reversible."
			fmt.Fprintln(io.ErrOut, colorize.Red(msg))

			switch confirmed, err := prompt.Confirmf(ctx, "Destroy app %s?", appName); {
			case err == nil:
				if !confirmed {
					trace.SpanFromContext(ctx).SetAttributes(attribute.String("fly.journey.outcome", "declined"))
					return nil
				}
			case prompt.IsNonInteractive(err):
				return prompt.NonInteractiveError("--yes flag must be specified when not running interactively")
			default:
				return err
			}
		}

		app, err := flapsClient.GetApp(ctx, appName)
		if err != nil {
			return err
		}
		org, err := uiexutil.AppOrganization(ctx, app)
		if err != nil {
			return err
		}

		bucket, err := statics.FindBucket(ctx, app, org)
		if err != nil {
			return err
		}

		if bucket != nil {
			_, err = gql.DeleteAddOn(ctx, client.GenqClient(), bucket.Name, string(gql.AddOnTypeTigris))
			if err != nil {
				return err
			}
			fmt.Fprintf(io.Out, "Destroyed statics bucket %s\n", bucket.Name)
		}

		// Bound the response wait to Flaps' server write timeout. A timeout
		// leaves the outcome unknown until the app can be checked again.
		deleteCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		err = flapsClient.DeleteApp(deleteCtx, appName)
		deleteCtxErr := deleteCtx.Err()
		cancel()
		if err != nil {
			// The HTTP retry transport can replace the deadline with a
			// generic cancellation error. Keep concrete API responses intact.
			var requestErr *url.Error
			if errors.Is(deleteCtxErr, context.DeadlineExceeded) && errors.As(err, &requestErr) {
				return fmt.Errorf("waiting for the Machines API to confirm deletion of app %s: %w", appName, deleteCtxErr)
			}
			return err
		}

		_ = appsecrets.DeleteMinvers(ctx, appName)

		fmt.Fprintf(io.Out, "Destroyed app %s\n", appName)
	}

	return nil
}
