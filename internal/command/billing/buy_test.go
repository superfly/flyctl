package billing

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/uiex"
)

const testSPT = "spt_test_123"

const installLink = "Install Link CLI (npm install -g @stripe/link-cli), or pass --spt"

type linkFake struct {
	decisions   []string
	tokenMisses int
	createExit  int
	createError string
	id          string
	approvalURL *string
}

// As link-cli 1.4.1: create exits at pending_approval, a waiting retrieve prints the
// next decision, and only retrieve --include=shared_payment_token prints the token.
func fakeLinkCLI(t *testing.T, f linkFake) (calls func() []string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("link-cli is faked with a shell script")
	}

	created, err := json.Marshal(map[string]string{
		"id":           cmp.Or(f.id, "lsrq_1"),
		"status":       "pending_approval",
		"approval_url": *cmp.Or(f.approvalURL, ptr("https://app.link.com/approve/lsrq_1")),
		"_next":        "retrieve lsrq_1 --interval 2 --max-attempts 300",
	})
	require.NoError(t, err)
	output := `{"type":"chunk","data":` + string(created) + `}
{"type":"done","ok":true,"meta":{"command":"spend-request create","duration":"14ms"}}`
	if f.createError != "" {
		f.createExit = 1
		output = `{"type":"error","ok":false,"error":{"code":"spend_request_rate_limited","message":"` + f.createError + `"}}`
	}

	dir := t.TempDir()
	callsFile := filepath.Join(dir, "calls")
	decisions := filepath.Join(dir, "decisions")
	require.NoError(t, os.WriteFile(decisions, []byte(strings.Join(f.decisions, "\n")+"\n"), 0o600))

	script := filepath.Join(dir, "link-cli")
	require.NoError(t, os.WriteFile(script, []byte(`#!/bin/sh
printf '%s\n' "$*" >> '`+callsFile+`'
for arg in "$@"; do
	case "$arg" in --format=*) echo 'Unknown flag: --format' >&2; exit 2 ;; esac
done
count() { n=$(cat "$1" 2>/dev/null || echo 0); n=$((n + 1)); echo "$n" > "$1"; echo "$n"; }
case "$1 $2" in
"spend-request create")
	echo 'Creating spend request…' >&2
	printf '%s\n' '`+output+`'
	exit `+strconv.Itoa(f.createExit)+` ;;
"spend-request retrieve")
	case "$*" in
	*--include=shared_payment_token*)
		if [ "$(count '`+dir+`/token')" -le `+strconv.Itoa(f.tokenMisses)+` ]; then
			echo '{"type":"chunk","data":{"id":"lsrq_1","status":"approved"}}'
		else
			echo '{"type":"chunk","data":{"id":"lsrq_1","status":"approved","shared_payment_token":{"id":"`+testSPT+`"}}}'
		fi ;;
	*--interval=2*)
		echo 'Waiting for approval…' >&2
		decision=$(sed -n "$(count '`+dir+`/waits')p" '`+decisions+`')
		echo '{"type":"chunk","data":{"id":"lsrq_1","status":"pending_approval"}}'
		case "$decision" in *'"code"'*) echo '{"type":"error","ok":false,"error":'"$decision}"; exit 1 ;; esac
		echo '{"type":"chunk","data":'"$decision}" ;;
	*) exit 3 ;;
	esac ;;
*) exit 3 ;;
esac
`), 0o700))

	oldCLI, oldDelay := linkCLI, linkSPTDelay
	linkCLI, linkSPTDelay = script, 0
	t.Cleanup(func() { linkCLI, linkSPTDelay = oldCLI, oldDelay })

	return func() []string {
		data, err := os.ReadFile(callsFile)
		require.NoError(t, err)

		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
}

func noLinkCLI(t *testing.T) {
	old := linkCLI
	linkCLI = filepath.Join(t.TempDir(), "link-cli")
	t.Cleanup(func() { linkCLI = old })
}

