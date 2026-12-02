package billing

import (
	"context"
	"encoding/json"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/uiex"
)

func usageHarness(t *testing.T, wantGroupBy string, lines ...uiex.BillingUsageLine) *harness {
	h := &harness{}
	h.uiex.GetBillingUsageFunc = func(_ context.Context, slug string, _, _ time.Time, groupBy string) (*uiex.BillingUsage, time.Duration, error) {
		assert.Equal(t, "acme", slug)
		assert.Equal(t, wantGroupBy, groupBy)

		return &uiex.BillingUsage{UsageLines: uiex.UsageLines[uiex.BillingUsageLine]{Lines: lines}}, 0, nil
	}

	return h
}

func usageLine(product string, cents float64) uiex.BillingUsageLine {
	return uiex.BillingUsageLine{Organization: ptr("acme"), Product: product, CostCents: cents}
}

func spriteLine(sprite, product string, cents float64) uiex.BillingUsageLine {
	line := usageLine(product, cents)
	line.Sprite = &sprite
	return line
}

func sharedLine(product string, cents float64) uiex.BillingUsageLine {
	return usageLine(product, cents)
}

func appLine(app, product string, cents float64) uiex.BillingUsageLine {
	line := usageLine(product, cents)
	line.App = &app
	return line
}

func withoutLines(t *testing.T, stdout string) string {
	t.Helper()
	got := decode(t, stdout)
	delete(got, "usage")
	out, err := json.Marshal(got)
	require.NoError(t, err)

	return string(out)
}

var spriteCosts = []uiex.BillingUsageLine{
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
}

var trailingSpaces = regexp.MustCompile(`(?m) +$`)

func trimLines(s string) string { return trailingSpaces.ReplaceAllString(s, "") }

var dec2 = []string{"--org", "personal", "--from", "2026-12-02", "--to", "2026-12-02"}

func TestUsageBySpriteColumns(t *testing.T) {
	h := usageHarness(t, "sprite", spriteCosts...)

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
	h := usageHarness(t, "sprite", spriteCosts...)

	r := h.run(t, runUsage, "usage", append(dec2, "--by", "sprite", "--json")...)
	require.NoError(t, r.err)
	assert.Len(t, decode(t, r.stdout)["usage"], len(spriteCosts))
	assert.JSONEq(t, `{
		"organization": "acme", "from": "2026-12-02", "to": "2026-12-02",
		"sprites": [
			{"organization": "acme", "sprite": "dev", "cpu_cents": 120, "ram_cents": 30, "storage_cents": 4, "total_cents": 155},
			{"organization": "acme", "sprite": "dt-sprite-cost", "cpu_cents": 5, "ram_cents": 1, "storage_cents": 0, "total_cents": 6}
		],
		"shared_cents": 13,
		"total_cents": 174
	}`, withoutLines(t, r.stdout))
}

func TestUsageBySpriteJSONLines(t *testing.T) {
	cpu := spriteLine("dt-sprite-cost", "Sprites: CPU", 4.8051)
	cpu.Quantity, cpu.Unit = ptr(1.2481), ptr("CPU-hours")
	shared := sharedLine("Sprites Storage Egress", 0.5)
	shared.Quantity = ptr(2.0)
	h := usageHarness(t, "sprite", cpu, shared)

	r := h.run(t, runUsage, "usage", append(dec2, "--by", "sprite", "--json")...)
	require.NoError(t, r.err)
	assert.JSONEq(t, `{
		"organization": "acme", "from": "2026-12-02", "to": "2026-12-02",
		"sprites": [{"organization": "acme", "sprite": "dt-sprite-cost", "cpu_cents": 5, "ram_cents": 0, "storage_cents": 0, "total_cents": 5}],
		"shared_cents": 1,
		"total_cents": 5,
		"usage": [
			{"organization": "acme", "sprite": "dt-sprite-cost", "product": "Sprites: CPU", "quantity": 1.2481, "unit": "CPU-hours", "cost_cents": 4.8051},
			{"organization": "acme", "sprite": null, "product": "Sprites Storage Egress", "quantity": 2, "unit": null, "cost_cents": 0.5}
		]
	}`, r.stdout)
}

