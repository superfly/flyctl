package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	genq "github.com/Khan/genqlient/graphql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

type orgState struct {
	Status         string `json:"billingStatus"`
	BilledByParent bool   `json:"billedByParent"`
	Card           bool   `json:"isCreditCardSaved"`
	Credit         int    `json:"creditBalance"`
	Role           string `json:"viewerRole"`
}

type harness struct {
	uiex        mock.UiexClient
	orgs        []orgState
	interactive bool
	stdin       string
	gqlSlugs    []string
}

type result struct {
	stdout, stderr string
	err            error
}

func (h *harness) graphql(t *testing.T) mock.GraphQLClient {
	return func(_ context.Context, req *genq.Request, resp *genq.Response) error {
		require.Equal(t, "GetBillingOrganization", req.OpName)
		vars, err := json.Marshal(req.Variables)
		require.NoError(t, err)
		var v struct{ Slug string }
		require.NoError(t, json.Unmarshal(vars, &v))
		h.gqlSlugs = append(h.gqlSlugs, v.Slug)

		state := orgState{Status: "CURRENT"}
		if len(h.orgs) > 0 {
			state = h.orgs[0]
			if len(h.orgs) > 1 {
				h.orgs = h.orgs[1:]
			}
		}
		if state.Role == "" {
			state.Role = "admin"
		}

		data, err := json.Marshal(map[string]any{"organization": map[string]any{
			"name":              "Acme",
			"rawSlug":           "acme",
			"billingStatus":     state.Status,
			"billedByParent":    state.BilledByParent,
			"isCreditCardSaved": state.Card,
			"creditBalance":     state.Credit,
			"viewerRole":        state.Role,
		}})
		require.NoError(t, err)

		return json.Unmarshal(data, resp.Data)
	}
}

func (h *harness) run(t *testing.T, runner command.Runner, path string, args ...string) result {
	t.Helper()
	t.Setenv("FLY_ORG", "")

	cmd, _, err := New().Find(strings.Fields(path))
	require.NoError(t, err)
	cmd.Flags().AddFlagSet(cmd.InheritedFlags())
	require.NoError(t, cmd.ParseFlags(args))

	io, in, out, errOut := iostreams.Test()
	in.WriteString(h.stdin)
	io.SetStdinTTY(h.interactive)
	io.SetStdoutTTY(h.interactive)

	ctx := iostreams.NewContext(context.Background(), io)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: slices.Contains(args, "--json")})
	ctx = uiexutil.NewContextWithClient(ctx, &h.uiex)
	ctx = flyutil.NewContextWithClient(ctx, &mock.Client{GenqClientFunc: func() genq.Client { return h.graphql(t) }})
	ctx = flagctx.NewContext(ctx, cmd.Flags())

	err = runner(ctx)

	return result{out.String(), errOut.String(), err}
}

func decode(t *testing.T, stdout string) map[string]any {
	t.Helper()

	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), stdout)

	return got
}

func ptr[T any](v T) *T { return &v }

func at(s string) *time.Time {
	t, _ := time.Parse(time.RFC3339, s)

	return &t
}

func testSummary() *uiex.BillingSummary {
	return &uiex.BillingSummary{
		Organization: "acme",
		Plan:         ptr("Pay As You Go Plan"),
		Credits: []uiex.BillingCredit{
			{Kind: "purchased", Name: "Purchased credit", RemainingCents: 618, GrantedCents: ptr(1000)},
			{Kind: "starter", Name: "Starter credit", RemainingCents: 62, GrantedCents: ptr(100), ExpiresAt: at("2026-12-04T18:00:00Z")},
			{Kind: "other", Name: "Promotional credit", RemainingCents: 2500, GrantedCents: ptr(2500), ExpiresAt: at("2027-02-01T00:00:00Z")},
		},
		Period: &uiex.BillingPeriod{
			Start: *at("2026-11-01T00:00:00Z"), End: *at("2026-12-01T00:00:00Z"),
			UsageCents: 1240, CreditUsedCents: 1000, TotalCents: 240,
		},
		SpendAlertAvailable: true,
		SpendAlert:          &uiex.SpendAlert{AmountCents: 5000, ApproachingCents: 4500, ApproachingReached: true},
		Purchase:            uiex.BillingPurchase{Checkout: true, Link: ptr("card")},
		Unavailable:         []string{},
	}
}

