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

func dec2Query(groupBy string) uiex.BillingUsageQuery {
	day := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)

	return uiex.BillingUsageQuery{From: day, To: day, GroupBy: groupBy}
}

func usageHarness(t *testing.T, want uiex.BillingUsageQuery, body string) *harness {
	h := &harness{}
	h.uiex.GetBillingUsageFunc = func(_ context.Context, slug string, q uiex.BillingUsageQuery) (*uiex.BillingUsage, time.Duration, error) {
		assert.Equal(t, "acme", slug)
		assert.Equal(t, want, q)

		usage := uiex.BillingUsage{Body: []byte(body)}
		require.NoError(t, json.Unmarshal([]byte(body), &usage))

		return &usage, 0, nil
	}

	return h
}

var trailingSpaces = regexp.MustCompile(`(?m) +$`)

func trimLines(s string) string { return trailingSpaces.ReplaceAllString(s, "") }

var dec2 = []string{"--org", "personal", "--from", "2026-12-02", "--to", "2026-12-02"}

const byService = `{
	"organization": "acme", "start_date": "2026-12-02", "end_date": "2026-12-02", "group_by": "service",
	"filter": {"service": null, "app": null, "sprite": null},
	"usage_cents": 649.7001,
	"usage": [
		{"service": "apps", "organization": "acme", "usage_cents": 300.4001, "products": [
			{"product": "Machines Shared CPU 1x (sjc)", "quantity": 2976000, "unit": null, "unit_price_cents": 0.000100929, "usage_cents": 300.4},
			{"product": "Bandwidth: Egress (sin)", "quantity": 17822, "unit": null, "unit_price_cents": null, "usage_cents": 0.0001}
		]},
		{"service": "sprites", "organization": "acme", "usage_cents": 174.3, "products": [
			{"product": "Sprites: CPU", "quantity": 38.961, "unit": "CPU-hours", "unit_price_cents": 3.85, "usage_cents": 150},
			{"product": "Sprites: RAM", "quantity": 11.1086, "unit": "GB-hours", "unit_price_cents": 2.1875, "usage_cents": 24.3}
		]},
		{"service": "apps", "organization": "acme-child", "usage_cents": 120, "products": [
			{"product": "Machines Shared CPU 1x (sjc)", "quantity": 1188960, "unit": null, "unit_price_cents": 0.000100929, "usage_cents": 120}
		]},
		{"service": "other", "organization": "acme", "usage_cents": 55, "products": [
			{"product": "Managed Postgres Basic", "quantity": 1, "unit": null, "unit_price_cents": null, "usage_cents": 55}
		]}
	]
}`

func TestUsageByService(t *testing.T) {
	h := usageHarness(t, dec2Query("service"), byService)

	r := h.run(t, runUsage, "usage", dec2...)
	require.NoError(t, r.err)
	assert.Equal(t, `Period: Dec 2 to Dec 2, 2026 (usage before credits)
 SERVICE           │ PRODUCT                      │ AMOUNT
 Apps              │ Machines Shared CPU 1x (sjc) │ $3.00
                   │ Bandwidth: Egress (sin)      │ <$0.01
 Sprites           │ Sprites: CPU                 │ $1.50
                   │ Sprites: RAM                 │ $0.24
 Apps (acme-child) │ Machines Shared CPU 1x (sjc) │ $1.20
 Other             │ Managed Postgres Basic       │ $0.55
 Total             │                              │ $6.50

`, trimLines(r.stdout))
}

func TestUsageJSONIsTheAPIResponse(t *testing.T) {
	h := usageHarness(t, dec2Query("service"), byService)

	r := h.run(t, runUsage, "usage", append(dec2, "--json")...)
	require.NoError(t, r.err)
	assert.JSONEq(t, byService, r.stdout)
	assert.Contains(t, r.stdout, "{\n    \"organization\": \"acme\",\n    \"start_date\": \"2026-12-02\",")
	assert.Contains(t, r.stdout, `"unit_price_cents": 0.000100929,`)
}

const byApp = `{
	"organization": "acme", "start_date": "2026-12-02", "end_date": "2026-12-02", "group_by": "app",
	"filter": {"service": "apps", "app": null, "sprite": null},
	"usage_cents": 284.7,
	"usage": [
		{"app": "web", "organization": "acme-child", "usage_cents": 120, "products": [
			{"product": "Machines", "quantity": null, "unit": null, "unit_price_cents": null, "usage_cents": 120}
		]},
		{"app": "web", "organization": "acme", "usage_cents": 109, "products": [
			{"product": "Machines", "quantity": null, "unit": null, "unit_price_cents": null, "usage_cents": 109}
		]},
		{"app": "api", "organization": "acme", "usage_cents": 55.5, "products": [
			{"product": "Machines", "quantity": null, "unit": null, "unit_price_cents": null, "usage_cents": 55.5}
		]},
		{"app": "idle", "organization": "acme", "usage_cents": 0.2, "products": [
			{"product": "Machines", "quantity": null, "unit": null, "unit_price_cents": null, "usage_cents": 0.2}
		]}
	]
}`

