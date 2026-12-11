package billing

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/uiex"
)

func TestLimit(t *testing.T) {
	limit := &uiex.SpendLimit{AmountCents: 5000, Stop: []string{"sprites"}}
	h := harness{}
	h.uiex.GetSpendLimitFunc = func(_ context.Context, slug string) (*uiex.SpendLimit, error) {
		assert.Equal(t, "acme", slug)

		return limit, nil
	}

	r := h.run(t, runLimit, "limit", "--org", "acme")
	require.NoError(t, r.err)
	assert.Equal(t, `Spend limit:  $50.00
Stops:        Sprites, when this month's usage before credits reaches $50.00
This month:   not reached
`, r.stdout)

	limit.Reached, limit.SpritesStopped = true, true
	r = h.run(t, runLimit, "limit", "--org", "acme")
	require.NoError(t, r.err)
	assert.Contains(t, r.stdout, "This month:   reached, Sprites stopped\n")

	r = h.run(t, runLimit, "limit", "--org", "acme", "--json")
	require.NoError(t, r.err)
	assert.JSONEq(t, `{"organization":"acme","spend_limit":{"amount_cents":5000,"stop":["sprites"],"reached":true,"sprites_stopped":true}}`, r.stdout)

	cmd, _, err := New().Find([]string{"limit"})
	require.NoError(t, err)
	assert.Contains(t, cmd.Long, "Machines and Postgres keep running. Org admins only.")
}

func TestLimitNone(t *testing.T) {
	h := harness{}

	r := h.run(t, runLimit, "limit", "--org", "acme")
	require.NoError(t, r.err)
	assert.Equal(t, "acme has no spend limit. Set one: fly billing limit set <usd> -o acme\n", r.stdout)

	r = h.run(t, runLimit, "limit", "--org", "acme", "--json")
	require.NoError(t, r.err)
	assert.JSONEq(t, `{"organization":"acme","spend_limit":null}`, r.stdout)
}

func TestLimitSet(t *testing.T) {
	var stops [][]string
	h := harness{}
	h.uiex.SetSpendLimitFunc = func(_ context.Context, slug string, cents int, stop []string) (*uiex.SpendLimit, error) {
		assert.Equal(t, "acme", slug)
		assert.Equal(t, 5000, cents)
		stops = append(stops, stop)

		return &uiex.SpendLimit{AmountCents: cents, Stop: stop}, nil
	}

	r := h.run(t, runLimitSet, "limit set", "50", "--org", "acme")
	require.NoError(t, r.err)
	assert.Equal(t, "Spend limit set to $50.00 for acme. Sprites are stopped while this month's usage before credits is $50.00 or more. Machines and Postgres keep running.\n", r.stdout)

	r = h.run(t, runLimitSet, "limit set", "50", "--org", "acme", "--stop", "machines", "--json")
	require.NoError(t, r.err)
	assert.JSONEq(t, `{"organization":"acme","spend_limit":{"amount_cents":5000,"stop":["machines"],"reached":false,"sprites_stopped":false}}`, r.stdout)
	assert.Equal(t, [][]string{{"sprites"}, {"machines"}}, stops)

	for _, amount := range []string{"0", "1000001", "12.50", "fifty"} {
		r = h.run(t, runLimitSet, "limit set", amount, "--org", "acme")
		assert.EqualError(t, r.err, "the spend limit is a whole number of dollars from 1 to 1,000,000", amount)
	}
	assert.Len(t, stops, 2)
}

func TestLimitSetAsksWhenTheBillIsPastIt(t *testing.T) {
	set := 0
	summary := testSummary()
	h := harness{}
	h.uiex.GetBillingSummaryFunc = func(context.Context, string) (*uiex.BillingSummary, error) { return summary, nil }
	h.uiex.SetSpendLimitFunc = func(_ context.Context, _ string, cents int, stop []string) (*uiex.SpendLimit, error) {
		set++

		return &uiex.SpendLimit{AmountCents: cents, Stop: stop}, nil
	}
	summary.Period.UsageCents, summary.Period.CreditUsedCents, summary.Period.TotalCents = 5000, 5000, 0

	r := h.run(t, runLimitSet, "limit set", "50", "--org", "acme")
	assert.EqualError(t, r.err, "This month's usage is already $50.00, so a $50.00 limit stops Sprites now. Pass --yes to set it anyway.")
	assert.Equal(t, 0, set)

	r = h.run(t, runLimitSet, "limit set", "50", "--org", "acme", "--yes")
	require.NoError(t, r.err)
	assert.Equal(t, 1, set)

	r = h.run(t, runLimitSet, "limit set", "40", "--org", "acme")
	assert.EqualError(t, r.err, "This month's usage is already $50.00, so a $40.00 limit stops Sprites now. Pass --yes to set it anyway.")

	r = h.run(t, runLimitSet, "limit set", "51", "--org", "acme")
	require.NoError(t, r.err, "a limit above the bill needs no question")

	summary.SpendLimit = &uiex.SpendLimit{SpritesStopped: true}
	r = h.run(t, runLimitSet, "limit set", "40", "--org", "acme")
	require.NoError(t, r.err, "Sprites already stopped need no question")

	h.uiex.GetBillingSummaryFunc = func(context.Context, string) (*uiex.BillingSummary, error) {
		return nil, &uiex.BillingError{StatusCode: 503, Message: "down"}
	}
	r = h.run(t, runLimitSet, "limit set", "40", "--org", "acme")
	require.NoError(t, r.err, "an unread bill needs no question")
	assert.Equal(t, 4, set)
}

func TestLimitShowsTheServersRefusal(t *testing.T) {
	h := harness{}
	h.uiex.GetSpendLimitFunc = func(context.Context, string) (*uiex.SpendLimit, error) {
		return nil, &uiex.BillingError{StatusCode: 404, Message: "The org can't have a spend limit."}
	}
	h.uiex.SetSpendLimitFunc = func(context.Context, string, int, []string) (*uiex.SpendLimit, error) {
		return nil, &uiex.BillingError{StatusCode: 422, Message: "Only Sprites can stop at a spend limit for now."}
	}

	r := h.run(t, runLimit, "limit", "--org", "acme")
	assert.EqualError(t, r.err, "The org can't have a spend limit.")

	r = h.run(t, runLimitSet, "limit set", "50", "--org", "acme", "--stop", "machines", "--yes")
	assert.EqualError(t, r.err, "Only Sprites can stop at a spend limit for now.")
	assert.Empty(t, r.stdout)
}

func TestLimitRemove(t *testing.T) {
	removed := 0
	h := harness{}
	h.uiex.RemoveSpendLimitFunc = func(_ context.Context, slug string) error {
		assert.Equal(t, "acme", slug)
		removed++

		return nil
	}

	r := h.run(t, runLimitRemove, "limit remove", "--org", "acme")
	assert.EqualError(t, r.err, "yes flag must be specified when not running interactively")
	assert.Equal(t, 0, removed)

	r = h.run(t, runLimitRemove, "limit remove", "--org", "acme", "--yes")
	require.NoError(t, r.err)
	assert.Equal(t, "Spend limit removed for acme. Sprites the limit stopped can start again.\n", r.stdout)

	r = h.run(t, runLimitRemove, "limit clear", "--org", "acme", "--yes", "--json")
	require.NoError(t, r.err)
	assert.JSONEq(t, `{"organization":"acme","spend_limit":null}`, r.stdout)
	assert.Equal(t, 2, removed)
}
