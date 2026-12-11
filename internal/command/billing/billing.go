// Package billing implements the billing command chain.
package billing

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/gql"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func New() *cobra.Command {
	const (
		short = "Show and manage an organization's billing"
		long  = `Show an organization's billing: its status, plan, credit, this month's
usage and, for org admins only, its spend alert. The subcommands show its
credits, buy credit, manage the spend alert and spend limit and show usage by service, app or
Sprite since the 1st of the month 3 months ago.`
	)

	cmd := command.New("billing", short, long, runOverview, command.RequireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly billing -o my-org
  fly billing -o my-org --json`
	flag.Add(cmd, flag.Org(), flag.JSONOutput())

	cmd.AddCommand(
		newShow(),
		newCredits(),
		newAlert(),
		newLimit(),
		newUsage(),
	)

	return cmd
}

func newShow() *cobra.Command {
	const (
		short = "Show the organization's billing"
		long  = `Show the organization's billing status, plan, credit, this month's usage and,
for org admins only, its spend alert. The same as fly billing.`
	)

	cmd := command.New("show", short, long, runOverview, command.RequireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly billing show -o my-org`
	flag.Add(cmd, flag.Org(), flag.JSONOutput())

	return cmd
}

type overview struct {
	Organization         string                `json:"organization"`
	BilledByParent       bool                  `json:"billed_by_parent"`
	BillingStatus        gql.BillingStatus     `json:"billing_status"`
	Plan                 *string               `json:"plan"`
	CardOnFile           bool                  `json:"card_on_file"`
	PurchasedCreditCents int                   `json:"purchased_credit_cents"`
	Credits              []uiex.BillingCredit  `json:"credits"`
	Period               *uiex.BillingPeriod   `json:"period"`
	SpendAlert           *uiex.SpendAlert      `json:"spend_alert"`
	SpendLimit           *uiex.SpendLimit      `json:"spend_limit"`
	Purchase             *uiex.BillingPurchase `json:"purchase"`
	Unavailable          []string              `json:"unavailable"`
}

func runOverview(ctx context.Context) error {
	io := iostreams.FromContext(ctx)

	org, err := selectOrg(ctx)
	if err != nil {
		return err
	}

	out := overview{
		Organization:         org.RawSlug,
		BilledByParent:       org.BilledByParent,
		BillingStatus:        org.BillingStatus,
		CardOnFile:           org.IsCreditCardSaved,
		PurchasedCreditCents: max(org.CreditBalance, 0),
		Unavailable:          []string{},
	}

	var summary *uiex.BillingSummary
	if !org.BilledByParent {
		summary, err = uiexutil.ClientFromContext(ctx).GetBillingSummary(ctx, org.RawSlug)
		if err != nil {
			colorize := io.ColorScheme()
			fmt.Fprintln(io.ErrOut, colorize.WarningIcon(), colorize.Yellow(fmt.Sprintf(
				"Couldn't get the plan, credits, usage and spend alert for %s: %v", org.RawSlug, err)))
			out.Unavailable = append(out.Unavailable, "summary")
		} else {
			out.Plan = summary.Plan
			out.Credits = summary.Credits
			out.Period = summary.Period
			out.SpendAlert = summary.SpendAlert
			out.SpendLimit = summary.SpendLimit
			out.Purchase = &summary.Purchase
			out.Unavailable = append(out.Unavailable, summary.Unavailable...)
		}
	}

	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, out)
	}

	printOverview(io.Out, org, summary)

	return nil
}

func printOverview(w io.Writer, org *organization, summary *uiex.BillingSummary) {
	line := func(label, value string) { fmt.Fprintf(w, "%-19s%s\n", label+":", value) }

	line("Organization", org.RawSlug)
	if org.BilledByParent {
		line("Billing", "Billed through a parent organization. Run fly billing on the parent.")
		return
	}

	line("Billing status", statusText(org.BillingStatus))
	if summary != nil && summary.Plan != nil {
		line("Plan", *summary.Plan)
	}
	switch {
	case org.IsCreditCardSaved:
		line("Payment method", "Card on file")
	case outOfPrepaidCredit(org.BillingStatus):
		line("Payment method", "No card on file (prepaid)")
	default:
		line("Payment method", "No card on file")
	}
	line("Purchased credit", money(max(org.CreditBalance, 0)))

	if summary != nil {
		unavailable := strings.Join(summary.Unavailable, ",")

		for _, credit := range summary.Credits {
			if credit.Kind != "starter" {
				continue
			}
			value := money(credit.RemainingCents) + " left"
			if credit.ExpiresAt != nil {
				value += ", expires " + date(*credit.ExpiresAt)
			}
			line("Starter Credit", value)
		}
		if strings.Contains(unavailable, "credits") {
			line("Credits", "Not available right now")
		}

		switch {
		case summary.Period != nil:
			p := summary.Period
			line("This month", fmt.Sprintf("%s to %s: usage %s, credit used %s, due %s",
				p.Start.Format("Jan 2"), date(p.End), money(p.UsageCents), money(p.CreditUsedCents), money(p.TotalCents)))
		case strings.Contains(unavailable, "period"):
			line("This month", "Not available right now")
		}

		switch {
		case summary.SpendAlert != nil:
			line("Spend alert", spendAlertShort(summary.SpendAlert))
		case strings.Contains(unavailable, "spend_alert"):
			line("Spend alert", "Not available right now")
		case summary.SpendAlertAvailable:
			line("Spend alert", "None. Set one: fly billing alert set <usd> -o "+org.RawSlug)
		}
		if summary.SpendLimit != nil {
			line("Spend limit", money(summary.SpendLimit.AmountCents))
		} else if strings.Contains(unavailable, "spend_limit") {
			line("Spend limit", "Not available right now")
		}
	}

	switch {
	case outOfPrepaidCredit(org.BillingStatus):
		next := "fly billing credits buy 25 -o " + org.RawSlug
		if summary == nil || !summary.Purchase.Checkout || org.ViewerRole != "admin" {
			next = "fly billing credits buy 10 -o " + org.RawSlug + " --pay-with link"
		}
		fmt.Fprintln(w, "Buy credit to start again: "+next)
	case org.BillingStatus == gql.BillingStatusCreditsExhausted:
		fmt.Fprintf(w, "Upgrade to Pay As You Go at https://fly.io/dashboard/%s/billing, or wait until the 1st.\n", org.RawSlug)
	case org.BillingStatus == gql.BillingStatusSpendLimitReached:
		fmt.Fprintf(w, "To start Sprites now, raise the limit above this month's usage (fly billing limit set <usd> -o %s) or remove it (fly billing limit remove -o %s).\n", org.RawSlug, org.RawSlug)
	}
}