func TestUsageByApp(t *testing.T) {
	h := usageHarness(t, dec2Query("app"), byApp)

	r := h.run(t, runUsage, "usage", append(dec2, "--by", "app")...)
	require.NoError(t, r.err)
	assert.Equal(t, `Period: Dec 2 to Dec 2, 2026 (usage before credits)
 APP              │ AMOUNT
 web (acme-child) │ $1.20
 web              │ $1.09
 api              │ $0.56
 idle             │ <$0.01
 Total            │ $2.85

Apps only. All usage: fly billing usage -o acme --from 2026-12-02 --to 2026-12-02
`, trimLines(r.stdout))

	r = h.run(t, runUsage, "usage", append(dec2, "--by", "app", "--json")...)
	require.NoError(t, r.err)
	assert.JSONEq(t, byApp, r.stdout)
}

const bySprite = `{
	"organization": "acme", "start_date": "2026-12-02", "end_date": "2026-12-02", "group_by": "sprite",
	"filter": {"service": "sprites", "app": null, "sprite": null},
	"usage_cents": 223.69,
	"usage": [
		{"sprite": "dev", "organization": "acme", "usage_cents": 154.8, "products": [
			{"product": "Sprites CPU (CPU-hours)", "quantity": 60.2, "unit": "CPU-hours", "unit_price_cents": 2, "usage_cents": 120.4},
			{"product": "Sprites Reserved RAM (GiB-hours)", "quantity": 30.2, "unit": "GiB-hours", "unit_price_cents": 1, "usage_cents": 30.2},
			{"product": "Sprites Cold Storage (GiB-hours)", "quantity": 2.6, "unit": "GiB-hours", "unit_price_cents": 1, "usage_cents": 2.6},
			{"product": "Sprites Storage Egress (GiB)", "quantity": 1, "unit": "GiB", "unit_price_cents": 1, "usage_cents": 1},
			{"product": "Sprites Network Egress (GiB)", "quantity": 0.6, "unit": null, "unit_price_cents": 1, "usage_cents": 0.6}
		]},
		{"sprite": "moonbase/dev", "organization": "acme-child", "usage_cents": 50, "products": [
			{"product": "Sprites: RAM", "quantity": 22.8571, "unit": "GB-hours", "unit_price_cents": 2.1875, "usage_cents": 50}
		]},
		{"sprite": null, "label": "Shared by the org's Sprites", "organization": "acme", "usage_cents": 12.75, "products": [
			{"product": "Sprites Storage Egress (GiB)", "quantity": 50, "unit": "GiB", "unit_price_cents": 0.25, "usage_cents": 12.5},
			{"product": "Sprites Storage Writes (per 1,000 requests)", "quantity": 10, "unit": "1,000 requests", "unit_price_cents": 0.025, "usage_cents": 0.25}
		]},
		{"sprite": "dt-sprite-cost", "organization": "acme", "usage_cents": 6.14, "products": [
			{"product": "Sprites: CPU", "quantity": 1.24808, "unit": "CPU-hours", "unit_price_cents": 3.85, "usage_cents": 4.8051},
			{"product": "Sprites: RAM", "quantity": 0.6, "unit": "GB-hours", "unit_price_cents": 2.1875, "usage_cents": 1.3125},
			{"product": "Sprites: Hot Storage", "quantity": 0.000448, "unit": "GB-months", "unit_price_cents": 50, "usage_cents": 0.0224}
		]}
	]
}`

func TestUsageBySprite(t *testing.T) {
	h := usageHarness(t, dec2Query("sprite"), bySprite)

	r := h.run(t, runUsage, "usage", append(dec2, "--by", "sprite")...)
	require.NoError(t, r.err)
	assert.Equal(t, `Period: Dec 2 to Dec 2, 2026 (usage before credits)
 SPRITE                      │ CPU   │ RAM   │ STORAGE │ TOTAL
 dev                         │ $1.20 │ $0.30 │ $0.04   │ $1.55
 moonbase/dev (acme-child)   │ $0.00 │ $0.50 │ $0.00   │ $0.50
 Shared by the org's Sprites │ $0.00 │ $0.00 │ $0.13   │ $0.13
 dt-sprite-cost              │ $0.05 │ $0.01 │ <$0.01  │ $0.06
 Total                       │ $1.25 │ $0.82 │ $0.16   │ $2.24

Sprites only. All usage: fly billing usage -o acme --from 2026-12-02 --to 2026-12-02
`, trimLines(r.stdout))

	r = h.run(t, runUsage, "usage", append(dec2, "--by", "sprite", "--json")...)
	require.NoError(t, r.err)
	assert.JSONEq(t, bySprite, r.stdout)
}

