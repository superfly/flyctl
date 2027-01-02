package apps

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/spf13/cobra"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/gql"
	"github.com/superfly/flyctl/internal/command/deploy/statics"
	"github.com/superfly/flyctl/internal/flag/completion"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/tracing"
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

With --template-app, each app must be one that fly launch --template made
on this computer, and the database, Redis, bucket or Sprite made for it is
destroyed too.`

		short = "Permanently destroy one or more apps"
		usage = "destroy <app name(s)>"
	)

	destroy := command.New(usage, short, long, runDestroy,
		command.RequireSession)

	destroy.Args = cobra.ArbitraryArgs

	flag.Add(destroy,
		flag.Yes(),
		flag.Bool{
			Name:        "template-app",
			Description: "The apps were made by fly launch --template on this computer: destroy every service each launch made too",
		},
	)

	destroy.ValidArgsFunction = completion.Adapt(completion.CompleteApps)

	destroy.Aliases = []string{"delete", "remove", "rm"}

	return destroy
}

func runDestroy(ctx context.Context) error {
	if !flag.GetBool(ctx, "template-app") {
		return RunDestroy(ctx)
	}
	if flag.IsSpecified(ctx, flagnames.AccessToken) {
		return errors.New("--access-token can't be used with --template-app: the commands the destroy runs use FLY_ACCESS_TOKEN or the saved login, so set FLY_ACCESS_TOKEN instead")
	}
	apps := flag.Args(ctx)
	if len(apps) == 0 {
		return fmt.Errorf("no app names provided")
	}
	for _, app := range apps {
		err := apptemplate.Destroy(ctx, app)
		if errors.Is(err, apptemplate.ErrDeclined) {
			return nil
		}
		if err != nil {
			return err
		}
	}

	return nil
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
			code := tracing.WorkflowErrorAppLookup
			if errors.Is(err, flaps.ErrFlapsNotFound) {
				code = tracing.WorkflowErrorAppNotFound
			}

			return tracing.WithWorkflowErrorFallback(fmt.Errorf("looking up app %s: %w", appName, err), code)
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
		err = flapsutil.DeleteApp(deleteCtx, appName)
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