const approved = `{"id":"lsrq_1","status":"approved"}`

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
	calls := fakeLinkCLI(t, linkFake{decisions: []string{approved}, tokenMisses: 1})
	h, paid := linkHarness(t)

	r := h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--pay-with", "link", "--yes")
	require.NoError(t, r.err)
	assert.Equal(t, []string{testSPT}, *paid)

	assert.Contains(t, r.stderr, "Asking Link for a $25.00 payment to Fly.io for acme.\n")
	assert.Contains(t, r.stderr, "Creating spend request…", "link-cli's own messages show")
	assert.Contains(t, r.stderr, "Approve it in the Link app: https://app.link.com/approve/lsrq_1  (up to 30 minutes)\n")
	assert.Contains(t, r.stderr, "Approved. Paying…\n")
	assert.Equal(t, `Paid. Added $25.00 of credit to acme.
Purchased credit:  $25.00
Billing status:    Current (was: Out of credit). Machines can start again.
`, r.stdout)
	assert.NotContains(t, r.stdout+r.stderr, testSPT)

	got := calls()
	require.Len(t, got, 4, "create, one wait, and the token on the second try")
	assert.True(t, strings.HasPrefix(got[0], "spend-request create "), got[0])
	for _, arg := range []string{
		"--credential-type=shared_payment_token",
		"--network-id=net_fly",
		"--amount=2500",
		"--currency=usd",
		"--total=type:total,display_text:Total,amount:2500",
		"--format jsonl",
	} {
		assert.Contains(t, got[0], " "+arg, arg)
	}
	context := got[0][strings.Index(got[0], "--context=")+len("--context="):]
	assert.GreaterOrEqual(t, len(context[:strings.Index(context, " --line-item=")]), 100, "Link wants at least 100 characters of context")
	assert.Equal(t, "spend-request retrieve lsrq_1 --interval=2 --max-attempts=900 --timeout=1800 --format jsonl", got[1])
	assert.Equal(t, "spend-request retrieve lsrq_1 --include=shared_payment_token --format jsonl", got[2])
	assert.Equal(t, got[2], got[3])
}

func TestBuyWithLinkWaitsThroughEachStep(t *testing.T) {
	calls := fakeLinkCLI(t, linkFake{decisions: []string{`{"id":"lsrq_1","status":"created"}`, approved}})
	h, paid := linkHarness(t)

	r := h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--pay-with", "link", "--yes")
	require.NoError(t, r.err)
	assert.Equal(t, []string{testSPT}, *paid)
	assert.Len(t, calls(), 4, "create, two waits, the token")
}

func TestBuyWithLinkRefusesAnUnsafeSpendRequestID(t *testing.T) {
	h, paid := linkHarness(t)
	for _, id := range []string{"lsrq_1&calc.exe", "lsrq_1|calc", "lsrq 1", strings.Repeat("a", 129)} {
		calls := fakeLinkCLI(t, linkFake{id: id, decisions: []string{approved}})

		r := h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--pay-with", "link", "--yes")
		assert.EqualError(t, r.err, "link-cli gave a spend request ID flyctl won't use. Nothing was charged", id)
		assert.Len(t, calls(), 1, "no retrieve with that ID")
	}
	assert.Empty(t, *paid)
}

func TestBuyWithLinkShowsOnlyALinkApprovalURL(t *testing.T) {
	for url, shown := range map[string]bool{
		"https://app.link.com/approve/lsrq_1":                     true,
		"https://LINK.com/approve/lsrq_1":                         true,
		"":                                                        false,
		"http://app.link.com/approve/lsrq_1":                      false,
		"https://app.link.com.evil.example/approve":               false,
		"https://app.link.com@evil.example/approve":               false,
		"https://app.link.com:444/approve":                        false,
		"https://notlink.com/approve":                             false,
		"https://app.link.com/a\x1b]8;;https://evil.example\x07x": false,
	} {
		fakeLinkCLI(t, linkFake{approvalURL: &url, decisions: []string{approved}})
		h, _ := linkHarness(t)

		r := h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--pay-with", "link", "--yes")
		require.NoError(t, r.err, url)
		if shown {
			assert.Contains(t, r.stderr, "Approve it in the Link app: "+url+"  (up to 30 minutes)\n")
		} else {
			assert.Contains(t, r.stderr, "Approve it in the Link app (up to 30 minutes).\n", url)
			assert.NotContains(t, r.stderr, "evil", url)
		}
	}
}