func TestMoney(t *testing.T) {
	for cents, want := range map[int]string{0: "$0.00", 62: "$0.62", 123456: "$1,234.56", 100000000: "$1,000,000.00", -958: "-$9.58"} {
		assert.Equal(t, want, money(cents))
	}
}

func TestOverview(t *testing.T) {
	h := harness{orgs: []orgState{{Status: "CURRENT", Card: true, Credit: 1000}}}
	h.uiex.GetBillingSummaryFunc = func(_ context.Context, slug string) (*uiex.BillingSummary, error) {
		assert.Equal(t, "acme", slug)

		return testSummary(), nil
	}

	r := h.run(t, runOverview, "", "--org", "personal")
	require.NoError(t, r.err)
	assert.Equal(t, []string{"personal"}, h.gqlSlugs)
	assert.Equal(t, `Organization:      acme
Billing status:    Current
Plan:              Pay As You Go Plan
Payment method:    Card on file
Purchased credit:  $10.00
Starter Credit:    $0.62 left, expires Dec 4, 2026
This month:        Nov 1 to Dec 1, 2026: usage $12.40, credit used $10.00, due $2.40
Spend alert:       $50.00 (not reached)
`, r.stdout)
}

func TestOverviewForMember(t *testing.T) {
	h := harness{orgs: []orgState{{Status: "CURRENT", Card: true, Credit: 1000, Role: "member"}}}
	summary := testSummary()
	summary.SpendAlertAvailable, summary.SpendAlert = false, nil
	h.uiex.GetBillingSummaryFunc = func(context.Context, string) (*uiex.BillingSummary, error) { return summary, nil }

	r := h.run(t, runOverview, "", "--org", "acme")
	require.NoError(t, r.err)
	assert.Contains(t, r.stdout, "This month:        Nov 1 to Dec 1, 2026: usage $12.40, credit used $10.00, due $2.40\n")
	assert.NotContains(t, r.stdout, "Spend alert")

	r = h.run(t, runOverview, "", "--org", "acme", "--json")
	require.NoError(t, r.err)
	got := decode(t, r.stdout)
	assert.Contains(t, got, "spend_alert")
	assert.Nil(t, got["spend_alert"])
	assert.Equal(t, []any{}, got["unavailable"])
}

func TestOverviewJSON(t *testing.T) {
	h := harness{orgs: []orgState{{Status: "PREPAID_CREDITS_EXHAUSTED", Credit: -5}}}
	h.uiex.GetBillingSummaryFunc = func(context.Context, string) (*uiex.BillingSummary, error) { return testSummary(), nil }

	r := h.run(t, runOverview, "", "--org", "acme", "--json")
	require.NoError(t, r.err)

	got := decode(t, r.stdout)
	assert.Equal(t, "acme", got["organization"])
	assert.Equal(t, "PREPAID_CREDITS_EXHAUSTED", got["billing_status"])
	assert.Equal(t, false, got["card_on_file"])
	assert.Equal(t, 0.0, got["purchased_credit_cents"], "a negative balance shows as 0")
	assert.Equal(t, "Pay As You Go Plan", got["plan"])
	assert.NotContains(t, got, "credits_total_cents")
	assert.Equal(t, 240.0, got["period"].(map[string]any)["total_cents"])
	assert.Equal(t, 5000.0, got["spend_alert"].(map[string]any)["amount_cents"])
	assert.Equal(t, []any{}, got["unavailable"])
}