func TestUsageFilters(t *testing.T) {
	for _, tc := range []struct {
		args  []string
		query uiex.BillingUsageQuery
		body  string
		table string
	}{
		{
			args:  []string{"--app", "web"},
			query: uiex.BillingUsageQuery{GroupBy: "service", App: "web"},
			body: `{"organization": "acme", "start_date": "2026-12-02", "end_date": "2026-12-02", "group_by": "service",
				"filter": {"service": "apps", "app": "web", "sprite": null}, "usage_cents": 109.4,
				"usage": [{"service": "apps", "organization": "acme", "usage_cents": 109.4, "products": [
					{"product": "Machines Shared CPU 1x (sjc)", "quantity": 1080000, "unit": null, "unit_price_cents": 0.000100929, "usage_cents": 109},
					{"product": "Volumes", "quantity": 0.8, "unit": null, "unit_price_cents": 0.5, "usage_cents": 0.4}
				]}]}`,
			table: ` APP   │ PRODUCT                      │ AMOUNT
 web   │ Machines Shared CPU 1x (sjc) │ $1.09
       │ Volumes                      │ <$0.01
 Total │                              │ $1.09

App web only. All usage: fly billing usage -o acme --from 2026-12-02 --to 2026-12-02
`,
		},
		{
			args:  []string{"--by", "app", "--app", "web"},
			query: uiex.BillingUsageQuery{GroupBy: "app", App: "web"},
			body: `{"organization": "acme", "start_date": "2026-12-02", "end_date": "2026-12-02", "group_by": "app",
				"filter": {"service": "apps", "app": "web", "sprite": null}, "usage_cents": 109.4,
				"usage": [{"app": "web", "organization": "acme", "usage_cents": 109.4, "products": []}]}`,
			table: ` APP   │ AMOUNT
 web   │ $1.09
 Total │ $1.09

App web only. All usage: fly billing usage -o acme --from 2026-12-02 --to 2026-12-02
`,
		},
		{
			args:  []string{"--sprite", "moonbase/dev"},
			query: uiex.BillingUsageQuery{GroupBy: "service", Sprite: "moonbase/dev"},
			body: `{"organization": "acme", "start_date": "2026-12-02", "end_date": "2026-12-02", "group_by": "service",
				"filter": {"service": "sprites", "app": null, "sprite": "moonbase/dev"}, "usage_cents": 50,
				"usage": [{"service": "sprites", "organization": "acme-child", "usage_cents": 50, "products": [
					{"product": "Sprites: RAM", "quantity": 22.8571, "unit": "GB-hours", "unit_price_cents": 2.1875, "usage_cents": 50}
				]}]}`,
			table: ` SPRITE                    │ PRODUCT      │ AMOUNT
 moonbase/dev (acme-child) │ Sprites: RAM │ $0.50
 Total                     │              │ $0.50

Sprite moonbase/dev only. All usage: fly billing usage -o acme --from 2026-12-02 --to 2026-12-02
`,
		},
		{
			args:  []string{"--by", "sprite", "--sprite", "dev"},
			query: uiex.BillingUsageQuery{GroupBy: "sprite", Sprite: "dev"},
			body: `{"organization": "acme", "start_date": "2026-12-02", "end_date": "2026-12-02", "group_by": "sprite",
				"filter": {"service": "sprites", "app": null, "sprite": "dev"}, "usage_cents": 120.4,
				"usage": [{"sprite": "dev", "organization": "acme", "usage_cents": 120.4, "products": [
					{"product": "Sprites: CPU", "quantity": 31.2727, "unit": "CPU-hours", "unit_price_cents": 3.85, "usage_cents": 120.4}
				]}]}`,
			table: ` SPRITE │ CPU   │ RAM   │ STORAGE │ TOTAL
 dev    │ $1.20 │ $0.00 │ $0.00   │ $1.20
 Total  │ $1.20 │ $0.00 │ $0.00   │ $1.20

Sprite dev only. All usage: fly billing usage -o acme --from 2026-12-02 --to 2026-12-02
`,
		},
		{
			args:  []string{"--service", "other"},
			query: uiex.BillingUsageQuery{GroupBy: "service", Service: "other"},
			body: `{"organization": "acme", "start_date": "2026-12-02", "end_date": "2026-12-02", "group_by": "service",
				"filter": {"service": "other", "app": null, "sprite": null}, "usage_cents": 0, "usage": []}`,
			table: ` SERVICE │ PRODUCT │ AMOUNT
 Total   │         │ $0.00

Other usage only. All usage: fly billing usage -o acme --from 2026-12-02 --to 2026-12-02
`,
		},
	} {
		want := dec2Query(tc.query.GroupBy)
		want.Service, want.App, want.Sprite = tc.query.Service, tc.query.App, tc.query.Sprite
		h := usageHarness(t, want, tc.body)

		r := h.run(t, runUsage, "usage", append(dec2, tc.args...)...)
		require.NoError(t, r.err)
		assert.Equal(t, "Period: Dec 2 to Dec 2, 2026 (usage before credits)\n"+tc.table, trimLines(r.stdout), tc.args)
	}
}

