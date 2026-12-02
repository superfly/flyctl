package billing

import (
	"context"
	"testing"
	"time"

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

	r = h.run(t, runAlertClear, "alert clear", "--org", "acme", "--yes")
	require.NoError(t, r.err)
	assert.True(t, cleared)
	assert.Equal(t, "Spend alert removed for acme.\n", r.stdout)

	r = h.run(t, runAlertClear, "alert clear", "--org", "acme", "--yes", "--json")
	require.NoError(t, r.err)
	assert.JSONEq(t, `{"organization":"acme","spend_alert":null}`, r.stdout)
}

func TestUsageByProduct(t *testing.T) {
	h := harness{}
	h.uiex.GetUpcomingInvoiceFunc = func(_ context.Context, slug string) (*uiex.UpcomingInvoice, error) {
		assert.Equal(t, "acme", slug)

		return &uiex.UpcomingInvoice{
			Organization: "acme",
			PeriodStart:  *at("2026-11-01T00:00:00Z"),
			PeriodEnd:    *at("2026-12-01T00:00:00Z"),
			LineItems: []uiex.InvoiceLineItem{
				{Name: "Machines", Type: "usage", Quantity: ptr(1412.5), TotalCents: 283},
				{Name: "Dedicated IPv4", Type: "usage", Quantity: ptr(1.0), TotalCents: 200},
			},
			UsageCents: 483, CreditUsedCents: 483, TotalCents: 0,
		}, nil
	}

	r := h.run(t, runUsage, "usage", "--org", "acme")
	require.NoError(t, r.err)
	assert.Contains(t, r.stdout, "Period: Nov 1 to Dec 1, 2026 (so far)\n")
	for _, want := range []string{"Machines", "$2.83", "Dedicated IPv4", "$2.00", "Usage", "$4.83", "Credit used", "-$4.83", "Invoice so far", "$0.00"} {
		assert.Contains(t, r.stdout, want)
	}
	assert.NotContains(t, r.stdout, "1412", "raw quantities have no unit")
	assert.NotContains(t, r.stdout, "Quantity")

	r = h.run(t, runUsage, "usage", "--org", "acme", "--json")
	require.NoError(t, r.err)
	got := decode(t, r.stdout)
	assert.Equal(t, 483.0, got["credit_used_cents"])
	assert.Len(t, got["line_items"], 2)
	assert.Equal(t, 1412.5, got["line_items"].([]any)[0].(map[string]any)["quantity"])
}

func TestUsageFlags(t *testing.T) {
	h := harness{}

	r := h.run(t, runUsage, "usage", "--org", "acme", "--from", "2026-11-01")
	assert.EqualError(t, r.err, "--from and --to go with --by app or sprite; --by product shows this billing period")

	r = h.run(t, runUsage, "usage", "--org", "acme", "--by", "region")
	assert.EqualError(t, r.err, `--by is product, app or sprite, not "region"`)

	r = h.run(t, runUsage, "usage", "--org", "acme", "--by", "app", "--from", "2026-10-01", "--to", "2026-11-30")
	assert.EqualError(t, r.err, "--by app covers 35 days at most")

	r = h.run(t, runUsage, "usage", "--org", "acme", "--by", "sprite", "--from", "2026-10-01", "--to", "2026-11-30")
	assert.EqualError(t, r.err, "--by sprite covers 35 days at most")

	r = h.run(t, runUsage, "usage", "--org", "acme", "--by", "app", "--from", "2026-11-30", "--to", "2026-11-01")
	assert.EqualError(t, r.err, "--to must not be before --from")

	r = h.run(t, runUsage, "usage", "--org", "acme", "--by", "app", "--from", "Nov 1")
	assert.EqualError(t, r.err, "--from must be a date like 2026-11-01")
}