func TestOverviewOutOfCredit(t *testing.T) {
	h := harness{orgs: []orgState{{Status: "PREPAID_CREDITS_EXHAUSTED"}}}
	summary := testSummary()
	summary.Purchase = uiex.BillingPurchase{Checkout: false, Link: ptr("prepaid")}
	h.uiex.GetBillingSummaryFunc = func(context.Context, string) (*uiex.BillingSummary, error) { return summary, nil }

	r := h.run(t, runOverview, "", "--org", "acme")
	require.NoError(t, r.err)
	assert.Contains(t, r.stdout, "Billing status:    Out of credit. Machines are stopped.\n")
	assert.Contains(t, r.stdout, "Payment method:    No card on file (prepaid)\n")
	assert.Contains(t, r.stdout, "Buy credit to start again: fly billing credits buy 10 -o acme --pay-with link\n")

	summary.Purchase = uiex.BillingPurchase{Checkout: true, Link: ptr("card")}
	h.orgs = []orgState{{Status: "PREPAID_CREDITS_EXHAUSTED"}}
	r = h.run(t, runOverview, "", "--org", "acme")
	require.NoError(t, r.err)
	assert.Contains(t, r.stdout, "Buy credit to start again: fly billing credits buy 25 -o acme\n", "Checkout takes 25 or more")

	h.orgs = []orgState{{Status: "PREPAID_CREDITS_EXHAUSTED", Role: "member"}}
	r = h.run(t, runOverview, "", "--org", "acme")
	require.NoError(t, r.err)
	assert.Contains(t, r.stdout, "Buy credit to start again: fly billing credits buy 10 -o acme --pay-with link\n", "Checkout is for admins")
}

func TestOverviewFreePlanCap(t *testing.T) {
	h := harness{orgs: []orgState{{Status: "CREDITS_EXHAUSTED"}}}
	h.uiex.GetBillingSummaryFunc = func(context.Context, string) (*uiex.BillingSummary, error) { return testSummary(), nil }

	r := h.run(t, runOverview, "", "--org", "acme")
	require.NoError(t, r.err)
	assert.Contains(t, r.stdout, "Payment method:    No card on file\n")
	assert.Contains(t, r.stdout, "Upgrade to Pay As You Go at https://fly.io/dashboard/acme/billing, or wait until the 1st.\n")
	assert.NotContains(t, r.stdout, "Buy credit", "credit doesn't lift a Free plan cap")
}

func TestOverviewSpendLimit(t *testing.T) {
	h := harness{orgs: []orgState{{Status: "SPEND_LIMIT_REACHED", Card: true}}}
	summary := testSummary()
	require.NoError(t, json.Unmarshal([]byte(`{"spend_limit": {"amount_cents": 10000, "stop": ["sprites"], "reached": true, "sprites_stopped": true}}`), summary))
	h.uiex.GetBillingSummaryFunc = func(context.Context, string) (*uiex.BillingSummary, error) { return summary, nil }

	r := h.run(t, runOverview, "", "--org", "acme")
	require.NoError(t, r.err)
	assert.Contains(t, r.stdout, "Billing status:    Spend limit reached. Sprites are stopped.\n")
	assert.Contains(t, r.stdout, "Spend alert:       $50.00 (not reached)\nSpend limit:       $100.00\n")
	assert.Contains(t, r.stdout, "\nTo start Sprites now, raise the limit above this month's usage (fly billing limit set <usd> -o acme) or remove it (fly billing limit remove -o acme).\n")

	r = h.run(t, runOverview, "", "--org", "acme", "--json")
	require.NoError(t, r.err)
	assert.Equal(t, map[string]any{"amount_cents": 10000.0, "stop": []any{"sprites"}, "reached": true, "sprites_stopped": true}, decode(t, r.stdout)["spend_limit"])

	for _, body := range []string{`{"spend_limit": null}`, `{"plan": "Pay As You Go Plan"}`} {
		summary = &uiex.BillingSummary{}
		require.NoError(t, json.Unmarshal([]byte(body), summary))
		r = h.run(t, runOverview, "", "--org", "acme")
		require.NoError(t, r.err)
		assert.NotContains(t, r.stdout, "Spend limit:", body)
	}
}

