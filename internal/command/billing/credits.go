package billing

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/gql"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

var linkAmounts = []int{5, 10, 25, 50, 100}

const (
	minCheckoutDollars = 25
	maxCheckoutDollars = 1000
)

var creditWait = 60 * time.Second

func newCredits() *cobra.Command {
	const (
		short = "Show the organization's credits"
		long  = `Show each credit the organization can spend, with what is left and when it
expires.`
	)

	cmd := command.New("credits", short, long, runCredits, command.RequireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly billing credits -o my-org
  fly billing credits -o my-org --json`
	flag.Add(cmd, flag.Org(), flag.JSONOutput())
	cmd.AddCommand(newBuy())

	return cmd
}

type creditsOutput struct {
	Organization string               `json:"organization"`
	Credits      []uiex.BillingCredit `json:"credits"`
}

func runCredits(ctx context.Context) error {
	org, err := selectOrg(ctx)
	if err != nil {
		return err
	}
	if org.BilledByParent {
		return errBilledByParent(org)
	}

	summary, err := uiexutil.ClientFromContext(ctx).GetBillingSummary(ctx, org.RawSlug)
	if err != nil {
		return err
	}
	if slices.Contains(summary.Unavailable, "credits") {
		return fmt.Errorf("Fly.io couldn't get the credits for %s right now. Try again in a minute", org.RawSlug)
	}

	out := creditsOutput{Organization: org.RawSlug, Credits: summary.Credits}
	if out.Credits == nil {
		out.Credits = []uiex.BillingCredit{}
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, out)
	}

	if len(out.Credits) == 0 {
		fmt.Fprintf(io.Out, "%s has no credit to spend. Buy some: fly billing credits buy <usd> -o %s\n", org.RawSlug, org.RawSlug)
		return nil
	}

	rows := make([][]string, 0, len(out.Credits))
	for _, credit := range out.Credits {
		expires := "-"
		if credit.ExpiresAt != nil && credit.Kind != "purchased" {
			expires = date(*credit.ExpiresAt)
		}
		granted := "-"
		if credit.GrantedCents != nil {
			granted = money(*credit.GrantedCents)
		}
		rows = append(rows, []string{credit.Name, money(credit.RemainingCents), granted, expires})
	}

	return render.Table(io.Out, "", rows, "Credit", "Left", "Granted", "Expires")
}

func newBuy() *cobra.Command {
	const (
		short = "Buy credit for the organization"
		long  = `Buy credit for the organization. A person approves each payment outside
flyctl: in the Link app (--pay-with link) or on a Stripe page (--pay-with
checkout). Link takes 5, 10, 25, 50 or 100 dollars; Checkout takes 25 to 1,000.
Without --pay-with, flyctl uses Checkout for an admin in a terminal when the
org can pay that way, or with --no-wait, else Link. --spt - reads the token
from stdin.`
	)

	cmd := command.New("buy <usd>", short, long, runBuy, command.RequireSession)
	cmd.Args = cobra.ExactArgs(1)
	cmd.Example = `  fly billing credits buy 25 -o my-org
  fly billing credits buy 25 -o my-org --pay-with checkout --no-wait --yes
  fly billing credits buy 25 -o my-org --pay-with link --yes --json`
	flag.Add(cmd,
		flag.Org(),
		flag.JSONOutput(),
		flag.Yes(),
		flag.String{Name: "pay-with", Description: "How to pay: link or checkout"},
		flag.String{Name: "spt", Description: "Pay with a Link shared payment token you already hold (implies --pay-with link). Prefer --spt - to read it from stdin, which keeps it out of the process list and shell history"},
		flag.Bool{Name: "no-wait", Description: "Pay by Checkout: print the payment page's URL and exit"},
	)

	return cmd
}

type buyOutput struct {
	Organization         string             `json:"organization"`
	Method               string             `json:"method"`
	AmountCents          int                `json:"amount_cents"`
	Credit               string             `json:"credit"`
	PaymentIntentID      string             `json:"payment_intent_id,omitempty"`
	CheckoutID           string             `json:"checkout_id,omitempty"`
	CheckoutURL          string             `json:"checkout_url,omitempty"`
	ExpiresAt            *time.Time         `json:"expires_at,omitempty"`
	PurchasedCreditCents *int               `json:"purchased_credit_cents,omitempty"`
	BillingStatus        *gql.BillingStatus `json:"billing_status,omitempty"`
}

func runBuy(ctx context.Context) error {
	dollars, err := strconv.Atoi(flag.FirstArg(ctx))
	if err != nil || dollars < 1 {
		return fmt.Errorf("the amount is a whole number of dollars, like 25")
	}

	spt := flag.GetString(ctx, "spt")
	method := flag.GetString(ctx, "pay-with")
	noWait := flag.GetBool(ctx, "no-wait")
	switch {
	case spt != "" && method == "checkout":
		return errors.New("--spt pays with Link; leave out --pay-with checkout")
	case spt != "":
		method = "link"
	case method != "" && method != "link" && method != "checkout":
		return fmt.Errorf("--pay-with is link or checkout, not %q", method)
	case method == "" && noWait:
		method = "checkout"
	}
	if method == "link" && noWait {
		return errors.New("--no-wait goes with --pay-with checkout")
	}
	if err := checkAmount(method, dollars); err != nil {
		return err
	}

	org, err := selectOrg(ctx)
	if err != nil {
		return err
	}
	if org.BilledByParent {
		return errBilledByParent(org)
	}

	io := iostreams.FromContext(ctx)
	if spt == "-" {
		if spt, err = readSPT(io); err != nil {
			return err
		}
	}
	if method == "" {
		method = "link"
		if io.IsInteractive() && org.ViewerRole == "admin" {
			summary, err := uiexutil.ClientFromContext(ctx).GetBillingSummary(ctx, org.RawSlug)
			if err != nil {
				return err
			}
			if summary.Purchase.Checkout && dollars >= minCheckoutDollars {
				method = "checkout"
			}
		}
		if err := checkAmount(method, dollars); err != nil {
			return err
		}
	}

	if !flag.GetYes(ctx) {
		where := "You pay on a Stripe page."
		if method == "link" {
			where = "You approve the payment in the Link app."
		}
		switch ok, err := prompt.Confirmf(ctx, "Buy %s of credit for %s? %s", money(dollars*100), org.RawSlug, where); {
		case prompt.IsNonInteractive(err):
			return prompt.NonInteractiveError("yes flag must be specified when not running interactively")
		case err != nil:
			return err
		case !ok:
			return nil
		}
	}

	if method == "checkout" {
		return buyWithCheckout(ctx, org, dollars)
	}

	return buyWithLink(ctx, org, dollars, spt)
}

func readSPT(streams *iostreams.IOStreams) (string, error) {
	if streams.IsStdinTTY() {
		return "", errors.New("--spt - reads the payment token from stdin, and stdin is a terminal. Pipe the token in")
	}

	line, err := bufio.NewReader(io.LimitReader(streams.In, 4096)).ReadString('\n')
	spt := strings.TrimSpace(line)
	if spt == "" {
		if err != nil && !errors.Is(err, io.EOF) {
			return "", fmt.Errorf("couldn't read the payment token from stdin: %w", err)
		}

		return "", errors.New("--spt - reads the payment token from stdin, and stdin was empty")
	}

	return spt, nil
}

func billingGuidance(org *organization, err error) error {
	if strings.Contains(err.Error(), "https://fly.io/") {
		return err
	}
	return fmt.Errorf("%w Check billing at https://fly.io/dashboard/%s/billing", err, org.RawSlug)
}

func linkAvailable(kind *string) bool {
	return kind != nil && (*kind == "card" || *kind == "prepaid" || *kind == "first_prepaid")
}

func checkAmount(method string, dollars int) error {
	switch method {
	case "link":
		if !slices.Contains(linkAmounts, dollars) {
			return errors.New("Link takes 5, 10, 25, 50 or 100 dollars. Checkout takes 25 to 1,000 dollars where available")
		}
	case "checkout":
		if dollars < minCheckoutDollars || dollars > maxCheckoutDollars {
			return errors.New("Checkout takes 25 to 1,000 dollars")
		}
	default:
		if !slices.Contains(linkAmounts, dollars) && (dollars < minCheckoutDollars || dollars > maxCheckoutDollars) {
			return errors.New("the amount is 5, 10 or 25 to 1,000 dollars")
		}
	}

	return nil
}

func errBilledByParent(org *organization) error {
	return fmt.Errorf("%s is billed through a parent organization. Manage billing on the parent", org.RawSlug)
}

func orgAfterPurchase(ctx context.Context, before *organization) *organization {
	deadline := time.Now().Add(creditWait)
	last := before

	for {
		org, err := getOrg(ctx, before.RawSlug)
		if err == nil {
			last = org
			if !outOfPrepaidCredit(before.BillingStatus) || !outOfPrepaidCredit(org.BillingStatus) {
				return org
			}
		}

		if time.Now().After(deadline) {
			return last
		}
		select {
		case <-ctx.Done():
			return last
		case <-time.After(2 * time.Second):
		}
	}
}

func printCreditResult(ctx context.Context, out *buyOutput, before *organization, added bool) error {
	after := before
	out.Credit = "pending"
	if added {
		after = orgAfterPurchase(ctx, before)
		out.Credit = "added"
		out.PurchasedCreditCents = &after.CreditBalance
		out.BillingStatus = &after.BillingStatus
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, out)
	}

	if !added {
		fmt.Fprintf(io.Out, "Paid. Fly.io is still adding %s of credit to %s. Check fly billing credits -o %s in a few minutes.\n",
			money(out.AmountCents), out.Organization, out.Organization)
		return nil
	}

	fmt.Fprintf(io.Out, "Paid. Added %s of credit to %s.\n", money(out.AmountCents), out.Organization)
	fmt.Fprintf(io.Out, "%-19s%s\n", "Purchased credit:", money(after.CreditBalance))
	if before.BillingStatus != after.BillingStatus {
		was := statusText(before.BillingStatus)
		if outOfPrepaidCredit(before.BillingStatus) {
			was = "Out of credit"
		}
		status := fmt.Sprintf("%s (was: %s)", statusText(after.BillingStatus), was)
		if outOfPrepaidCredit(before.BillingStatus) && !outOfPrepaidCredit(after.BillingStatus) {
			status += ". Machines can start again."
		}
		fmt.Fprintf(io.Out, "%-19s%s\n", "Billing status:", status)
	}

	return nil
}
