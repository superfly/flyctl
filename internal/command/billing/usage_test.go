package billing

import (
	"context"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/uiex"
)

func costsHarness(t *testing.T, wantGroupBy string, items ...uiex.BillingCostItem) *harness {
	h := &harness{}
	h.uiex.GetBillingCostsFunc = func(_ context.Context, slug string, _, _ time.Time, groupBy string) (*uiex.BillingCosts, time.Duration, error) {
		assert.Equal(t, "acme", slug)
		assert.Equal(t, wantGroupBy, groupBy)

		return &uiex.BillingCosts{LineItems: items}, 0, nil
	}

	return h
}

func spriteLine(sprite, product string, total float64) uiex.BillingCostItem {
	return uiex.BillingCostItem{Name: product, Total: total, SpriteInfo: &uiex.BillingCostSprite{Name: sprite}}
}

func sharedLine(product string, total float64) uiex.BillingCostItem {
	return uiex.BillingCostItem{Name: product, Total: total, SpriteInfo: &uiex.BillingCostSprite{Shared: true}}
}

func appLine(app, product string, total float64) uiex.BillingCostItem {
	return uiex.BillingCostItem{Name: product, Total: total, AppInfo: &uiex.BillingCostApp{Name: app}}
}

var spriteCosts = []uiex.BillingCostItem{
	spriteLine("dt-sprite-cost", "Sprites: CPU", 4.805148416550453),
	spriteLine("dt-sprite-cost", "Sprites: RAM", 1.3125003864549913),
	spriteLine("dt-sprite-cost", "Sprites: Hot Storage", 0.02242223352970943),
	spriteLine("dev", "Sprites CPU (CPU-hours)", 120.4),
	spriteLine("dev", "Sprites Reserved RAM (GiB-hours)", 30.2),
	spriteLine("dev", "Sprites Cold Storage (GiB-hours)", 2.6),
	spriteLine("dev", "Sprites Storage Egress (GiB)", 1.0),
	spriteLine("dev", "Sprites Network Egress (GiB)", 0.6),
	spriteLine("idle", "Sprites: CPU", 0.3),
	sharedLine("Sprites Storage Egress (GiB)", 12.5),
	sharedLine("Sprites Storage Writes (per 1,000 requests)", 0.25),
	{Name: "Machines", Total: 2.0},
}

var trailingSpaces = regexp.MustCompile(`(?m) +$`)

func trimLines(s string) string { return trailingSpaces.ReplaceAllString(s, "") }

var dec2 = []string{"--org", "personal", "--from", "2026-12-02", "--to", "2026-12-02"}

func TestUsageBySpriteColumns(t *testing.T) {
	h := costsHarness(t, "sprite", spriteCosts...)

	r := h.run(t, runUsage, "usage", append(dec2, "--by", "sprite")...)
	require.NoError(t, r.err)
	assert.Equal(t, `Period: Dec 2 to Dec 2, 2026 (costs before credits)
 SPRITE         │ CPU   │ RAM   │ STORAGE │ TOTAL
 dev            │ $1.20 │ $0.30 │ $0.04   │ $1.55
 dt-sprite-cost │ $0.05 │ $0.01 │ $0.00   │ $0.06
 Shared         │ $0.00 │ $0.00 │ $0.13   │ $0.13
 Sprites total  │ $1.26 │ $0.32 │ $0.16   │ $1.74

Other costs: fly billing usage --by app -o acme --from 2026-12-02 --to 2026-12-02
`, trimLines(r.stdout))
}

func TestUsageBySpriteColumnsJSON(t *testing.T) {
	h := costsHarness(t, "sprite", spriteCosts...)

	r := h.run(t, runUsage, "usage", append(dec2, "--by", "sprite", "--json")...)
	require.NoError(t, r.err)
	assert.JSONEq(t, `{
		"organization": "acme", "from": "2026-12-02", "to": "2026-12-02",
		"sprites": [
			{"sprite": "dev", "cpu_cents": 120, "ram_cents": 30, "storage_cents": 4, "total_cents": 155},
			{"sprite": "dt-sprite-cost", "cpu_cents": 5, "ram_cents": 1, "storage_cents": 0, "total_cents": 6}
		],
		"shared_cents": 13,
		"total_cents": 174
	}`, r.stdout)
}