func TestShow(t *testing.T) {
	h := harness{orgs: []orgState{{Status: "CURRENT", Card: true, Credit: 1000}}}
	h.uiex.GetBillingSummaryFunc = func(context.Context, string) (*uiex.BillingSummary, error) { return testSummary(), nil }

	r := h.run(t, runOverview, "show", "--org", "acme")
	require.NoError(t, r.err)
	assert.Contains(t, r.stdout, "Plan:              Pay As You Go Plan\n")

	cmd, _, err := New().Find([]string{"show"})
	require.NoError(t, err)
	assert.Equal(t, "billing show", cmd.CommandPath())
}

func TestOverviewBilledByParent(t *testing.T) {
	h := harness{orgs: []orgState{{Status: "CURRENT", BilledByParent: true}}}
	h.uiex.GetBillingSummaryFunc = func(context.Context, string) (*uiex.BillingSummary, error) {
		t.Fatal("a billing child has no summary of its own")

		return nil, nil
	}

	r := h.run(t, runOverview, "", "--org", "acme")
	require.NoError(t, r.err)
	assert.Equal(t, "Organization:      acme\nBilling:           Billed through a parent organization. Run fly billing on the parent.\n", r.stdout)
}

func TestOverviewWithoutSummary(t *testing.T) {
	h := harness{orgs: []orgState{{Status: "CURRENT", Card: true, Credit: 1000}}}
	h.uiex.GetBillingSummaryFunc = func(context.Context, string) (*uiex.BillingSummary, error) {
		return nil, errors.New("boom")
	}

	r := h.run(t, runOverview, "", "--org", "acme")
	require.NoError(t, r.err)
	assert.Contains(t, r.stderr, "Couldn't get the plan, credits, usage and spend alert for acme: boom")
	assert.Contains(t, r.stdout, "Purchased credit:  $10.00\n")
	assert.NotContains(t, r.stdout, "Plan:")

	r = h.run(t, runOverview, "", "--org", "acme", "--json")
	require.NoError(t, r.err)
	got := decode(t, r.stdout)
	assert.Equal(t, []any{"summary"}, got["unavailable"])
	assert.Nil(t, got["credits"])
	assert.NotContains(t, got, "credits_total_cents")
}

func TestOverviewNamesWhatItCouldntGet(t *testing.T) {
	h := harness{orgs: []orgState{{Status: "CURRENT"}}}
	summary := testSummary()
	summary.Credits, summary.Period, summary.SpendAlert = nil, nil, nil
	summary.Unavailable = []string{"credits", "period", "spend_alert", "spend_limit"}
	h.uiex.GetBillingSummaryFunc = func(context.Context, string) (*uiex.BillingSummary, error) { return summary, nil }

	r := h.run(t, runOverview, "", "--org", "acme")
	require.NoError(t, r.err)
	assert.Contains(t, r.stdout, "Credits:           Not available right now\n")
	assert.NotContains(t, r.stdout, "Starter Credit")
	assert.Contains(t, r.stdout, "This month:        Not available right now\n")
	assert.Contains(t, r.stdout, "Spend alert:       Not available right now\n")
	assert.Contains(t, r.stdout, "Spend limit:       Not available right now\n")

	r = h.run(t, runOverview, "", "--org", "acme", "--json")
	require.NoError(t, r.err)
	got := decode(t, r.stdout)
	assert.Nil(t, got["credits"])
	assert.NotContains(t, got, "credits_total_cents")
}

func TestStatusText(t *testing.T) {
	assert.Equal(t, "Starter Credit ended: add a card or buy credit", statusText("TRIAL_ENDED"))
	assert.Equal(t, "Overdue invoices", statusText("DELINQUENT"))
	assert.Equal(t, "Out of credit. Machines are stopped.", statusText("CREDITS_EXHAUSTED"))
	assert.Equal(t, "Suspended", statusText("BILLING_SUSPENDED"))
	assert.Equal(t, "Spend limit reached. Sprites are stopped.", statusText("SPEND_LIMIT_REACHED"))
	assert.Equal(t, "SOMETHING_NEW", statusText("SOMETHING_NEW"))
}

