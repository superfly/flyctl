package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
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

var usageWait = 2 * time.Minute

func newUsage() *cobra.Command {
	const (
		short = "Show usage by service, app or Sprite"
		long  = `Show the org's usage before credits from --from to --to, by default this
month so far. Today's usage is what Fly.io's billing system had up to a few hours
ago. For this month's invoice after credits, run fly billing.

By default, each product is listed under its service: Apps, Sprites or Other
(such as a Managed Postgres cluster). --service, --app and --sprite show only part
of the usage. --by app shows one row per app, and --by sprite each Sprite's CPU,
RAM and storage. The total is always the total of the rows shown. Usage that no
single Sprite owns, such as storage traffic, has its own row. An amount under one
cent shows as <$0.01.

--json prints the API's response: one entry per service, app or Sprite, each with
its products.`
	)

	cmd := command.New("usage", short, long, runUsage, command.RequireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  # This month's usage, each product under its service
  fly billing usage -o my-org

  # Each app's usage in November
  fly billing usage -o my-org --by app --from 2026-11-01 --to 2026-11-30

  # Each Sprite's CPU, RAM and storage
  fly billing usage -o my-org --by sprite

  # The products of one app, or of one Sprite
  fly billing usage -o my-org --app my-app
  fly billing usage -o my-org --sprite my-sprite

  # Usage outside apps and Sprites, as JSON
  fly billing usage -o my-org --service other --json`
	flag.Add(cmd,
		flag.Org(),
		flag.JSONOutput(),
		flag.String{Name: "by", Default: "service", Description: "Group by service (a row per product), app or sprite"},
		flag.String{Name: "service", Description: "Only one service: apps, sprites or other"},
		flag.String{Name: "app", Shorthand: "a", Description: "Only this app"},
		flag.String{Name: "sprite", Description: "Only this Sprite"},
		flag.String{Name: "from", Description: "The first day, YYYY-MM-DD (default: the 1st of this month)"},
		flag.String{Name: "to", Description: "The last day, YYYY-MM-DD (default: today; 35 days at most)"},
	)

	return cmd
}

var usageServiceOf = map[string]string{"app": "apps", "sprite": "sprites"}

type usageSource struct{ flag, service string }

func usageQuery(ctx context.Context) (uiex.BillingUsageQuery, error) {
	q := uiex.BillingUsageQuery{
		GroupBy: flag.GetString(ctx, "by"),
		Service: flag.GetString(ctx, "service"),
		App:     flag.GetString(ctx, "app"),
		Sprite:  flag.GetString(ctx, "sprite"),
	}
	if !slices.Contains([]string{"service", "app", "sprite"}, q.GroupBy) {
		return q, fmt.Errorf("--by is service, app or sprite, not %q", q.GroupBy)
	}
	if q.Service != "" && !slices.Contains([]string{"apps", "sprites", "other"}, q.Service) {
		return q, fmt.Errorf("--service is apps, sprites or other, not %q", q.Service)
	}

	var sources []usageSource
	for _, s := range []usageSource{
		{"--by " + q.GroupBy, usageServiceOf[q.GroupBy]},
		{"--app", impliedService(q.App, "apps")},
		{"--sprite", impliedService(q.Sprite, "sprites")},
		{"--service " + q.Service, q.Service},
	} {
		if s.service != "" && !slices.ContainsFunc(sources, func(o usageSource) bool { return o.service == s.service }) {
			sources = append(sources, s)
		}
	}
	if len(sources) > 1 {
		return q, usageConflict(sources[0], sources[1])
	}

	return q, usageDates(ctx, &q)
}

func impliedService(name, service string) string {
	if name == "" {
		return ""
	}

	return service
}

func usageConflict(a, b usageSource) error {
	both := fmt.Sprintf("%s and %s can't be used together", a.flag, b.flag)
	switch {
	case b.flag == "--sprite" && a.flag == "--app":
		return fmt.Errorf("%s. Use one of them", both)
	case strings.HasPrefix(b.flag, "--service"):
		if !strings.HasPrefix(a.flag, "--by") {
			return fmt.Errorf("%s: %s is in --service %s. Leave out --service", both, a.flag, a.service)
		}
		ways := []string{"--by service --service " + b.service}
		for by, service := range usageServiceOf {
			if service == b.service {
				ways = append(ways, "--by "+by)
			}
		}

		return fmt.Errorf("%s. Use %s", both, strings.Join(ways, " or "))
	default:
		name := strings.TrimPrefix(b.flag, "--")
		return fmt.Errorf("%s. To see one %s, use --by %s or --by service with %s", both, map[string]string{"app": "app", "sprite": "Sprite"}[name], name, b.flag)
	}
}

func usageDates(ctx context.Context, q *uiex.BillingUsageQuery) error {
	now := time.Now().UTC()
	q.To = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)

	var err error
	if s := flag.GetString(ctx, "to"); s != "" {
		if q.To, err = time.Parse(time.DateOnly, s); err != nil {
			return fmt.Errorf("--to must be a date like 2026-11-30")
		}
	}
	q.From = time.Date(q.To.Year(), q.To.Month(), 1, 0, 0, 0, 0, time.UTC)
	if s := flag.GetString(ctx, "from"); s != "" {
		if q.From, err = time.Parse(time.DateOnly, s); err != nil {
			return fmt.Errorf("--from must be a date like 2026-11-01")
		}
	}
	if q.To.Before(q.From) {
		return fmt.Errorf("--to must not be before --from")
	}
	if q.To.Sub(q.From) > 35*24*time.Hour {
		return fmt.Errorf("--from and --to cover 35 days at most")
	}

	return nil
}

func runUsage(ctx context.Context) error {
	q, err := usageQuery(ctx)
	if err != nil {
		return err
	}

	org, err := selectOrg(ctx)
	if err != nil {
		return err
	}

	io := iostreams.FromContext(ctx)
	client := uiexutil.ClientFromContext(ctx)
	deadline := time.Now().Add(usageWait)

	var usage *uiex.BillingUsage
	for {
		var wait time.Duration
		usage, wait, err = client.GetBillingUsage(ctx, org.RawSlug, q)
		if err != nil {
			return err
		}
		if usage != nil {
			break
		}
		if time.Now().Add(wait).After(deadline) {
			return fmt.Errorf("Fly.io is still gathering the usage data. Try again in a few minutes")
		}
		fmt.Fprintln(io.ErrOut, "Loading usage data…")
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}

	if config.FromContext(ctx).JSONOutput {
		var out bytes.Buffer
		if err := json.Indent(&out, usage.Body, "", "    "); err != nil {
			return fmt.Errorf("failed to read the usage, please try again: %w", err)
		}
		out.WriteByte('\n')
		_, err := io.Out.Write(out.Bytes())

		return err
	}

	return showUsage(io, usage)
}

func showUsage(io *iostreams.IOStreams, usage *uiex.BillingUsage) error {
	from, err := time.Parse(time.DateOnly, usage.StartDate)
	if err != nil {
		return fmt.Errorf("failed to read the usage, please try again: %w", err)
	}
	to, err := time.Parse(time.DateOnly, usage.EndDate)
	if err != nil {
		return fmt.Errorf("failed to read the usage, please try again: %w", err)
	}

	fmt.Fprintf(io.Out, "Period: %s to %s (usage before credits)\n", from.Format("Jan 2"), date(to))

	switch usage.GroupBy {
	case "sprite":
		err = render.Table(io.Out, "", spriteRows(usage), "Sprite", "CPU", "RAM", "Storage", "Total")
	case "app":
		rows := make([][]string, 0, len(usage.Usage)+1)
		for _, entry := range usage.Usage {
			rows = append(rows, []string{rowLabel(usage.Organization, entry.Organization, entryName(entry)), usageMoney(entry.UsageCents)})
		}
		rows = append(rows, []string{"Total", usageMoney(usage.UsageCents)})
		err = render.Table(io.Out, "", rows, "App", "Amount")
	default:
		err = render.Table(io.Out, "", productRows(usage), productColumn(usage.Filter), "Product", "Amount")
	}
	if err != nil {
		return err
	}

	if part := usagePart(usage.Filter); part != "" {
		fmt.Fprintf(io.Out, "%s only. All usage: fly billing usage -o %s --from %s --to %s\n", part, usage.Organization, usage.StartDate, usage.EndDate)
	}

	return nil
}

var serviceNames = map[string]string{"apps": "Apps", "sprites": "Sprites", "other": "Other"}

func entryName(entry uiex.BillingUsageEntry) string {
	switch {
	case entry.Service != nil:
		return serviceNames[*entry.Service]
	case entry.App != nil:
		return *entry.App
	case entry.Sprite != nil:
		return *entry.Sprite
	case entry.Label != nil:
		return *entry.Label
	default:
		return ""
	}
}

func productColumn(filter uiex.BillingUsageFilter) string {
	switch {
	case filter.App != nil:
		return "App"
	case filter.Sprite != nil:
		return "Sprite"
	default:
		return "Service"
	}
}

func productRows(usage *uiex.BillingUsage) [][]string {
	var rows [][]string
	for _, entry := range usage.Usage {
		name := entryName(entry)
		switch {
		case usage.Filter.App != nil:
			name = *usage.Filter.App
		case usage.Filter.Sprite != nil:
			name = *usage.Filter.Sprite
		}
		name = rowLabel(usage.Organization, entry.Organization, name)

		if len(entry.Products) == 0 {
			rows = append(rows, []string{name, "", usageMoney(entry.UsageCents)})
		}
		for i, p := range entry.Products {
			if i > 0 {
				name = ""
			}
			rows = append(rows, []string{name, p.Product, usageMoney(p.UsageCents)})
		}
	}

	return append(rows, []string{"Total", "", usageMoney(usage.UsageCents)})
}

func usagePart(filter uiex.BillingUsageFilter) string {
	switch {
	case filter.App != nil:
		return "App " + *filter.App
	case filter.Sprite != nil:
		return "Sprite " + *filter.Sprite
	case filter.Service == nil:
		return ""
	case *filter.Service == "other":
		return "Other usage"
	default:
		return serviceNames[*filter.Service]
	}
}

func rowLabel(org, rowOrg, name string) string {
	if rowOrg == "" || rowOrg == org {
		return name
	}

	return fmt.Sprintf("%s (%s)", name, rowOrg)
}

type spriteSums struct{ cpu, ram, storage float64 }

func (s *spriteSums) add(products []uiex.BillingUsageProduct) {
	for _, p := range products {
		words := strings.FieldsFunc(strings.ToLower(p.Product), func(r rune) bool { return !unicode.IsLetter(r) })
		switch {
		case slices.Contains(words, "storage"):
			s.storage += p.UsageCents
		case slices.Contains(words, "cpu"):
			s.cpu += p.UsageCents
		case slices.Contains(words, "ram"):
			s.ram += p.UsageCents
		}
	}
}

func (s spriteSums) row(name string, total float64) []string {
	return []string{name, usageMoney(s.cpu), usageMoney(s.ram), usageMoney(s.storage), usageMoney(total)}
}

func spriteRows(usage *uiex.BillingUsage) [][]string {
	var all spriteSums
	rows := make([][]string, 0, len(usage.Usage)+1)
	for _, entry := range usage.Usage {
		var sums spriteSums
		sums.add(entry.Products)
		all.add(entry.Products)
		rows = append(rows, sums.row(rowLabel(usage.Organization, entry.Organization, entryName(entry)), entry.UsageCents))
	}

	return append(rows, all.row("Total", usage.UsageCents))
}

func usageMoney(amount float64) string {
	if amount > 0 && amount < 1 {
		return "<$0.01"
	}

	return money(cents(amount))
}

func cents(amount float64) int {
	return int(math.Round(amount))
}