func TestUsageBySpriteHidesSharedWhenZero(t *testing.T) {
	items := append(spriteCosts[:3:3], sharedLine("Sprites Storage Writes (per 1,000 requests)", 0.4))
	h := usageHarness(t, "sprite", items...)

	r := h.run(t, runUsage, "usage", append(dec2, "--by", "sprite")...)
	require.NoError(t, r.err)
	assert.NotContains(t, r.stdout, "Shared")
	assert.Contains(t, trimLines(r.stdout), " Sprites total  │ $0.05 │ $0.01 │ $0.00   │ $0.07\n")
}

func TestUsageBySpriteSkipsLinesWithNoSpriteName(t *testing.T) {
	items := append(spriteCosts[:3:3], spriteLine("", "Sprites: CPU", 50.0))
	h := usageHarness(t, "sprite", items...)

	r := h.run(t, runUsage, "usage", append(dec2, "--by", "sprite", "--json")...)
	require.NoError(t, r.err)
	got := decode(t, r.stdout)
	assert.Equal(t, 6.0, got["total_cents"])
	assert.Len(t, got["sprites"], 1)
	assert.Len(t, got["usage"], 3)
}

var appCosts = []uiex.BillingUsageLine{
	usageLine("Sprites: CPU", 4.821130633869897),
	usageLine("Sprites: RAM", 1.3170577295661892),
	usageLine("Sprites: Hot Storage", 0.02247140129392994),
	appLine("web", "Machines Shared CPU 1x (sjc)", 109.00315),
	appLine("web", "Bandwidth: Egress (ord)", 6.4e-08),
	appLine("api", "Machines Shared CPU 1x (sjc)", 55.5),
	appLine("idle", "Machines Shared CPU 1x (sjc)", 0.2),
	usageLine("Dedicated IPv4", 200.0),
	usageLine("Sprites CPU (CPU-hours)", 3.0),
}

func TestUsageByAppRows(t *testing.T) {
	h := usageHarness(t, "app", appCosts...)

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
	h := usageHarness(t, "app", appCosts...)

	r := h.run(t, runUsage, "usage", append(dec2, "--by", "app", "--json")...)
	require.NoError(t, r.err)
	assert.JSONEq(t, `{
		"organization": "acme", "from": "2026-12-02", "to": "2026-12-02",
		"apps": [{"organization": "acme", "app": "web", "total_cents": 109}, {"organization": "acme", "app": "api", "total_cents": 56}],
		"sprites_cents": 9,
		"not_in_app_cents": 200,
		"total_cents": 374
	}`, withoutLines(t, r.stdout))
}

func TestUsageByAppJSONLines(t *testing.T) {
	machines := appLine("web", "Machines Shared CPU 1x (sjc)", 2.1801)
	machines.Quantity = ptr(21600.0)
	sprites := usageLine("Sprites: CPU", 4.8051)
	sprites.Quantity, sprites.Unit = ptr(1.2481), ptr("CPU-hours")
	h := usageHarness(t, "app", sprites, machines)

	r := h.run(t, runUsage, "usage", append(dec2, "--by", "app", "--json")...)
	require.NoError(t, r.err)
	assert.JSONEq(t, `{
		"organization": "acme", "from": "2026-12-02", "to": "2026-12-02",
		"apps": [{"organization": "acme", "app": "web", "total_cents": 2}],
		"sprites_cents": 5,
		"not_in_app_cents": 0,
		"total_cents": 7,
		"usage": [
			{"organization": "acme", "app": null, "product": "Sprites: CPU", "quantity": 1.2481, "unit": "CPU-hours", "cost_cents": 4.8051},
			{"organization": "acme", "app": "web", "product": "Machines Shared CPU 1x (sjc)", "quantity": 21600, "unit": null, "cost_cents": 2.1801}
		]
	}`, r.stdout)
}