func TestUsageDefaultsToThisMonthSoFar(t *testing.T) {
	now := time.Now().UTC()
	want := uiex.BillingUsageQuery{
		From:    time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC),
		To:      time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC),
		GroupBy: "service",
	}
	h := usageHarness(t, want, byService)

	r := h.run(t, runUsage, "usage", "--org", "personal")
	require.NoError(t, r.err)

	want.From = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	want.To = time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	h = usageHarness(t, want, byService)

	r = h.run(t, runUsage, "usage", "--org", "personal", "--to", "2026-11-20")
	require.NoError(t, r.err)
}

func TestUsageFlagErrors(t *testing.T) {
	h := harness{}
	h.uiex.GetBillingUsageFunc = func(context.Context, string, uiex.BillingUsageQuery) (*uiex.BillingUsage, time.Duration, error) {
		t.Fatal("a flag error must not reach Fly.io")
		return nil, 0, nil
	}

	for _, tc := range []struct {
		args []string
		err  string
	}{
		{[]string{"--by", "product"}, `--by is service, app or sprite, not "product"`},
		{[]string{"--service", "machines"}, `--service is apps, sprites or other, not "machines"`},
		{[]string{"--app", "web", "--sprite", "dev"}, "--app and --sprite can't be used together. Use one of them"},
		{[]string{"--by", "sprite", "--app", "web"}, "--by sprite and --app can't be used together. To see one app, use --by app or --by service with --app"},
		{[]string{"--by", "app", "--sprite", "dev"}, "--by app and --sprite can't be used together. To see one Sprite, use --by sprite or --by service with --sprite"},
		{[]string{"--by", "app", "--service", "sprites"}, "--by app and --service sprites can't be used together. Use --by service --service sprites or --by sprite"},
		{[]string{"--by", "sprite", "--service", "other"}, "--by sprite and --service other can't be used together. Use --by service --service other"},
		{[]string{"--app", "web", "--service", "other"}, "--app and --service other can't be used together: --app is in --service apps. Leave out --service"},
		{[]string{"--sprite", "dev", "--service", "apps"}, "--sprite and --service apps can't be used together: --sprite is in --service sprites. Leave out --service"},
		{[]string{"--from", "2026-11-30", "--to", "2026-11-01"}, "--to must not be before --from"},
		{[]string{"--from", "2026-10-01", "--to", "2026-11-30"}, "--from and --to cover 35 days at most"},
		{[]string{"--from", "Nov 1"}, "--from must be a date like 2026-11-01"},
		{[]string{"--to", "Nov 30"}, "--to must be a date like 2026-11-30"},
	} {
		r := h.run(t, runUsage, "usage", append([]string{"--org", "acme"}, tc.args...)...)
		assert.EqualError(t, r.err, tc.err, tc.args)
	}
}

func TestUsageWaitsWhileFlyIOGathersIt(t *testing.T) {
	calls := 0
	h := usageHarness(t, dec2Query("app"), byApp)
	answer := h.uiex.GetBillingUsageFunc
	h.uiex.GetBillingUsageFunc = func(ctx context.Context, slug string, q uiex.BillingUsageQuery) (*uiex.BillingUsage, time.Duration, error) {
		if calls++; calls == 1 {
			return nil, time.Millisecond, nil
		}

		return answer(ctx, slug, q)
	}

	r := h.run(t, runUsage, "usage", append(dec2, "--by", "app", "--json")...)
	require.NoError(t, r.err)
	assert.Equal(t, 2, calls)
	assert.Equal(t, "Loading usage data…\n", r.stderr)
	assert.JSONEq(t, byApp, r.stdout)
}

func TestUsageGivesUp(t *testing.T) {
	defer func(d time.Duration) { usageWait = d }(usageWait)
	usageWait = 0

	h := harness{}
	h.uiex.GetBillingUsageFunc = func(context.Context, string, uiex.BillingUsageQuery) (*uiex.BillingUsage, time.Duration, error) {
		return nil, 5 * time.Second, nil
	}

	r := h.run(t, runUsage, "usage", "--org", "acme")
	assert.EqualError(t, r.err, "Fly.io is still gathering the usage data. Try again in a few minutes")
}
