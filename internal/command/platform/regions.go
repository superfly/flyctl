package platform

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sort"

	"github.com/samber/lo"
	"github.com/spf13/cobra"
	"github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

const RegionsCommandDesc = `View a list of regions where Fly has datacenters.`

func newRegions() (cmd *cobra.Command) {
	const (
		short = "List regions"
		long  = `List the regions where you can run Fly Machines, grouped by area, with each
region's name and code and whether Managed Postgres is available there.
Deprecated regions are left out. Use a region code with flags such as
--region. --json prints the regions as JSON. No login is needed, so you can
pick a region before signing up.`
	)

	// The regions list is public, so this runs before sign-up: an agent can
	// pick a region for a new user before they have an account.
	cmd = command.New("regions", short, long, runRegions)

	cmd.Args = cobra.NoArgs
	flag.Add(cmd, flag.JSONOutput())

	return
}

func runRegions(ctx context.Context) error {
	flapsClient := flapsutil.ClientFromContext(ctx)
	regionsRes, err := flapsClient.GetRegions(ctx)
	if err != nil {
		return fmt.Errorf("failed retrieving regions: %w", err)
	}
	regions := regionsRes.Regions

	// Filter out deprecated regions
	regions = lo.Filter(regions, func(r fly.Region, _ int) bool {
		return !r.Deprecated
	})

	sort.Slice(regions, func(i, j int) bool {
		return regions[i].Name < regions[j].Name
	})

	io := iostreams.FromContext(ctx)
	out := io.Out
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(out, regions)
	}

	var rows [][]string
	regionGroups := lo.GroupBy(regions, func(item fly.Region) fly.GeoRegion { return item.GeoRegion })
	keys := lo.Keys(regionGroups)
	slices.SortFunc(keys, func(a, b fly.GeoRegion) int { return cmp.Compare(a, b) })
	for _, key := range keys {
		regionGroup := regionGroups[key]
		rows = append(rows, []string{""})
		rows = append(rows, []string{io.ColorScheme().Underline(key.String())})
		for _, region := range regionGroup {
			rows = append(rows, []string{
				region.Name,
				region.Code,
				lo.Ternary(region.MPGAvailable, io.ColorScheme().SuccessIcon(), ""),
			})
		}
	}

	return render.Table(out, "", rows, "Name", "Code", "MPG")
}
