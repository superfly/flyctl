package billing

import (
	"context"
	"fmt"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

const maxAlertDollars = 1_000_000

func newAlert() *cobra.Command {
	const (
		short = "Show the organization's spend alert"
		long  = `Show the organization's spend alert. Fly.io emails the org's admins and
billing email when this month's usage invoice, after credits, reaches 90% and
100% of the amount. The alert stops nothing. Org admins only.`
	)

	cmd := command.New("alert", short, long, runAlert, command.RequireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly billing alert -o my-org
  fly billing alert -o my-org --json`
	flag.Add(cmd, flag.Org(), flag.JSONOutput())

	set := command.New("set <usd>", "Set the organization's spend alert",
		"Set the spend alert to a whole number of dollars, from 1 to 1,000,000. Org admins only.",
		runAlertSet, command.RequireSession)
	set.Args = cobra.ExactArgs(1)
	set.Example = `  fly billing alert set 100 -o my-org`
	flag.Add(set, flag.Org(), flag.JSONOutput(), flag.Yes())

	remove := command.New("remove", "Remove the organization's spend alert",
		"Remove the spend alert, so Fly.io sends no more spend emails for this organization. Org admins only.",
		runAlertClear, command.RequireSession)
	remove.Aliases = []string{"clear"}
	remove.Args = cobra.NoArgs
	remove.Example = `  fly billing alert remove -o my-org --yes`
	flag.Add(remove, flag.Org(), flag.JSONOutput(), flag.Yes())

	cmd.AddCommand(set, remove)

	return cmd
}

type alertOutput struct {
	Organization string           `json:"organization"`
	SpendAlert   *uiex.SpendAlert `json:"spend_alert"`
}

func runAlert(ctx context.Context) error {
	org, err := selectOrg(ctx)
	if err != nil {
		return err
	}

	alert, err := uiexutil.ClientFromContext(ctx).GetSpendAlert(ctx, org.RawSlug)
	if err != nil {
		return err
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, alertOutput{org.RawSlug, alert})
	}

	if alert == nil {
		fmt.Fprintf(io.Out, "%s has no spend alert. Set one: fly billing alert set <usd> -o %s\n", org.RawSlug, org.RawSlug)
		return nil
	}

	fmt.Fprintf(io.Out, "Spend alert:  %s\n", money(alert.AmountCents))
	fmt.Fprintf(io.Out, "Emails:       at %s (90%%) and %s of this month's invoice, after credits\n",
		money(alert.ApproachingCents), money(alert.AmountCents))
	fmt.Fprintf(io.Out, "To:           %s's admins and billing email\n", org.RawSlug)
	fmt.Fprintf(io.Out, "This month:   %s %s, %s %s\n",
		money(alert.ApproachingCents), reached(alert.ApproachingReached), money(alert.AmountCents), reached(alert.Reached))

	return nil
}

func runAlertSet(ctx context.Context) error {
	dollars, err := strconv.Atoi(flag.FirstArg(ctx))
	if err != nil || dollars < 1 || dollars > maxAlertDollars {
		return fmt.Errorf("the spend alert is a whole number of dollars from 1 to 1,000,000")
	}

	org, err := selectOrg(ctx)
	if err != nil {
		return err
	}

	alert, err := uiexutil.ClientFromContext(ctx).SetSpendAlert(ctx, org.RawSlug, dollars*100)
	if err != nil {
		return err
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, alertOutput{org.RawSlug, alert})
	}

	amount := money(dollars * 100)
	fmt.Fprintf(io.Out, "Spend alert set to %s. We email %s's admins and billing email at %s and at %s of this month's invoice, after credits.\n",
		amount, org.RawSlug, money(dollars*90), amount)
	fmt.Fprintf(io.Out, "Usage takes time to reach billing, so an email can come late. If this month is already past %s, the email goes out now.\n", amount)

	return nil
}

func runAlertClear(ctx context.Context) error {
	org, err := selectOrg(ctx)
	if err != nil {
		return err
	}

	if !flag.GetYes(ctx) {
		switch ok, err := prompt.Confirmf(ctx, "Remove the spend alert for %s?", org.RawSlug); {
		case prompt.IsNonInteractive(err):
			return prompt.NonInteractiveError("yes flag must be specified when not running interactively")
		case err != nil:
			return err
		case !ok:
			return nil
		}
	}

	if err := uiexutil.ClientFromContext(ctx).ClearSpendAlert(ctx, org.RawSlug); err != nil {
		return err
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, alertOutput{org.RawSlug, nil})
	}

	fmt.Fprintf(io.Out, "Spend alert removed for %s.\n", org.RawSlug)

	return nil
}

func reached(ok bool) string {
	if ok {
		return "reached"
	}
	return "not reached"
}

func spendAlertShort(alert *uiex.SpendAlert) string {
	return fmt.Sprintf("%s (%s)", money(alert.AmountCents), reached(alert.Reached))
}