func TestBuyWithLinkJSON(t *testing.T) {
	fakeLinkCLI(t, linkFake{decisions: []string{approved}})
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
	assert.NotContains(t, r.stderr, "Approved")
	assert.Contains(t, r.stdout, "Paid. Added $25.00 of credit to acme.\n")

	h.stdin = "spt_from_stdin\n"
	r = h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--spt", "-", "--yes")
	require.NoError(t, r.err)
	assert.Equal(t, []string{"spt_given", "spt_from_stdin"}, *paid)

	h.stdin = ""
	r = h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--spt", "-", "--yes")
	assert.EqualError(t, r.err, "--spt - reads the payment token from stdin, and stdin was empty")
	assert.Len(t, *paid, 2)

	h.stdin, h.interactive = "spt_typed\n", true
	r = h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--spt", "-", "--yes")
	assert.EqualError(t, r.err, "--spt - reads the payment token from stdin, and stdin is a terminal. Pipe the token in")
	assert.Len(t, *paid, 2)

	h.stdin, h.interactive = strings.Repeat("a", 10_000), false
	r = h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--spt", "-", "--yes")
	require.NoError(t, r.err)
	assert.Len(t, (*paid)[2], 4096, "stdin is read up to 4 KiB")
}

func TestBuyWithLinkRenewsAChallengeThatRunsOut(t *testing.T) {
	fakeLinkCLI(t, linkFake{decisions: []string{approved}})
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

	fakeLinkCLI(t, linkFake{decisions: []string{`{"id":"lsrq_1","status":"denied"}`}})
	r := h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--pay-with", "link", "--yes")
	assert.EqualError(t, r.err, "Link didn't approve the payment (status: denied). Nothing was charged")

	fakeLinkCLI(t, linkFake{createExit: 1})
	r = h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--pay-with", "link", "--yes")
	assert.EqualError(t, r.err, "link-cli failed: exit status 1. Nothing was charged")

	for message, id := range map[string]string{
		"A matching spend request already exists: lsrq_1 (status: pending_approval).": "lsrq_1",
		"Too many matching spend requests.":                                           "<id>",
	} {
		fakeLinkCLI(t, linkFake{createError: message})
		r = h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--pay-with", "link", "--yes")
		assert.EqualError(t, r.err, "link-cli failed: "+message+" To start over, cancel it with `link-cli spend-request cancel "+id+"`, then run this again. Nothing was charged")
	}

	fakeLinkCLI(t, linkFake{decisions: []string{`{"code":"NOT_FOUND","message":"Spend request lsrq_1 not found"}`}})
	r = h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--pay-with", "link", "--yes")
	assert.EqualError(t, r.err, "link-cli failed: Spend request lsrq_1 not found. Nothing was charged")

	fakeLinkCLI(t, linkFake{decisions: []string{approved}, tokenMisses: 99})
	r = h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--pay-with", "link", "--yes")
	assert.EqualError(t, r.err, "Link approved the payment but gave no payment token. Nothing was charged")

	noLinkCLI(t)
	r = h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--pay-with", "link", "--yes")
	assert.EqualError(t, r.err, installLink)

	assert.Empty(t, *paid)
}

func TestBuyWithLinkPaymentErrors(t *testing.T) {
	unconfirmed := "Fly.io could not confirm the payment. Don't pay again. Check fly billing credits -o acme in 15 minutes"
	h, _ := linkHarness(t)
	for _, c := range []struct {
		err  error
		want string
	}{
		{&uiex.BillingError{StatusCode: 500, Message: "Fly.io couldn't reach its billing provider."}, unconfirmed},
		{&uiex.BillingError{StatusCode: 503, Message: "Service Unavailable"}, unconfirmed},
		{errors.New("read: connection reset by peer"), unconfirmed},
		{context.Canceled, unconfirmed},
		{&uiex.BillingError{StatusCode: 429, Message: "Too many requests, try again in a little bit", RetryAfter: 30 * time.Second},
			"Too many purchase attempts for acme. Wait 30 seconds, then run the command again. Nothing was charged"},
		{&uiex.BillingError{StatusCode: 429, Message: "Too many requests, try again in a little bit"},
			"Too many purchase attempts for acme. Wait 60 seconds, then run the command again. Nothing was charged"},
		{&uiex.BillingError{StatusCode: 402, Message: "The payment failed."}, "The payment failed."},
		{&uiex.BillingError{StatusCode: 403, Message: "This card's limit is reached."}, "This card's limit is reached."},
	} {
		h.uiex.PayMPPFunc = func(context.Context, string, int, *uiex.MPPChallenge, string) (*uiex.MPPPurchase, error) {
			return nil, c.err
		}
		r := h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--spt", "spt_given", "--yes")
		assert.EqualError(t, r.err, c.want, c.err.Error())
	}
}

