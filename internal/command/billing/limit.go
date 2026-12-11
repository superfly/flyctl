package billing

import (
	"context"
	"fmt"
	"strconv"
	"strings"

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

func newLimit() *cobra.Command {
	const (
		short = "Show the organization's spend limit"
		long  = `Show the organization's spend limit. When this month's usage before credits
reaches the amount, Fly.io stops the org's Sprites until next month. To start
Sprites now, raise the limit above this month's usage, or remove the limit.
Machines and Postgres keep running. Org admins only.`
	)

	cmd := command.New("limit", short, long, runLimit, command.RequireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly billing limit -o my-org
  fly billing limit -o my-org --json`
	flag.Add(cmd, flag.Org(), flag.JSONOutput())

	set := command.New("set <usd>", "Set the organization's spend limit",
		`Set the spend limit to a whole number of dollars, from 1 to 1,000,000. Sprites
stop when this month's usage before credits reaches it. Machines and Postgres
keep running. Org admins only.`,
		runLimitSet, command.RequireSession)
	set.Args = cobra.ExactArgs(1)
	set.Example = `  fly billing limit set 100 -o my-org`
	flag.Add(set, flag.Org(), flag.JSONOutput(), flag.Yes(), flag.StringSlice{
		Name:        "stop",
		Description: "What stops at the limit. Only sprites for now.",
		Default:     []string{"sprites"},
	})

	remove := command.New("remove", "Remove the organization's spend limit",
		"Remove the spend limit. Sprites it stopped can start again. Org admins only.",
		runLimitRemove, command.RequireSession)
	remove.Aliases = []string{"clear"}
	remove.Args = cobra.NoArgs
	remove.Example = `  fly billing limit remove -o my-org --yes`
	flag.Add(remove, flag.Org(), flag.JSONOutput(), flag.Yes())

	cmd.AddCommand(set, remove)

	return cmd
}

type limitOutput struct {
	Organization string           `json:"organization"`
	SpendLimit   *uiex.SpendLimit `json:"spend_limit"`
}

func runLimit(ctx context.Context) error {
	org, err := selectOrg(ctx)
	if err != nil {
		return err
	}

	limit, err := uiexutil.ClientFromContext(ctx).GetSpendLimit(ctx, org.RawSlug)
	if err != nil {
		return err
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, limitOutput{org.RawSlug, limit})
	}

	if limit == nil {
		fmt.Fprintf(io.Out, "%s has no spend limit. Set one: fly billing limit set <usd> -o %s\n", org.RawSlug, org.RawSlug)
		return nil
	}

	month := reached(limit.Reached)
	if limit.SpritesStopped {
		month += ", Sprites stopped"
	}
	fmt.Fprintf(io.Out, "Spend limit:  %s\n", money(limit.AmountCents))
	fmt.Fprintf(io.Out, "Stops:        %s, when this month's usage before credits reaches %s\n",
		strings.ReplaceAll(strings.Join(limit.Stop, ", "), "sprites", "Sprites"), money(limit.AmountCents))
	fmt.Fprintf(io.Out, "This month:   %s\n", month)

	return nil
}

func runLimitSet(ctx context.Context) error {
	dollars, err := strconv.Atoi(flag.FirstArg(ctx))
	if err != nil || dollars < 1 || dollars > maxAlertDollars {
		return fmt.Errorf("the spend limit is a whole number of dollars from 1 to 1,000,000")
	}

	org, err := selectOrg(ctx)
	if err != nil {
		return err
	}

	client := uiexutil.ClientFromContext(ctx)
	if !flag.GetYes(ctx) {
		summary, err := client.GetBillingSummary(ctx, org.RawSlug)
		if err == nil && summary.Period != nil && summary.Period.UsageCents >= dollars*100 &&
			(summary.SpendLimit == nil || !summary.SpendLimit.SpritesStopped) {
			msg := fmt.Sprintf("This month's usage is already %s, so a %s limit stops Sprites now.",
				money(summary.Period.UsageCents), money(dollars*100))
			switch ok, err := prompt.Confirm(ctx, msg+" Continue?"); {
			case prompt.IsNonInteractive(err):
				return prompt.NonInteractiveError(msg + " Pass --yes to set it anyway.")
			case err != nil:
				return err
			case !ok:
				return nil
			}
		}
	}

	limit, err := client.SetSpendLimit(ctx, org.RawSlug, dollars*100, flag.GetStringSlice(ctx, "stop"))
	if err != nil {
		return err
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, limitOutput{org.RawSlug, limit})
	}

	fmt.Fprintf(io.Out, "Spend limit set to %s for %s. Sprites are stopped while this month's usage before credits is %s or more. Machines and Postgres keep running.\n",
		money(dollars*100), org.RawSlug, money(dollars*100))

	return nil
}

func runLimitRemove(ctx context.Context) error {
	org, err := selectOrg(ctx)
	if err != nil {
		return err
	}

	if !flag.GetYes(ctx) {
		switch ok, err := prompt.Confirmf(ctx, "Remove the spend limit for %s?", org.RawSlug); {
		case prompt.IsNonInteractive(err):
			return prompt.NonInteractiveError("yes flag must be specified when not running interactively")
		case err != nil:
			return err
		case !ok:
			return nil
		}
	}

	if err := uiexutil.ClientFromContext(ctx).RemoveSpendLimit(ctx, org.RawSlug); err != nil {
		return err
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, limitOutput{org.RawSlug, nil})
	}

	fmt.Fprintf(io.Out, "Spend limit removed for %s. Sprites the limit stopped can start again.\n", org.RawSlug)

	return nil
}
