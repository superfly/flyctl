package mpg

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/requestauth"
	"github.com/superfly/flyctl/iostreams"
)

func newPlans() *cobra.Command {
	const (
		short = "List the Managed Postgres plans an organization can use"
		long  = `List the Managed Postgres plans an organization can use, cheapest first,
with each plan's CPU, memory and monthly price. Pass a value from the Plan
column (plan in --json) to ` + "`fly mpg create --plan`" + `. The default plan is the one ` + "`fly mpg create`" + `
uses without --plan. Plan IDs are listed in lowercase, and --plan takes them
in any case. Other mpg commands show a cluster's plan as the API returns it,
which may be capitalized (Performance).

The organization comes from --org (or FLY_ORG), or you're asked for it in a
terminal. If your only organization is your personal one, it's used without
asking.

If flyctl can't fetch the organization's plans, it warns on stderr and lists
every plan it knows; your organization may not be able to use all of them.

With --json, stdout gets an array of objects with the keys plan, name, cpu,
memory, price_per_month_usd and default.`
		example = `  fly mpg plans --org my-org
  fly mpg plans --org my-org --json`
	)

	cmd := command.New("plans", short, long, runPlans,
		command.RequireSession,
		requireMacaroonToken,
	)
	cmd.Example = example
	cmd.Args = cobra.NoArgs

	flag.Add(cmd,
		flag.JSONOutput(),
		flag.Org(),
	)

	return cmd
}

// planOutput is one row of fly mpg plans --json.
type planOutput struct {
	Plan             string `json:"plan"`
	Name             string `json:"name"`
	CPU              string `json:"cpu"`
	Memory           string `json:"memory"`
	PricePerMonthUSD int    `json:"price_per_month_usd"`
	Default          bool   `json:"default"`
}

func runPlans(ctx context.Context) error {
	io := iostreams.FromContext(ctx)

	org, err := prompt.Org(ctx)
	if err != nil {
		return err
	}

	// For ui-ex request we need the real org slug
	slug := org.Slug
	if org.Slug == "personal" {
		slug = org.RawSlug
	}

	plans, err := availablePlans(requestauth.WithOrganizations(ctx, org.InternalNumericID), slug)
	if err != nil {
		if len(plans) == 0 || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		fmt.Fprintf(io.ErrOut, "Warning: %v. Listing every plan; your organization may not be able to use all of them.\n", err)
	}
	def := defaultPlan(plans)

	out := make([]planOutput, 0, len(plans))
	for _, p := range plans {
		details := MPGPlans[p.Plan]
		out = append(out, planOutput{
			// The API knows Performance capitalized (#4612), but --plan takes
			// any case and sends the API's key, so every plan is listed in
			// lowercase.
			Plan:             strings.ToLower(p.Plan),
			Name:             details.Name,
			CPU:              details.CPU,
			Memory:           details.Memory,
			PricePerMonthUSD: details.PricePerMo,
			Default:          p.Plan == def,
		})
	}

	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, out)
	}

	rows := make([][]string, 0, len(out))
	for _, p := range out {
		isDefault := ""
		if p.Default {
			isDefault = "yes"
		}
		rows = append(rows, []string{p.Plan, p.Name, p.CPU, p.Memory, "$" + strconv.Itoa(p.PricePerMonthUSD), isDefault})
	}

	return render.Table(io.Out, "", rows, "Plan", "Name", "CPU", "Memory", "Price/mo", "Default")
}