func withNetwork(id string) *uiex.MPPChallenge {
	ch := challenge(2500, 10*time.Minute)
	ch.NetworkID = id

	return ch
}

const unsafeNetwork = "Fly.io sent a payment request with a network ID flyctl won't use. Nothing was charged"

func TestBuyWithLinkChallengeErrors(t *testing.T) {
	h, paid := linkHarness(t)
	for _, c := range []struct {
		challenge *uiex.MPPChallenge
		err       error
		want      string
	}{
		{err: &uiex.BillingError{StatusCode: 500, Message: "Fly.io couldn't reach its billing provider. Try again in a minute."},
			want: "Fly.io couldn't reach its billing provider. Try again in a minute."},
		{err: &uiex.BillingError{StatusCode: 403, Message: "This org can't buy credits with MPP."},
			want: "This org can't buy credits with MPP. Check billing at https://fly.io/dashboard/acme/billing"},
		{err: &uiex.BillingError{StatusCode: 403, Message: "Verify your account at https://fly.io/high-risk-unlock."},
			want: "Verify your account at https://fly.io/high-risk-unlock."},
		{err: &uiex.BillingError{StatusCode: 404, Message: "Not Found"},
			want: "acme can't buy credit with Link. Check billing at https://fly.io/dashboard/acme/billing"},
		{err: &uiex.BillingError{StatusCode: 404, Message: "This token has no access to the organization's billing, or can't change it", NoAccess: true},
			want: "This token has no access to the organization's billing, or can't change it"},
		{challenge: challenge(5000, 10*time.Minute),
			want: "Fly.io asked for $50.00 USD, not the $25.00 you confirmed. Nothing was charged"},
		{challenge: &uiex.MPPChallenge{AmountCents: 2500, Currency: "eur", Expires: time.Now().Add(time.Hour)},
			want: "Fly.io asked for $25.00 EUR, not the $25.00 you confirmed. Nothing was charged"},
		{challenge: withNetwork("profile_x&calc.exe"), want: unsafeNetwork},
		{challenge: withNetwork("net fly"), want: unsafeNetwork},
		{challenge: withNetwork(""), want: unsafeNetwork},
		{challenge: withNetwork(strings.Repeat("a", 129)), want: unsafeNetwork},
	} {
		h.uiex.RequestMPPChallengeFunc = func(context.Context, string, int) (*uiex.MPPChallenge, error) {
			return c.challenge, c.err
		}
		r := h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--spt", "spt_given", "--yes")
		assert.EqualError(t, r.err, c.want)
	}
	assert.Empty(t, *paid)
}

func TestBuyTakesAddedFromTheServer(t *testing.T) {
	defer func(d time.Duration) { creditWait = d }(creditWait)
	creditWait = 0

	h, _ := linkHarness(t)
	h.orgs = []orgState{{Status: "CURRENT", Credit: 1000}, {Status: "CURRENT", Credit: 900}}
	r := h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--spt", "spt_given", "--yes", "--json")
	require.NoError(t, r.err)
	got := decode(t, r.stdout)
	assert.Equal(t, "added", got["credit"], "usage spent purchased credit while the person paid")
	assert.Equal(t, 900.0, got["purchased_credit_cents"])

	h.uiex.PayMPPFunc = func(context.Context, string, int, *uiex.MPPChallenge, string) (*uiex.MPPPurchase, error) {
		return &uiex.MPPPurchase{AmountCents: 2500, Status: "pending"}, nil
	}
	r = h.run(t, runBuy, "credits buy", "25", "--org", "acme", "--spt", "spt_given", "--yes")
	require.NoError(t, r.err)
	assert.Equal(t, "Paid. Fly.io is still adding $25.00 of credit to acme. Check fly billing credits -o acme in a few minutes.\n", r.stdout)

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
	assert.Contains(t, r.stderr, "Waiting for the payment (up to 15 minutes, Ctrl-C to stop; the page stays valid).\n")
	assert.Equal(t, "Paid. Added $50.00 of credit to acme.\nPurchased credit:  $60.00\n", r.stdout)
}

func TestBuyWithCheckoutPrintsTheURLWhenItCantOpenIt(t *testing.T) {
	h, _ := checkoutHarness(t, uiex.CreditCheckout{Status: "complete", Credit: "added"})
	openURL = func(string) error { return errors.New("no browser") }

	r := h.run(t, runBuy, "credits buy", "50", "--org", "acme", "--pay-with", "checkout", "--yes")
	require.NoError(t, r.err)
	assert.Contains(t, r.stderr, "Pay on this Stripe page: https://checkout.stripe.com/c/pay/cs_test_1\n")
}

