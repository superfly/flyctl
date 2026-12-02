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
	Organization string `json:"organization"`
	App          string `json:"app"`
	TotalCents   int    `json:"total_cents"`
}

type appUsageLine struct {
	Organization *string  `json:"organization"`
	App          *string  `json:"app"`
	Product      string   `json:"product"`
	Quantity     *float64 `json:"quantity"`
	Unit         *string  `json:"unit"`
	CostCents    float64  `json:"cost_cents"`
}

type usageByApp struct {
	Organization  string    `json:"organization"`
	From          string    `json:"from"`
	To            string    `json:"to"`
	Apps          []appCost `json:"apps"`
	SpritesCents  int       `json:"sprites_cents"`
	NotInAppCents int       `json:"not_in_app_cents"`
	TotalCents    int       `json:"total_cents"`
	uiex.UsageLines[appUsageLine]
}

type spriteCost struct {
	Organization string `json:"organization"`
	Sprite       string `json:"sprite"`
	CPUCents     int    `json:"cpu_cents"`
	RAMCents     int    `json:"ram_cents"`
	StorageCents int    `json:"storage_cents"`
	TotalCents   int    `json:"total_cents"`
}

type spriteUsageLine struct {
	Organization *string  `json:"organization"`
	Sprite       *string  `json:"sprite"`
	Product      string   `json:"product"`
	Quantity     *float64 `json:"quantity"`
	Unit         *string  `json:"unit"`
	CostCents    float64  `json:"cost_cents"`
}

type usageBySprite struct {
	Organization string       `json:"organization"`
	From         string       `json:"from"`
	To           string       `json:"to"`
	Sprites      []spriteCost `json:"sprites"`
	SharedCents  int          `json:"shared_cents"`
	TotalCents   int          `json:"total_cents"`
	uiex.UsageLines[spriteUsageLine]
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

	var usage *uiex.BillingUsage
	for {
		var wait time.Duration
		usage, wait, err = client.GetBillingUsage(ctx, org.RawSlug, from, to, by)
		if err != nil {
			return err
		}
		if usage != nil {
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
		return showSpriteCosts(ctx, org.RawSlug, from, to, usage.Lines)
	}

	return showAppCosts(ctx, org.RawSlug, from, to, usage.Lines)
}

type usageRow struct{ org, name string }

func newUsageRow(org string, line uiex.BillingUsageLine, name string) usageRow {
	if line.Organization != nil && *line.Organization != "" {
		org = *line.Organization
	}

	return usageRow{org, name}
}

func rowLabel(org, rowOrg, name string) string {
	if rowOrg == org {
		return name
	}

	return fmt.Sprintf("%s (%s)", name, rowOrg)
}

func showAppCosts(ctx context.Context, org string, from, to time.Time, lines []uiex.BillingUsageLine) error {
	byApp := map[usageRow]float64{}
	var sprites, notInApp, total float64
	out := usageByApp{UsageLines: uiex.UsageLines[appUsageLine]{Lines: []appUsageLine{}}}
	for _, line := range lines {
		switch {
		case line.App != nil && *line.App != "":
			byApp[newUsageRow(org, line, *line.App)] += line.CostCents
		case strings.HasPrefix(line.Product, "Sprites:") || strings.HasPrefix(line.Product, "Sprites "):
			sprites += line.CostCents
		default:
			notInApp += line.CostCents
		}
		total += line.CostCents
		out.Lines = append(out.Lines, appUsageLine{line.Organization, line.App, line.Product, line.Quantity, line.Unit, line.CostCents})
	}

	out.Organization = org
	out.From = from.Format(time.DateOnly)
	out.To = to.Format(time.DateOnly)
	out.Apps = []appCost{}
	out.SpritesCents = cents(sprites)
	out.NotInAppCents = cents(notInApp)
	out.TotalCents = cents(total)
	for row, amount := range byApp {
		if c := cents(amount); c != 0 {
			out.Apps = append(out.Apps, appCost{Organization: row.org, App: row.name, TotalCents: c})
		}
	}
	sort.Slice(out.Apps, func(i, j int) bool {
		a, b := out.Apps[i], out.Apps[j]
		if a.TotalCents != b.TotalCents {
			return a.TotalCents > b.TotalCents
		}
		if a.App != b.App {
			return a.App < b.App
		}

		return a.Organization < b.Organization
	})

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, out)
	}

	rows := make([][]string, 0, len(out.Apps)+3)
	for _, app := range out.Apps {
		rows = append(rows, []string{rowLabel(org, app.Organization, app.App), money(app.TotalCents)})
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

func (s *spriteSums) add(line uiex.BillingUsageLine) {
	words := strings.FieldsFunc(strings.ToLower(line.Product), func(r rune) bool { return !unicode.IsLetter(r) })
	switch {
	case slices.Contains(words, "storage"):
		s.storage += line.CostCents
	case slices.Contains(words, "cpu"):
		s.cpu += line.CostCents
	case slices.Contains(words, "ram"):
		s.ram += line.CostCents
	}
	s.total += line.CostCents
}

func (s spriteSums) cost(org, sprite string) spriteCost {
	return spriteCost{
		Organization: org,
		Sprite:       sprite,
		CPUCents:     cents(s.cpu),
		RAMCents:     cents(s.ram),
		StorageCents: cents(s.storage),
		TotalCents:   cents(s.total),
	}
}

func (c spriteCost) row(name string) []string {
	return []string{name, money(c.CPUCents), money(c.RAMCents), money(c.StorageCents), money(c.TotalCents)}
}

func showSpriteCosts(ctx context.Context, org string, from, to time.Time, lines []uiex.BillingUsageLine) error {
	bySprite := map[usageRow]*spriteSums{}
	var shared, all spriteSums
	out := usageBySprite{UsageLines: uiex.UsageLines[spriteUsageLine]{Lines: []spriteUsageLine{}}}
	for _, line := range lines {
		switch sprite := line.Sprite; {
		case sprite == nil:
			shared.add(line)
		case *sprite != "":
			row := newUsageRow(org, line, *sprite)
			if bySprite[row] == nil {
				bySprite[row] = &spriteSums{}
			}
			bySprite[row].add(line)
		default:
			continue
		}
		all.add(line)
		out.Lines = append(out.Lines, spriteUsageLine{line.Organization, line.Sprite, line.Product, line.Quantity, line.Unit, line.CostCents})
	}

	out.Organization = org
	out.From = from.Format(time.DateOnly)
	out.To = to.Format(time.DateOnly)
	out.Sprites = []spriteCost{}
	out.SharedCents = cents(shared.total)
	out.TotalCents = cents(all.total)
	for row, sums := range bySprite {
		if c := sums.cost(row.org, row.name); c.TotalCents != 0 {
			out.Sprites = append(out.Sprites, c)
		}
	}
	sort.Slice(out.Sprites, func(i, j int) bool {
		a, b := out.Sprites[i], out.Sprites[j]
		if a.TotalCents != b.TotalCents {
			return a.TotalCents > b.TotalCents
		}
		if a.Sprite != b.Sprite {
			return a.Sprite < b.Sprite
		}

		return a.Organization < b.Organization
	})

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, out)
	}

	rows := make([][]string, 0, len(out.Sprites)+2)
	for _, sprite := range out.Sprites {
		rows = append(rows, sprite.row(rowLabel(org, sprite.Organization, sprite.Sprite)))
	}
	if out.SharedCents != 0 {
		rows = append(rows, shared.cost(org, "Shared").row("Shared"))
	}
	rows = append(rows, all.cost(org, "Sprites total").row("Sprites total"))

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
