package billing

import (
	"context"
	"fmt"
	"math"
	"sort"
	"time"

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
comes to after credits, as on the billing page. With --by app or --by sprite,
show the cost of each app or Sprite from --from to --to instead. A paid plan's
fee has its own invoice and isn't in these totals.`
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
	Organization string    `json:"organization"`
	From         string    `json:"from"`
	To           string    `json:"to"`
	Apps         []appCost `json:"apps"`
	TotalCents   int       `json:"total_cents"`
}

type spriteCost struct {
	Sprite     string `json:"sprite"`
	TotalCents int    `json:"total_cents"`
}

type usageBySprite struct {
	Organization string       `json:"organization"`
	From         string       `json:"from"`
	To           string       `json:"to"`
	Sprites      []spriteCost `json:"sprites"`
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

	out := usageByApp{
		Organization: org.RawSlug,
		From:         from.Format(time.DateOnly),
		To:           to.Format(time.DateOnly),
		Apps:         []appCost{},
	}

	byApp := map[string]float64{}
	var total float64
	for _, item := range costs.LineItems {
		name := "Other"
		switch {
		case by == "app" && item.AppInfo != nil && item.AppInfo.Name != "":
			name = item.AppInfo.Name
		case by == "sprite" && item.SpriteInfo != nil && item.SpriteInfo.Name != "":
			name = item.SpriteInfo.Name
		}
		byApp[name] += item.Total
		total += item.Total
	}
	for name, cents := range byApp {
		if c := int(math.Round(cents)); c != 0 {
			out.Apps = append(out.Apps, appCost{App: name, TotalCents: c})
		}
	}
	sort.Slice(out.Apps, func(i, j int) bool {
		a, b := out.Apps[i], out.Apps[j]
		if (a.App == "Other") != (b.App == "Other") {
			return b.App == "Other"
		}
		if a.TotalCents != b.TotalCents {
			return a.TotalCents > b.TotalCents
		}

		return a.App < b.App
	})
	out.TotalCents = int(math.Round(total))

	if config.FromContext(ctx).JSONOutput {
		if by == "sprite" {
			return render.JSON(io.Out, out.bySprite())
		}
		return render.JSON(io.Out, out)
	}

	fmt.Fprintf(io.Out, "Period: %s to %s\n", from.Format("Jan 2"), date(to))
	rows := make([][]string, 0, len(out.Apps)+1)
	for _, app := range out.Apps {
		rows = append(rows, []string{app.App, money(app.TotalCents)})
	}
	rows = append(rows, []string{"Total", money(out.TotalCents)})

	header := "App"
	if by == "sprite" {
		header = "Sprite"
	}

	return render.Table(io.Out, "", rows, header, "Amount")
}

func (u usageByApp) bySprite() usageBySprite {
	out := usageBySprite{Organization: u.Organization, From: u.From, To: u.To, Sprites: []spriteCost{}, TotalCents: u.TotalCents}
	for _, app := range u.Apps {
		out.Sprites = append(out.Sprites, spriteCost{Sprite: app.App, TotalCents: app.TotalCents})
	}
	return out
}