func TestBuyWithCheckoutOnlyOnStripe(t *testing.T) {
	for _, url := range []string{
		"file:///etc/passwd",
		"http://checkout.stripe.com/c/pay/cs_test_1",
		"https://checkout.stripe.com.evil.example/c/pay/cs_test_1",
		"https://checkout.stripe.com@evil.example/c/pay/cs_test_1",
		"https://checkout.stripe.com:8443/c/pay/cs_test_1",
		"https://checkout.stripe.com/c/pay/cs_test_1\x1b]8;;https://evil.example\x07",
	} {
		for _, noWait := range []bool{false, true} {
			h, opened := checkoutHarness(t)
			h.uiex.CreateCreditCheckoutFunc = func(context.Context, string, int) (*uiex.CreditCheckout, error) {
				return &uiex.CreditCheckout{ID: "cs_test_1", URL: url, AmountCents: 5000}, nil
			}
			args := []string{"50", "--org", "acme", "--pay-with", "checkout", "--yes"}
			if noWait {
				args = append(args, "--no-wait", "--json")
			}

			r := h.run(t, runBuy, "credits buy", args...)
			assert.EqualError(t, r.err, "Fly.io gave a payment page that isn't on checkout.stripe.com, so flyctl won't show it. "+
				"Nothing was charged. Buy at https://fly.io/dashboard/acme/billing", url)
			assert.Empty(t, *opened)
			assert.NotContains(t, r.stdout+r.stderr, "evil", url)
			assert.NotContains(t, r.stdout+r.stderr, "passwd", url)
		}
	}

	h, opened := checkoutHarness(t, uiex.CreditCheckout{Status: "complete", Credit: "added"})
	h.uiex.CreateCreditCheckoutFunc = func(context.Context, string, int) (*uiex.CreditCheckout, error) {
		return &uiex.CreditCheckout{ID: "cs_test_1", URL: "https://Checkout.Stripe.com/c/pay/cs_test_1", AmountCents: 5000}, nil
	}
	r := h.run(t, runBuy, "credits buy", "50", "--org", "acme", "--pay-with", "checkout", "--yes")
	require.NoError(t, r.err)
	assert.Equal(t, []string{"https://Checkout.Stripe.com/c/pay/cs_test_1"}, *opened, "the host in any case")
}

func TestBuyWithCheckoutPollsThroughErrors(t *testing.T) {
	h, _ := checkoutHarness(t,
		uiex.CreditCheckout{Status: "open", Credit: "awaiting_payment"},
		uiex.CreditCheckout{Status: "complete", Credit: "pending"},
		uiex.CreditCheckout{Status: "complete", Credit: "added"},
	)
	get := h.uiex.GetCreditCheckoutFunc
	failures := 2
	h.uiex.GetCreditCheckoutFunc = func(ctx context.Context, slug, id string) (*uiex.CreditCheckout, error) {
		if failures > 0 {
			failures--

			return nil, &uiex.BillingError{StatusCode: 502, Message: "Fly.io couldn't reach its billing provider. Try again in a minute."}
		}

		return get(ctx, slug, id)
	}

	r := h.run(t, runBuy, "credits buy", "50", "--org", "acme", "--pay-with", "checkout", "--yes")
	require.NoError(t, r.err)
	assert.Equal(t, "Paid. Added $50.00 of credit to acme.\nPurchased credit:  $60.00\n", r.stdout)
}

