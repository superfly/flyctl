package billing

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/uiex"
)

const testSPT = "spt_test_123"

func fakeLinkCLI(t *testing.T, output string, exitCode int) (argsFile string) {
	t.Helper()

	dir := t.TempDir()
	argsFile = filepath.Join(dir, "args")
	outFile := filepath.Join(dir, "out")
	require.NoError(t, os.WriteFile(outFile, []byte(output), 0o600))

	script := filepath.Join(dir, "link-cli")
	require.NoError(t, os.WriteFile(script, []byte(`#!/bin/sh
for arg in "$@"; do printf '%s\n' "$arg" >> '`+argsFile+`'; done
echo "Waiting for approval…" >&2
cat '`+outFile+`'
exit `+string(rune('0'+exitCode))+`
`), 0o700))

	old := linkCLI
	linkCLI = script
	t.Cleanup(func() { linkCLI = old })

	return argsFile
}

func noLinkCLI(t *testing.T) {
	old := linkCLI
	linkCLI = filepath.Join(t.TempDir(), "link-cli")
	t.Cleanup(func() { linkCLI = old })
}

func linkApproves() string {
	return `{"id":"lsrq_1","status":"pending_approval","approval_url":"https://app.link.com/approve/lsrq_1"}
{"id":"lsrq_1","status":"approved","shared_payment_token":{"id":"` + testSPT + `","valid_until":"2026-11-30T20:00:00Z"}}
`
}

func challenge(cents int, expires time.Duration) *uiex.MPPChallenge {
	return &uiex.MPPChallenge{
		Params:      map[string]string{"id": "ch_1"},
		AmountCents: cents,
		Currency:    "usd",
		NetworkID:   "net_fly",
		Expires:     time.Now().Add(expires),
	}
}

func linkHarness(t *testing.T) (*harness, *[]string) {
	paid := []string{}
	h := &harness{orgs: []orgState{
		{Status: "PREPAID_CREDITS_EXHAUSTED", Credit: 0},
		{Status: "CURRENT", Credit: 2500},
	}}
	h.uiex.RequestMPPChallengeFunc = func(_ context.Context, slug string, dollars int) (*uiex.MPPChallenge, error) {
		assert.Equal(t, "acme", slug)
		assert.Equal(t, 25, dollars)

		return challenge(2500, 10*time.Minute), nil
	}
	h.uiex.PayMPPFunc = func(_ context.Context, slug string, dollars int, ch *uiex.MPPChallenge, spt string) (*uiex.MPPPurchase, error) {
		assert.Equal(t, "acme", slug)
		assert.Equal(t, 25, dollars)
		assert.Equal(t, "ch_1", ch.Params["id"])
		paid = append(paid, spt)

		return &uiex.MPPPurchase{AmountCents: 2500, Currency: "usd", PaymentIntentID: "pi_1", Status: "added"}, nil
	}

	return h, &paid
}

func TestBuyWithLink(t *testing.T) {
	argsFile := fakeLinkCLI(t, linkApproves(), 0)
	h, paid := linkHarness(t)

	r := h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--pay-with", "link", "--yes")
	require.NoError(t, r.err)
	assert.Equal(t, []string{testSPT}, *paid)

	assert.Contains(t, r.stderr, "Asking Link for a $25.00 payment to Fly.io for acme.\n")
	assert.Contains(t, r.stderr, "Waiting for approval…", "link-cli's own messages show")
	assert.Contains(t, r.stderr, "Approve it in the Link app: https://app.link.com/approve/lsrq_1  (up to 30 minutes)\n")
	assert.Contains(t, r.stderr, "Approved. Paying…\n")
	assert.Equal(t, `Paid. Added $25.00 of credit to acme.
Purchased credit:  $25.00
Billing status:    Current (was: Out of credit). Machines can start again.
`, r.stdout)
	assert.NotContains(t, r.stdout+r.stderr, testSPT)

	args, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	got := strings.Split(strings.TrimSpace(string(args)), "\n")
	assert.Equal(t, []string{"spend-request", "create"}, got[:2])
	for flag, want := range map[string]string{
		"--credential-type": "shared_payment_token",
		"--network-id":      "net_fly",
		"--amount":          "2500",
		"--currency":        "usd",
		"--total":           "type:total,display_text:Total,amount:2500",
		"--format":          "jsonl",
	} {
		i := indexOf(got, flag)
		require.GreaterOrEqual(t, i, 0, flag)
		assert.Equal(t, want, got[i+1], flag)
	}
	assert.GreaterOrEqual(t, len(got[indexOf(got, "--context")+1]), 100, "Link wants at least 100 characters of context")
}

