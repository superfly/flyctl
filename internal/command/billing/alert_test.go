package billing

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/uiex"
)

func TestAlert(t *testing.T) {
	h := harness{}
	h.uiex.GetSpendAlertFunc = func(_ context.Context, slug string) (*uiex.SpendAlert, error) {
		assert.Equal(t, "acme", slug)

		return &uiex.SpendAlert{AmountCents: 5000, ApproachingCents: 4500, ApproachingReached: true}, nil
	}

	r := h.run(t, runAlert, "alert", "--org", "acme")
	require.NoError(t, r.err)
	assert.Equal(t, `Spend alert:  $50.00
Emails:       at $45.00 (90%) and $50.00 of this month's invoice, after credits
To:           acme's admins and billing email
This month:   $45.00 reached, $50.00 not reached
`, r.stdout)

	r = h.run(t, runAlert, "alert", "--org", "acme", "--json")
	require.NoError(t, r.err)
	assert.JSONEq(t, `{"organization":"acme","spend_alert":{"amount_cents":5000,"approaching_cents":4500,"reached":false,"approaching_reached":true}}`, r.stdout)
}

func TestAlertNone(t *testing.T) {
	h := harness{}

	r := h.run(t, runAlert, "alert", "--org", "acme")
	require.NoError(t, r.err)
	assert.Equal(t, "acme has no spend alert. Set one: fly billing alert set <usd> -o acme\n", r.stdout)

	r = h.run(t, runAlert, "alert", "--org", "acme", "--json")
	require.NoError(t, r.err)
	assert.JSONEq(t, `{"organization":"acme","spend_alert":null}`, r.stdout)
}

func TestAlertSet(t *testing.T) {
	h := harness{}
	h.uiex.SetSpendAlertFunc = func(_ context.Context, slug string, cents int) (*uiex.SpendAlert, error) {
		assert.Equal(t, "acme", slug)
		assert.Equal(t, 5000, cents)

		return &uiex.SpendAlert{AmountCents: 5000, ApproachingCents: 4500}, nil
	}

	r := h.run(t, runAlertSet, "alert set", "50", "--org", "acme")
	require.NoError(t, r.err)
	assert.Contains(t, r.stdout, "Spend alert set to $50.00. We email acme's admins and billing email at $45.00 and at $50.00 of this month's invoice, after credits.\n")

	r = h.run(t, runAlertSet, "alert set", "50", "--org", "acme", "--json")
	require.NoError(t, r.err)
	assert.Equal(t, 5000.0, decode(t, r.stdout)["spend_alert"].(map[string]any)["amount_cents"])
}

func TestAlertSetRefusesBadAmounts(t *testing.T) {
	h := harness{}
	h.uiex.SetSpendAlertFunc = func(context.Context, string, int) (*uiex.SpendAlert, error) {
		t.Fatal("no request for a bad amount")

		return nil, nil
	}

	for _, amount := range []string{"0", "1000001", "12.50", "fifty"} {
		r := h.run(t, runAlertSet, "alert set", amount, "--org", "acme")
		assert.EqualError(t, r.err, "the spend alert is a whole number of dollars from 1 to 1,000,000", amount)
	}
}

func TestAlertShowsTheServersRefusal(t *testing.T) {
	h := harness{}
	h.uiex.GetSpendAlertFunc = func(context.Context, string) (*uiex.SpendAlert, error) {
		return nil, &uiex.BillingError{StatusCode: 403, Message: "Only admins of acme can see its spend alert. Use an admin's login (fly auth login) or a token an admin made."}
	}

	r := h.run(t, runAlert, "alert", "--org", "acme")
	assert.EqualError(t, r.err, "Only admins of acme can see its spend alert. Use an admin's login (fly auth login) or a token an admin made.")
	assert.Empty(t, r.stdout)

	cmd, _, err := New().Find([]string{"alert"})
	require.NoError(t, err)
	assert.Contains(t, cmd.Long, "Org admins only.")
}

func TestAlertSetShowsTheServersRefusal(t *testing.T) {
	h := harness{}
	h.uiex.SetSpendAlertFunc = func(context.Context, string, int) (*uiex.SpendAlert, error) {
		return nil, &uiex.BillingError{StatusCode: 403, Message: "Only admins of acme can change its spend alert."}
	}

	r := h.run(t, runAlertSet, "alert set", "50", "--org", "acme")
	assert.EqualError(t, r.err, "Only admins of acme can change its spend alert.")
}

func TestAlertClear(t *testing.T) {
	cleared := false
	h := harness{}
	h.uiex.ClearSpendAlertFunc = func(_ context.Context, slug string) error {
		assert.Equal(t, "acme", slug)
		cleared = true

		return nil
	}

	r := h.run(t, runAlertClear, "alert clear", "--org", "acme")
	assert.EqualError(t, r.err, "yes flag must be specified when not running interactively")
	assert.False(t, cleared)

	r = h.run(t, runAlertClear, "alert remove", "--org", "acme", "--yes")
	require.NoError(t, r.err)
	assert.True(t, cleared)
	assert.Equal(t, "Spend alert removed for acme.\n", r.stdout)

	r = h.run(t, runAlertClear, "alert clear", "--org", "acme", "--yes", "--json")
	require.NoError(t, r.err)
	assert.JSONEq(t, `{"organization":"acme","spend_alert":null}`, r.stdout)

	for _, name := range []string{"remove", "clear"} {
		cmd, _, err := New().Find([]string{"alert", name})
		require.NoError(t, err)
		assert.Equal(t, "remove", cmd.Name(), name)
	}
}