func TestUsageByAppHidesZeroRows(t *testing.T) {
	items := append(appCosts[3:6:6], usageLine("Sprites: CPU", 0.3), usageLine("IPv4", 0.2))
	h := usageHarness(t, "app", items...)

	r := h.run(t, runUsage, "usage", append(dec2, "--by", "app")...)
	require.NoError(t, r.err)
	assert.Equal(t, `Period: Dec 2 to Dec 2, 2026 (costs before credits)
 APP   │ AMOUNT
 web   │ $1.09
 api   │ $0.56
 Total │ $1.65

`, trimLines(r.stdout))
}

func linkedLine(org string, line uiex.BillingUsageLine) uiex.BillingUsageLine {
	line.Organization = &org
	return line
}

func TestUsageByAppSplitsLinkedOrgApps(t *testing.T) {
	h := usageHarness(t, "app",
		appLine("web", "Machines", 300),
		linkedLine("acme-child", appLine("web", "Machines", 120)),
	)

	r := h.run(t, runUsage, "usage", append(dec2, "--by", "app")...)
	require.NoError(t, r.err)
	assert.Equal(t, `Period: Dec 2 to Dec 2, 2026 (costs before credits)
 APP              │ AMOUNT
 web              │ $3.00
 web (acme-child) │ $1.20
 Total            │ $4.20

`, trimLines(r.stdout))

	r = h.run(t, runUsage, "usage", append(dec2, "--by", "app", "--json")...)
	require.NoError(t, r.err)
	assert.JSONEq(t, `[
		{"organization": "acme", "app": "web", "total_cents": 300},
		{"organization": "acme-child", "app": "web", "total_cents": 120}
	]`, mustJSON(t, decode(t, r.stdout)["apps"]))
}

func TestUsageBySpriteSplitsLinkedOrgSprites(t *testing.T) {
	h := usageHarness(t, "sprite",
		spriteLine("dev", "Sprites: CPU", 300),
		linkedLine("acme-child", spriteLine("dev", "Sprites: CPU", 120)),
		linkedLine("acme-child", spriteLine("moonbase/dev", "Sprites: RAM", 50)),
	)

	r := h.run(t, runUsage, "usage", append(dec2, "--by", "sprite")...)
	require.NoError(t, r.err)
	assert.Equal(t, `Period: Dec 2 to Dec 2, 2026 (costs before credits)
 SPRITE                    │ CPU   │ RAM   │ STORAGE │ TOTAL
 dev                       │ $3.00 │ $0.00 │ $0.00   │ $3.00
 dev (acme-child)          │ $1.20 │ $0.00 │ $0.00   │ $1.20
 moonbase/dev (acme-child) │ $0.00 │ $0.50 │ $0.00   │ $0.50
 Sprites total             │ $4.20 │ $0.50 │ $0.00   │ $4.70

Other costs: fly billing usage --by app -o acme --from 2026-12-02 --to 2026-12-02
`, trimLines(r.stdout))

	r = h.run(t, runUsage, "usage", append(dec2, "--by", "sprite", "--json")...)
	require.NoError(t, r.err)
	assert.JSONEq(t, `[
		{"organization": "acme", "sprite": "dev", "cpu_cents": 300, "ram_cents": 0, "storage_cents": 0, "total_cents": 300},
		{"organization": "acme-child", "sprite": "dev", "cpu_cents": 120, "ram_cents": 0, "storage_cents": 0, "total_cents": 120},
		{"organization": "acme-child", "sprite": "moonbase/dev", "cpu_cents": 0, "ram_cents": 50, "storage_cents": 0, "total_cents": 50}
	]`, mustJSON(t, decode(t, r.stdout)["sprites"]))
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	out, err := json.Marshal(v)
	require.NoError(t, err)

	return string(out)
}