func indexOf(s []string, v string) int {
	for i, x := range s {
		if x == v {
			return i
		}
	}

	return -1
}

func TestBuyWithLinkJSON(t *testing.T) {
	fakeLinkCLI(t, linkApproves(), 0)
	h, _ := linkHarness(t)

	r := h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--pay-with", "link", "--yes", "--json")
	require.NoError(t, r.err)
	assert.JSONEq(t, `{
		"organization": "acme", "method": "link", "amount_cents": 2500, "credit": "added",
		"payment_intent_id": "pi_1", "purchased_credit_cents": 2500, "billing_status": "CURRENT"
	}`, r.stdout)
}

func TestBuyWithSPT(t *testing.T) {
	noLinkCLI(t)
	h, paid := linkHarness(t)

	r := h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--spt", "spt_given", "--yes")
	require.NoError(t, r.err)
	assert.Equal(t, []string{"spt_given"}, *paid)
	assert.NotContains(t, r.stderr, "Approved")
	assert.Contains(t, r.stdout, "Paid. Added $25.00 of credit to acme.\n")
}

func TestBuyWithLinkRenewsAChallengeThatRunsOut(t *testing.T) {
	fakeLinkCLI(t, linkApproves(), 0)
	h, paid := linkHarness(t)
	asked := 0
	h.uiex.RequestMPPChallengeFunc = func(context.Context, string, int) (*uiex.MPPChallenge, error) {
		asked++
		if asked == 1 {
			return challenge(2500, 30*time.Second), nil
		}

		return challenge(2500, 10*time.Minute), nil
	}

	r := h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--pay-with", "link", "--yes")
	require.NoError(t, r.err)
	assert.Equal(t, 2, asked)
	assert.Len(t, *paid, 1)
}

func TestBuyWithLinkNotApproved(t *testing.T) {
	h, paid := linkHarness(t)

	fakeLinkCLI(t, `{"id":"lsrq_1","status":"denied"}`+"\n", 0)
	r := h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--pay-with", "link", "--yes")
	assert.EqualError(t, r.err, "Link didn't approve the payment (status: denied). Nothing was charged")

	fakeLinkCLI(t, "", 1)
	r = h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--pay-with", "link", "--yes")
	assert.ErrorContains(t, r.err, "link-cli failed: exit status 1. Nothing was charged")

	noLinkCLI(t)
	r = h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--pay-with", "link", "--yes")
	assert.EqualError(t, r.err, "Install Link CLI (npm install -g @stripe/link-cli), or pass --spt")

	assert.Empty(t, *paid)
}

func TestBuyWithLinkErrors(t *testing.T) {
	h, _ := linkHarness(t)
	for status, want := range map[int]string{
		500: "Fly.io could not confirm the payment. Don't pay again. Check fly billing credits -o acme in 15 minutes",
		429: "Too many purchases. Wait 30s, then run the command again. Nothing was charged",
		402: "The payment failed.",
	} {
		h.uiex.PayMPPFunc = func(context.Context, string, int, *uiex.MPPChallenge, string) (*uiex.MPPPurchase, error) {
			return nil, &uiex.BillingError{StatusCode: status, Message: map[int]string{429: "Too many purchases", 402: "The payment failed."}[status], RetryAfter: 30 * time.Second}
		}
		r := h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--spt", "spt_given", "--yes")
		assert.EqualError(t, r.err, want)
	}

	h.uiex.RequestMPPChallengeFunc = func(context.Context, string, int) (*uiex.MPPChallenge, error) {
		return nil, &uiex.BillingError{StatusCode: 404}
	}
	r := h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--spt", "spt_given", "--yes")
	assert.EqualError(t, r.err, "acme can't buy credit with Link. Run with --pay-with checkout, or buy at https://fly.io/dashboard/acme/billing")
}

func TestBuyCreditStillPending(t *testing.T) {
	defer func(d time.Duration) { creditWait = d }(creditWait)
	creditWait = 0

	h, _ := linkHarness(t)
	h.orgs = h.orgs[:1]

	r := h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--spt", "spt_given", "--yes")
	require.NoError(t, r.err)
	assert.Equal(t, "Paid. Fly.io is still adding $25.00 of credit to acme. Check fly billing credits -o acme in a few minutes.\n", r.stdout)

	h.orgs = []orgState{{Status: "PREPAID_CREDITS_EXHAUSTED"}}
	r = h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--spt", "spt_given", "--yes", "--json")
	require.NoError(t, r.err)
	assert.Equal(t, "pending", decode(t, r.stdout)["credit"])
}

