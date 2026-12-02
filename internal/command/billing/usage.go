package billing

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

var costsWait = 2 * time.Minute

func newUsage() *cobra.Command {
	const (
		short = "Show this month's usage"
		long  = `Show this billing period's usage by product and what the usage invoice
comes to after credits, as on the billing page. With --by app, show each app's
cost from --from to --to, with Sprites and costs not in an app on rows of their
own. With --by sprite, show each Sprite's CPU, RAM and storage cost and the
Sprites total. Usage that no single Sprite owns, such as storage traffic, is
on a Shared row. --by app and --by sprite show costs before credits. A paid
plan's fee has its own invoice and isn't in these totals.`
	)

	cmd := command.New("usage", short, long, runUsage, command.RequireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly billing usage -o my-org
  fly billing usage -o my-org --by app --from 2026-11-01 --to 2026-11-30
  fly billing usage -o my-org --by sprite`
	flag.Add(cmd,
		flag.Org(),
		flag.JSONOutput(),
		flag.String{Name: "by", Default: "product", Description: "Break usage down by product, app or sprite"},
		flag.String{Name: "from", Description: "With --by app or sprite: the first day, YYYY-MM-DD (default: the 1st of this month)"},
		flag.String{Name: "to", Description: "With --by app or sprite: the last day, YYYY-MM-DD (default: today; 35 days at most)"},
	)

	return cmd
}

func runUsage(ctx context.Context) error {
	switch by := flag.GetString(ctx, "by"); by {
	case "product":
		if flag.GetString(ctx, "from") != "" || flag.GetString(ctx, "to") != "" {
			return fmt.Errorf("--from and --to go with --by app or sprite; --by product shows this billing period")
		}
		return runUsageByProduct(ctx)
	case "app", "sprite":
		return runUsageByCost(ctx, by)
	default:
		return fmt.Errorf("--by is product, app or sprite, not %q", by)
	}
}

func runUsageByProduct(ctx context.Context) error {
	org, err := selectOrg(ctx)
	if err != nil {
		return err
	}

	invoice, err := uiexutil.ClientFromContext(ctx).GetUpcomingInvoice(ctx, org.RawSlug)
	if err != nil {
		return err
	}
	if invoice.LineItems == nil {
		invoice.LineItems = []uiex.InvoiceLineItem{}
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, invoice)
	}

	fmt.Fprintf(io.Out, "Period: %s to %s (so far)\n", invoice.PeriodStart.Format("Jan 2"), date(invoice.PeriodEnd))

	rows := make([][]string, 0, len(invoice.LineItems)+3)
	for _, item := range invoice.LineItems {
		rows = append(rows, []string{item.Name, money(item.TotalCents)})
	}
	rows = append(rows,
		[]string{"Usage", money(invoice.UsageCents)},
		[]string{"Credit used", money(-invoice.CreditUsedCents)},
		[]string{"Invoice so far", money(invoice.TotalCents)},
	)

	return render.Table(io.Out, "", rows, "Product", "Amount")
}

type appCost struct {
	App        string `json:"app"`
	TotalCents int    `json:"total_cents"`
}

type usageByApp struct {
	Organization  string    `json:"organization"`
	From          string    `json:"from"`
	To            string    `json:"to"`
	Apps          []appCost `json:"apps"`
	SpritesCents  int       `json:"sprites_cents"`
	NotInAppCents int       `json:"not_in_app_cents"`
	TotalCents    int       `json:"total_cents"`
}

type spriteCost struct {
	Sprite       string `json:"sprite"`
	CPUCents     int    `json:"cpu_cents"`
	RAMCents     int    `json:"ram_cents"`
	StorageCents int    `json:"storage_cents"`
	TotalCents   int    `json:"total_cents"`
}

type usageBySprite struct {
	Organization string       `json:"organization"`
	From         string       `json:"from"`
	To           string       `json:"to"`
	Sprites      []spriteCost `json:"sprites"`
	SharedCents  int          `json:"shared_cents"`
	TotalCents   int          `json:"total_cents"`
}

func runUsageByCost(ctx context.Context, by string) error {
	now := time.Now().UTC()
	from := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)

	var err error
	if s := flag.GetString(ctx, "from"); s != "" {
		if from, err = time.Parse(time.DateOnly, s); err != nil {
			return fmt.Errorf("--from must be a date like 2026-11-01")
		}
	}
	if s := flag.GetString(ctx, "to"); s != "" {
		if to, err = time.Parse(time.DateOnly, s); err != nil {
			return fmt.Errorf("--to must be a date like 2026-11-30")
		}
	}
	if to.Before(from) {
		return fmt.Errorf("--to must not be before --from")
	}
	if to.Sub(from) > 35*24*time.Hour {
		return fmt.Errorf("--by %s covers 35 days at most", by)
	}

	org, err := selectOrg(ctx)
	if err != nil {
		return err
	}

	io := iostreams.FromContext(ctx)
	client := uiexutil.ClientFromContext(ctx)
	deadline := time.Now().Add(costsWait)

	var costs *uiex.BillingCosts
	for {
		var wait time.Duration
		costs, wait, err = client.GetBillingCosts(ctx, org.RawSlug, from, to, by)
		if err != nil {
			return err
		}
		if costs != nil {
			break
		}
		if time.Now().Add(wait).After(deadline) {
			return fmt.Errorf("Fly.io is still gathering the cost data. Try again in a few minutes")
		}
		fmt.Fprintln(io.ErrOut, "Loading cost data…")
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}

	if by == "sprite" {
		return showSpriteCosts(ctx, org.RawSlug, from, to, costs.LineItems)
	}

	return showAppCosts(ctx, org.RawSlug, from, to, costs.LineItems)
}

func showAppCosts(ctx context.Context, org string, from, to time.Time, items []uiex.BillingCostItem) error {
	byApp := map[string]float64{}
	var sprites, notInApp, total float64
	for _, item := range items {
		switch {
		case item.AppInfo != nil && item.AppInfo.Name != "":
			byApp[item.AppInfo.Name] += item.Total
		case strings.HasPrefix(item.Name, "Sprites:") || strings.HasPrefix(item.Name, "Sprites "):
			sprites += item.Total
		default:
			notInApp += item.Total
		}
		total += item.Total
	}

	out := usageByApp{
		Organization:  org,
		From:          from.Format(time.DateOnly),
		To:            to.Format(time.DateOnly),
		Apps:          []appCost{},
		SpritesCents:  cents(sprites),
		NotInAppCents: cents(notInApp),
		TotalCents:    cents(total),
	}
	for name, amount := range byApp {
		if c := cents(amount); c != 0 {
			out.Apps = append(out.Apps, appCost{App: name, TotalCents: c})
		}
	}
	sort.Slice(out.Apps, func(i, j int) bool {
		a, b := out.Apps[i], out.Apps[j]
		if a.TotalCents != b.TotalCents {
			return a.TotalCents > b.TotalCents
		}

		return a.App < b.App
	})

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, out)
	}

	rows := make([][]string, 0, len(out.Apps)+3)
	for _, app := range out.Apps {
		rows = append(rows, []string{app.App, money(app.TotalCents)})
	}
	if out.SpritesCents != 0 {
		rows = append(rows, []string{"Sprites", money(out.SpritesCents)})
	}
	if out.NotInAppCents != 0 {
		rows = append(rows, []string{"Not in an app", money(out.NotInAppCents)})
	}
	rows = append(rows, []string{"Total", money(out.TotalCents)})

	fmt.Fprintf(io.Out, "Period: %s to %s (costs before credits)\n", from.Format("Jan 2"), date(to))

	return render.Table(io.Out, "", rows, "App", "Amount")
}

type spriteSums struct{ cpu, ram, storage, total float64 }

func (s *spriteSums) add(item uiex.BillingCostItem) {
	words := strings.FieldsFunc(strings.ToLower(item.Name), func(r rune) bool { return !unicode.IsLetter(r) })
	switch {
	case slices.Contains(words, "storage"):
		s.storage += item.Total
	case slices.Contains(words, "cpu"):
		s.cpu += item.Total
	case slices.Contains(words, "ram"):
		s.ram += item.Total
	}
	s.total += item.Total
}

func (s spriteSums) cost(sprite string) spriteCost {
	return spriteCost{
		Sprite:       sprite,
		CPUCents:     cents(s.cpu),
		RAMCents:     cents(s.ram),
		StorageCents: cents(s.storage),
		TotalCents:   cents(s.total),
	}
}

func (c spriteCost) row() []string {
	return []string{c.Sprite, money(c.CPUCents), money(c.RAMCents), money(c.StorageCents), money(c.TotalCents)}
}

func showSpriteCosts(ctx context.Context, org string, from, to time.Time, items []uiex.BillingCostItem) error {
	bySprite := map[string]*spriteSums{}
	var shared, all spriteSums
	for _, item := range items {
		switch info := item.SpriteInfo; {
		case info == nil:
			continue
		case info.Shared:
			shared.add(item)
		case info.Name != "":
			if bySprite[info.Name] == nil {
				bySprite[info.Name] = &spriteSums{}
			}
			bySprite[info.Name].add(item)
		default:
			continue
		}
		all.add(item)
	}

	out := usageBySprite{
		Organization: org,
		From:         from.Format(time.DateOnly),
		To:           to.Format(time.DateOnly),
		Sprites:      []spriteCost{},
		SharedCents:  cents(shared.total),
		TotalCents:   cents(all.total),
	}
	for name, sums := range bySprite {
		if c := sums.cost(name); c.TotalCents != 0 {
			out.Sprites = append(out.Sprites, c)
		}
	}
	sort.Slice(out.Sprites, func(i, j int) bool {
		a, b := out.Sprites[i], out.Sprites[j]
		if a.TotalCents != b.TotalCents {
			return a.TotalCents > b.TotalCents
		}

		return a.Sprite < b.Sprite
	})

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, out)
	}

	rows := make([][]string, 0, len(out.Sprites)+2)
	for _, sprite := range out.Sprites {
		rows = append(rows, sprite.row())
	}
	if out.SharedCents != 0 {
		rows = append(rows, shared.cost("Shared").row())
	}
	rows = append(rows, all.cost("Sprites total").row())

	fmt.Fprintf(io.Out, "Period: %s to %s (costs before credits)\n", from.Format("Jan 2"), date(to))
	if err := render.Table(io.Out, "", rows, "Sprite", "CPU", "RAM", "Storage", "Total"); err != nil {
		return err
	}
	fmt.Fprintf(io.Out, "Other costs: fly billing usage --by app -o %s --from %s --to %s\n", org, out.From, out.To)

	return nil
}

func cents(amount float64) int {
	return int(math.Round(amount))
}