func TestUsageByApp(t *testing.T) {
	calls := 0
	h := harness{}
	h.uiex.GetBillingUsageFunc = func(_ context.Context, slug string, start, end time.Time, groupBy string) (*uiex.BillingUsage, time.Duration, error) {
		calls++
		assert.Equal(t, "acme", slug)
		assert.Equal(t, "app", groupBy)
		assert.Equal(t, "2026-11-01", start.Format(time.DateOnly))
		assert.Equal(t, "2026-11-30", end.Format(time.DateOnly))

		if calls == 1 {
			return nil, time.Millisecond, nil
		}

		return &uiex.BillingUsage{UsageLines: uiex.UsageLines[uiex.BillingUsageLine]{Lines: []uiex.BillingUsageLine{
			appLine("web", "Machines", 400.4),
			appLine("web", "Volumes", 210),
			appLine("worker", "Machines", 288),
			usageLine("IPv4", 60),
			appLine("idle", "Nothing", 0.2),
		}}}, 0, nil
	}

	r := h.run(t, runUsage, "usage", "--org", "acme", "--by", "app", "--from", "2026-11-01", "--to", "2026-11-30", "--json")
	require.NoError(t, r.err)
	assert.Equal(t, 2, calls)
	assert.Contains(t, r.stderr, "Loading cost data…")
	assert.JSONEq(t, `{
		"organization": "acme", "from": "2026-11-01", "to": "2026-11-30",
		"apps": [{"organization":"acme","app":"web","total_cents":610},{"organization":"acme","app":"worker","total_cents":288}],
		"sprites_cents": 0,
		"not_in_app_cents": 60,
		"total_cents": 959
	}`, withoutLines(t, r.stdout))

	calls = 0
	r = h.run(t, runUsage, "usage", "--org", "acme", "--by", "app", "--from", "2026-11-01", "--to", "2026-11-30")
	require.NoError(t, r.err)
	assert.Contains(t, r.stdout, "Period: Nov 1 to Nov 30, 2026 (costs before credits)\n")
	for _, want := range []string{"web", "$6.10", "worker", "$2.88", "Not in an app", "$0.60", "Total", "$9.59"} {
		assert.Contains(t, r.stdout, want)
	}
}

func TestUsageBySprite(t *testing.T) {
	h := harness{}
	h.uiex.GetBillingUsageFunc = func(_ context.Context, _ string, _, _ time.Time, groupBy string) (*uiex.BillingUsage, time.Duration, error) {
		assert.Equal(t, "sprite", groupBy)

		return &uiex.BillingUsage{UsageLines: uiex.UsageLines[uiex.BillingUsageLine]{Lines: []uiex.BillingUsageLine{
			spriteLine("dev", "Sprites CPU", 120.4),
			spriteLine("dev", "Sprites Reserved RAM", 30),
			spriteLine("ci", "Sprites CPU", 210),
		}}}, 0, nil
	}

	r := h.run(t, runUsage, "usage", "--org", "acme", "--by", "sprite", "--from", "2026-11-01", "--to", "2026-11-30", "--json")
	require.NoError(t, r.err)
	assert.JSONEq(t, `{
		"organization": "acme", "from": "2026-11-01", "to": "2026-11-30",
		"sprites": [
			{"organization":"acme","sprite":"ci","cpu_cents":210,"ram_cents":0,"storage_cents":0,"total_cents":210},
			{"organization":"acme","sprite":"dev","cpu_cents":120,"ram_cents":30,"storage_cents":0,"total_cents":150}
		],
		"shared_cents": 0,
		"total_cents": 360
	}`, withoutLines(t, r.stdout))

	r = h.run(t, runUsage, "usage", "--org", "acme", "--by", "sprite", "--from", "2026-11-01", "--to", "2026-11-30")
	require.NoError(t, r.err)
	assert.Regexp(t, `SPRITE\s+│\s+CPU\s+│\s+RAM\s+│\s+STORAGE\s+│\s+TOTAL`, r.stdout)
	for _, want := range []string{"ci", "$2.10", "dev", "$1.50", "Sprites total", "$3.60"} {
		assert.Contains(t, r.stdout, want)
	}
}

func TestUsageByAppGivesUp(t *testing.T) {
	defer func(d time.Duration) { costsWait = d }(costsWait)
	costsWait = 0

	h := harness{}
	h.uiex.GetBillingUsageFunc = func(context.Context, string, time.Time, time.Time, string) (*uiex.BillingUsage, time.Duration, error) {
		return nil, 5 * time.Second, nil
	}

	r := h.run(t, runUsage, "usage", "--org", "acme", "--by", "app")
	assert.EqualError(t, r.err, "Fly.io is still gathering the cost data. Try again in a few minutes")
}