func checkoutHarness(t *testing.T, statuses ...uiex.CreditCheckout) (*harness, *[]string) {
	opened := []string{}
	oldOpen, oldInterval := openURL, checkoutInterval
	openURL = func(url string) error { opened = append(opened, url); return nil }
	checkoutInterval = time.Millisecond
	t.Cleanup(func() { openURL, checkoutInterval = oldOpen, oldInterval })

	h := &harness{orgs: []orgState{
		{Status: "CURRENT", Card: true, Credit: 1000},
		{Status: "CURRENT", Card: true, Credit: 6000},
	}}
	h.uiex.CreateCreditCheckoutFunc = func(_ context.Context, slug string, cents int) (*uiex.CreditCheckout, error) {
		assert.Equal(t, "acme", slug)
		assert.Equal(t, 5000, cents)

		return &uiex.CreditCheckout{ID: "cs_test_1", URL: "https://checkout.stripe.com/c/pay/cs_test_1", ExpiresAt: at("2026-12-01T00:00:00Z"), AmountCents: 5000}, nil
	}
	h.uiex.GetCreditCheckoutFunc = func(_ context.Context, slug, id string) (*uiex.CreditCheckout, error) {
		assert.Equal(t, "acme", slug)
		assert.Equal(t, "cs_test_1", id)
		require.NotEmpty(t, statuses, "polled after the last status")
		status := statuses[0]
		statuses = statuses[1:]

		return &status, nil
	}

	return h, &opened
}

func TestBuyWithCheckout(t *testing.T) {
	h, opened := checkoutHarness(t,
		uiex.CreditCheckout{ID: "cs_test_1", Status: "open", Credit: "awaiting_payment"},
		uiex.CreditCheckout{ID: "cs_test_1", Status: "complete", Credit: "added"},
	)

	r := h.run(t, runBuy, "credits buy", "50", "--org", "acme", "--pay-with", "checkout", "--yes")
	require.NoError(t, r.err)
	assert.Equal(t, []string{"https://checkout.stripe.com/c/pay/cs_test_1"}, *opened)
	assert.Contains(t, r.stderr, "Opening https://checkout.stripe.com/c/pay/cs_test_1\n")
	assert.Contains(t, r.stderr, "Waiting for the payment (up to 15m0s, Ctrl-C to stop; the page stays valid).\n")
	assert.Equal(t, "Paid. Added $50.00 of credit to acme.\nPurchased credit:  $60.00\n", r.stdout)
}

func TestBuyWithCheckoutPrintsTheURLWhenItCantOpenIt(t *testing.T) {
	h, _ := checkoutHarness(t, uiex.CreditCheckout{Status: "complete", Credit: "pending"})
	openURL = func(string) error { return errors.New("no browser") }

	r := h.run(t, runBuy, "credits buy", "50", "--org", "acme", "--pay-with", "checkout", "--yes")
	require.NoError(t, r.err)
	assert.Contains(t, r.stderr, "Pay on this Stripe page: https://checkout.stripe.com/c/pay/cs_test_1\n")
}

func TestBuyWithCheckoutNoWait(t *testing.T) {
	h, opened := checkoutHarness(t)

	r := h.run(t, runBuy, "credits buy", "50", "--org", "acme", "--pay-with", "checkout", "--no-wait", "--yes", "--json")
	require.NoError(t, r.err)
	assert.Empty(t, *opened)
	assert.JSONEq(t, `{
		"organization": "acme", "method": "checkout", "amount_cents": 5000, "credit": "awaiting_payment",
		"checkout_id": "cs_test_1", "checkout_url": "https://checkout.stripe.com/c/pay/cs_test_1",
		"expires_at": "2026-12-01T00:00:00Z"
	}`, r.stdout)

	r = h.run(t, runBuy, "credits buy", "50", "--org", "acme", "--pay-with", "checkout", "--no-wait", "--yes")
	require.NoError(t, r.err)
	assert.Equal(t, "Pay on this Stripe page: https://checkout.stripe.com/c/pay/cs_test_1\nThen check the credit with: fly billing credits -o acme\n", r.stdout)
}

func TestBuyWithCheckoutStops(t *testing.T) {
	h, _ := checkoutHarness(t, uiex.CreditCheckout{Status: "expired"})
	r := h.run(t, runBuy, "credits buy", "50", "--org", "acme", "--pay-with", "checkout", "--yes")
	assert.EqualError(t, r.err, "The payment page expired. Nothing was charged")

	defer func(d time.Duration) { checkoutWait = d }(checkoutWait)
	checkoutWait = 0
	h, _ = checkoutHarness(t, uiex.CreditCheckout{Status: "open", Credit: "awaiting_payment"})
	r = h.run(t, runBuy, "credits buy", "50", "--org", "acme", "--pay-with", "checkout", "--yes")
	assert.EqualError(t, r.err, "No payment yet. If you pay later, the credit is still added")
}