func TestCredits(t *testing.T) {
	h := harness{}
	h.uiex.GetBillingSummaryFunc = func(context.Context, string) (*uiex.BillingSummary, error) { return testSummary(), nil }

	r := h.run(t, runCredits, "credits", "--org", "acme")
	require.NoError(t, r.err)
	for _, want := range []string{"Purchased credit", "$6.18", "$10.00", "Starter credit", "Dec 4, 2026", "Promotional credit", "Feb 1, 2027"} {
		assert.Contains(t, r.stdout, want)
	}
	assert.NotContains(t, r.stdout, "Total")
	assert.NotContains(t, r.stdout, "$31.80")

	r = h.run(t, runCredits, "credits", "--org", "acme", "--json")
	require.NoError(t, r.err)
	got := decode(t, r.stdout)
	assert.NotContains(t, got, "total_cents")
	assert.Len(t, got["credits"], 3)
	assert.Equal(t, "starter", got["credits"].([]any)[1].(map[string]any)["kind"])
}

func TestCreditsWithoutAGrantedAmount(t *testing.T) {
	h := harness{}
	h.uiex.GetBillingSummaryFunc = func(context.Context, string) (*uiex.BillingSummary, error) {
		return &uiex.BillingSummary{
			Credits: []uiex.BillingCredit{{Kind: "purchased", Name: "Purchased credit", RemainingCents: 1500}},
		}, nil
	}

	r := h.run(t, runCredits, "credits", "--org", "acme")
	require.NoError(t, r.err)
	assert.Regexp(t, `Purchased credit\s+│\s+\$15\.00\s+│\s+-\s+│`, r.stdout)

	r = h.run(t, runCredits, "credits", "--org", "acme", "--json")
	require.NoError(t, r.err)
	assert.Nil(t, decode(t, r.stdout)["credits"].([]any)[0].(map[string]any)["granted_cents"])
}

func TestCreditsRefusals(t *testing.T) {
	h := harness{orgs: []orgState{{Status: "CURRENT", BilledByParent: true}}}
	r := h.run(t, runCredits, "credits", "--org", "acme")
	assert.EqualError(t, r.err, "acme is billed through a parent organization. Manage billing on the parent")

	h = harness{}
	h.uiex.GetBillingSummaryFunc = func(context.Context, string) (*uiex.BillingSummary, error) {
		return &uiex.BillingSummary{Unavailable: []string{"credits"}}, nil
	}
	r = h.run(t, runCredits, "credits", "--org", "acme")
	assert.ErrorContains(t, r.err, "couldn't get the credits for acme right now")
}

func TestCreditsNone(t *testing.T) {
	h := harness{}
	h.uiex.GetBillingSummaryFunc = func(context.Context, string) (*uiex.BillingSummary, error) { return &uiex.BillingSummary{}, nil }

	r := h.run(t, runCredits, "credits", "--org", "acme")
	require.NoError(t, r.err)
	assert.Equal(t, "acme has no credit to spend. Buy some: fly billing credits buy <usd> -o acme\n", r.stdout)

	r = h.run(t, runCredits, "credits", "--org", "acme", "--json")
	require.NoError(t, r.err)
	assert.Equal(t, []any{}, decode(t, r.stdout)["credits"])
}

func TestCommandTree(t *testing.T) {
	root := New()
	for path, flags := range map[string][]string{
		"":             {"org", "json"},
		"show":         {"org", "json"},
		"credits":      {"org", "json"},
		"credits buy":  {"org", "json", "yes", "pay-with", "spt", "no-wait"},
		"alert":        {"org", "json"},
		"alert set":    {"org", "json"},
		"alert remove": {"org", "json", "yes"},
		"limit":        {"org", "json"},
		"limit set":    {"org", "json", "yes", "stop"},
		"limit remove": {"org", "json", "yes"},
		"usage":        {"org", "json", "by", "from", "to"},
	} {
		cmd, _, err := root.Find(strings.Fields(path))
		require.NoError(t, err, path)
		assert.Equal(t, strings.Fields("billing "+path), strings.Fields(cmd.CommandPath()), path)
		for _, name := range flags {
			assert.NotNil(t, cmd.Flags().Lookup(name), fmt.Sprintf("%s --%s", path, name))
		}
	}
}