func TestBuyWithCheckoutPaidButNotAddedYet(t *testing.T) {
	defer func(d time.Duration) { creditWait = d }(creditWait)
	creditWait = 0

	h, _ := checkoutHarness(t, uiex.CreditCheckout{Status: "complete", Credit: "pending"})
	r := h.run(t, runBuy, "credits buy", "50", "--org", "acme", "--pay-with", "checkout", "--yes")
	require.NoError(t, r.err)
	assert.Equal(t, "Paid. Fly.io is still adding $50.00 of credit to acme. Check fly billing credits -o acme in a few minutes.\n", r.stdout)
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

	stopped := "Stopped waiting for the payment. If you pay on the open page, Fly.io still adds the credit, " +
		"so don't start another purchase. Check fly billing credits -o acme"

	defer func(d time.Duration) { checkoutWait = d }(checkoutWait)
	checkoutWait = 0
	h, _ = checkoutHarness(t, uiex.CreditCheckout{Status: "open", Credit: "awaiting_payment"})
	r = h.run(t, runBuy, "credits buy", "50", "--org", "acme", "--pay-with", "checkout", "--yes")
	assert.EqualError(t, r.err, stopped)

	h, _ = checkoutHarness(t)
	h.uiex.GetCreditCheckoutFunc = func(context.Context, string, string) (*uiex.CreditCheckout, error) {
		return nil, errors.New("connection refused")
	}
	r = h.run(t, runBuy, "credits buy", "50", "--org", "acme", "--pay-with", "checkout", "--yes")
	assert.EqualError(t, r.err, stopped, "errors until the deadline")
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
	assert.EqualError(t, r.err, "acme can't buy credit by Stripe Checkout. It needs a card or Link as its payment method in the dashboard. Pay with Link: fly billing credits buy 50 -o acme --pay-with link")
}

func TestCheckoutWithoutLinkAlternative(t *testing.T) {
	h, _ := checkoutHarness(t)
	for _, tc := range []struct {
		kind   *string
		amount string
	}{
		{nil, "25"},
		{ptr("unknown"), "25"},
		{ptr("card"), "30"},
	} {
		h.uiex.CreateCreditCheckoutFunc = func(context.Context, string, int) (*uiex.CreditCheckout, error) {
			return nil, &uiex.BillingError{StatusCode: 403, Message: "Set up billing first.", Link: tc.kind}
		}
		r := h.run(t, runBuy, "credits buy", tc.amount, "--org", "acme", "--pay-with", "checkout", "--yes")
		assert.EqualError(t, r.err, "Set up billing first. Check billing at https://fly.io/dashboard/acme/billing")
	}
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
	assert.EqualError(t, r.err, installLink)

	lh, _ = linkHarness(t)
	lh.uiex.GetBillingSummaryFunc = func(context.Context, string) (*uiex.BillingSummary, error) {
		t.Fatal("no summary needed without a terminal")

		return nil, nil
	}
	r = lh.run(t, runBuy, "credits buy", "25", "--org", "acme", "--yes")
	assert.EqualError(t, r.err, installLink)

	r = lh.run(t, runBuy, "credits buy", "30", "--org", "acme", "--yes")
	assert.EqualError(t, r.err, "Link takes 5, 10, 25, 50 or 100 dollars. Checkout takes 25 to 1,000 dollars where available")
	lh, _ = linkHarness(t)
	lh.interactive = true
	lh.orgs = []orgState{{Status: "CURRENT", Role: "member"}}
	lh.uiex.GetBillingSummaryFunc = summary(true)
	r = lh.run(t, runBuy, "credits buy", "25", "--org", "acme", "--yes")
	assert.EqualError(t, r.err, installLink, "a member pays with Link")

	lh, _ = linkHarness(t)
	lh.interactive = true
	lh.uiex.GetBillingSummaryFunc = summary(true)
	lh.uiex.RequestMPPChallengeFunc = func(_ context.Context, _ string, dollars int) (*uiex.MPPChallenge, error) {
		assert.Equal(t, 10, dollars)
		return challenge(1000, 10*time.Minute), nil
	}
	r = lh.run(t, runBuy, "credits buy", "10", "--org", "acme", "--yes")
	assert.EqualError(t, r.err, installLink, "an amount under Checkout's minimum pays with Link")

	h, opened = checkoutHarness(t)
	r = h.run(t, runBuy, "credits buy", "50", "--org", "acme", "--no-wait", "--yes", "--json")
	require.NoError(t, r.err)
	assert.Empty(t, *opened)
	assert.Equal(t, "checkout", decode(t, r.stdout)["method"], "--no-wait picks Checkout")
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
		{[]string{"30", "--pay-with", "link"}, "Link takes 5, 10, 25, 50 or 100 dollars. Checkout takes 25 to 1,000 dollars where available"},
		{[]string{"2000", "--pay-with", "checkout"}, "Checkout takes 25 to 1,000 dollars"},
		{[]string{"10", "--pay-with", "checkout"}, "Checkout takes 25 to 1,000 dollars"},
		{[]string{"2"}, "the amount is 5, 10 or 25 to 1,000 dollars"},
		{[]string{"15"}, "the amount is 5, 10 or 25 to 1,000 dollars"},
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