func TestBuyWithCheckoutPointsToLink(t *testing.T) {
	h, _ := checkoutHarness(t)
	h.uiex.CreateCreditCheckoutFunc = func(context.Context, string, int) (*uiex.CreditCheckout, error) {
		return nil, &uiex.BillingError{
			StatusCode: 403,
			Message:    "acme can't buy credit by Stripe Checkout. It needs a card or Link as its payment method in the dashboard.",
			Link:       ptr("prepaid"),
		}
	}

	r := h.run(t, runBuy, "credits buy", "50", "--org", "acme", "--pay-with", "checkout", "--yes")
	assert.EqualError(t, r.err, "acme can't buy credit by Stripe Checkout. It needs a card or Link as its payment method in the dashboard. Pay with Link: fly billing credits buy 25 -o acme --pay-with link")
}

func TestBuyChoosesHowToPay(t *testing.T) {
	summary := func(checkout bool) func(context.Context, string) (*uiex.BillingSummary, error) {
		return func(context.Context, string) (*uiex.BillingSummary, error) {
			return &uiex.BillingSummary{Purchase: uiex.BillingPurchase{Checkout: checkout}}, nil
		}
	}

	h, opened := checkoutHarness(t, uiex.CreditCheckout{Status: "complete", Credit: "added"})
	h.interactive = true
	h.uiex.GetBillingSummaryFunc = summary(true)
	r := h.run(t, runBuy, "credits buy", "50", "--org", "acme", "--yes")
	require.NoError(t, r.err)
	assert.Len(t, *opened, 1)

	noLinkCLI(t)
	lh, _ := linkHarness(t)
	lh.interactive = true
	lh.uiex.GetBillingSummaryFunc = summary(false)
	r = lh.run(t, runBuy, "credits buy", "25", "--org", "acme", "--yes")
	assert.EqualError(t, r.err, "Install Link CLI (npm install -g @stripe/link-cli), or pass --spt")

	lh, _ = linkHarness(t)
	lh.uiex.GetBillingSummaryFunc = func(context.Context, string) (*uiex.BillingSummary, error) {
		t.Fatal("no summary needed without a terminal")

		return nil, nil
	}
	r = lh.run(t, runBuy, "credits buy", "25", "--org", "acme", "--yes")
	assert.EqualError(t, r.err, "Install Link CLI (npm install -g @stripe/link-cli), or pass --spt")

	r = lh.run(t, runBuy, "credits buy", "30", "--org", "acme", "--yes")
	assert.EqualError(t, r.err, "Link takes 5, 10, 25, 50 or 100 dollars. For another amount, use --pay-with checkout")
}

func TestBuyNeedsYesWithoutATerminal(t *testing.T) {
	h, paid := linkHarness(t)
	h.uiex.RequestMPPChallengeFunc = func(context.Context, string, int) (*uiex.MPPChallenge, error) {
		t.Fatal("no request without a yes")

		return nil, nil
	}

	r := h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--spt", "spt_given")
	var nonInteractive prompt.NonInteractiveError
	require.ErrorAs(t, r.err, &nonInteractive)
	assert.EqualError(t, r.err, "yes flag must be specified when not running interactively")
	assert.Empty(t, *paid)
}

func TestBuyRefusals(t *testing.T) {
	h := harness{}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"ten"}, "the amount is a whole number of dollars, like 25"},
		{[]string{"0"}, "the amount is a whole number of dollars, like 25"},
		{[]string{"30", "--pay-with", "link"}, "Link takes 5, 10, 25, 50 or 100 dollars. For another amount, use --pay-with checkout"},
		{[]string{"2000", "--pay-with", "checkout"}, "Checkout takes 5 to 1,000 dollars"},
		{[]string{"2"}, "the amount is 5 to 1,000 dollars"},
		{[]string{"25", "--pay-with", "card"}, `--pay-with is link or checkout, not "card"`},
		{[]string{"25", "--spt", "spt_given", "--pay-with", "checkout"}, "--spt pays with Link; leave out --pay-with checkout"},
		{[]string{"25", "--pay-with", "link", "--no-wait"}, "--no-wait goes with --pay-with checkout"},
	} {
		r := h.run(t, runBuy, "credits buy", append(c.args, "--org", "acme", "--yes")...)
		assert.EqualError(t, r.err, c.want, c.args)
	}
	assert.Empty(t, h.gqlSlugs, "flag errors come before any request")

	h = harness{orgs: []orgState{{Status: "CURRENT", BilledByParent: true}}}
	r := h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--yes")
	assert.EqualError(t, r.err, "acme is billed through a parent organization. Manage billing on the parent")
}