func TestUsageBySpriteHidesSharedWhenZero(t *testing.T) {
	items := append(spriteCosts[:3:3], sharedLine("Sprites Storage Writes (per 1,000 requests)", 0.4))
	h := costsHarness(t, "sprite", items...)

	r := h.run(t, runUsage, "usage", append(dec2, "--by", "sprite")...)
	require.NoError(t, r.err)
	assert.NotContains(t, r.stdout, "Shared")
	assert.Contains(t, trimLines(r.stdout), " Sprites total  │ $0.05 │ $0.01 │ $0.00   │ $0.07\n")
}

func TestUsageBySpriteSkipsLinesWithNoSprite(t *testing.T) {
	items := append(spriteCosts[:3:3],
		uiex.BillingCostItem{Name: "Sprites: CPU", Total: 50.0, SpriteInfo: &uiex.BillingCostSprite{}},
		uiex.BillingCostItem{Name: "Sprites: CPU", Total: 70.0},
	)
	h := costsHarness(t, "sprite", items...)

	r := h.run(t, runUsage, "usage", append(dec2, "--by", "sprite", "--json")...)
	require.NoError(t, r.err)
	got := decode(t, r.stdout)
	assert.Equal(t, 6.0, got["total_cents"])
	assert.Len(t, got["sprites"], 1)
}

var appCosts = []uiex.BillingCostItem{
	{Name: "Sprites: CPU", Total: 4.821130633869897},
	{Name: "Sprites: RAM", Total: 1.3170577295661892},
	{Name: "Sprites: Hot Storage", Total: 0.02247140129392994},
	appLine("web", "Machines Shared CPU 1x (sjc)", 109.00315),
	appLine("web", "Bandwidth: Egress (ord)", 6.4e-08),
	appLine("api", "Machines Shared CPU 1x (sjc)", 55.5),
	appLine("idle", "Machines Shared CPU 1x (sjc)", 0.2),
	{Name: "Dedicated IPv4", Total: 200.0},
	{Name: "Sprites CPU (CPU-hours)", Total: 3.0},
}

func TestUsageByAppRows(t *testing.T) {
	h := costsHarness(t, "app", appCosts...)

	r := h.run(t, runUsage, "usage", append(dec2, "--by", "app")...)
	require.NoError(t, r.err)
	assert.Equal(t, `Period: Dec 2 to Dec 2, 2026 (costs before credits)
 APP           │ AMOUNT
 web           │ $1.09
 api           │ $0.56
 Sprites       │ $0.09
 Not in an app │ $2.00
 Total         │ $3.74

`, trimLines(r.stdout))
}

func TestUsageByAppRowsJSON(t *testing.T) {
	h := costsHarness(t, "app", appCosts...)

	r := h.run(t, runUsage, "usage", append(dec2, "--by", "app", "--json")...)
	require.NoError(t, r.err)
	assert.JSONEq(t, `{
		"organization": "acme", "from": "2026-12-02", "to": "2026-12-02",
		"apps": [{"app": "web", "total_cents": 109}, {"app": "api", "total_cents": 56}],
		"sprites_cents": 9,
		"not_in_app_cents": 200,
		"total_cents": 374
	}`, r.stdout)
}

func TestUsageByAppHidesZeroRows(t *testing.T) {
	items := append(appCosts[3:6:6], uiex.BillingCostItem{Name: "Sprites: CPU", Total: 0.3}, uiex.BillingCostItem{Name: "IPv4", Total: 0.2})
	h := costsHarness(t, "app", items...)

	r := h.run(t, runUsage, "usage", append(dec2, "--by", "app")...)
	require.NoError(t, r.err)
	assert.Equal(t, `Period: Dec 2 to Dec 2, 2026 (costs before credits)
 APP   │ AMOUNT
 web   │ $1.09
 api   │ $0.56
 Total │ $1.65

`, trimLines(r.stdout))
}
