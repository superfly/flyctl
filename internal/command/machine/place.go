package machine

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/docker/go-units"
	"github.com/spf13/cobra"
	"github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/orgs"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newPlace() (cmd *cobra.Command) {
	const (
		long = `Ask the platform how a batch of Fly Machines would be placed across
regions, without creating anything, and print the machine count it
returns for each region. The defaults are a performance-1x guest and any region; use
` + "`--count`" + `, ` + "`--region`" + `, the VM size flags and the volume flags to describe
what you want to place.

The organization comes from ` + "`--org`" + ` or ` + "`FLY_ORG`" + `, or from the app set by
` + "`FLY_APP`" + ` or ` + "`fly.toml`" + `. With none of these, you pick an organization in a
terminal.`
		short = "Simulate Machine placements"
	)

	cmd = command.New("place", short, long, runPlace,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)

	cmd.Args = cobra.NoArgs
	flag.Add(cmd,
		flag.AppConfig(),
		flag.JSONOutput(),
		flag.Org(),
		flag.VMSizeFlags,
		flag.Int{
			Name:        "count",
			Description: "number of machines to place",
		},
		flag.String{
			Name:        "region",
			Shorthand:   "r",
			Description: "comma-delimited list of regions to place machines",
		},
		flag.String{Name: "volume-name", Description: "name of the volume to place machines"},
		flag.Int{Name: "volume-size", Description: "size of the desired volume to place machines"},
		flag.StringSlice{
			Name:        "weights",
			Description: "comma-delimited list of key=value weights to adjust placement preferences. e.g., 'region=5,spread=10'",
		},
	)

	return
}

func runPlace(ctx context.Context) error {
	flapsClient := flapsutil.ClientFromContext(ctx)
	guest := &fly.MachineGuest{}
	err := guest.SetSize("performance-1x")
	if err != nil {
		return err
	}
	guest, err = flag.GetMachineGuest(ctx, guest)
	if err != nil {
		return err
	}

	orgSlug := flag.GetOrg(ctx)
	if orgSlug == "" {
		appName := appconfig.NameFromContext(ctx)
		if appName == "" {
			org, err := orgs.OrgFromFlagOrSelect(ctx)
			if err != nil {
				return err
			}
			orgSlug = org.Slug
		} else {
			app, err := flapsutil.ClientFromContext(ctx).GetApp(ctx, appName)
			if err != nil {
				return err
			}
			orgSlug = app.Organization.Slug
		}
	}

	weights, err := getWeights(ctx)
	if err != nil {
		return err
	}
	region := flag.GetRegion(ctx)
	if region == "" {
		region = "any"
	}
	regions, err := flapsClient.GetPlacements(ctx, &flaps.GetPlacementsRequest{
		ComputeRequirements: guest,
		Region:              region,
		Count:               uint64(flag.GetInt(ctx, "count")),
		VolumeName:          flag.GetString(ctx, "volume-name"),
		VolumeSizeBytes:     uint64(flag.GetInt(ctx, "volume-size") * units.GB),
		Weights:             weights,
		Org:                 orgSlug,
	})
	if err != nil {
		return fmt.Errorf("failed getting machine placements: %w", err)
	}
	slices.SortFunc(regions, func(a, b flaps.RegionPlacement) int { return cmp.Compare(a.Region, b.Region) })

	io := iostreams.FromContext(ctx)
	out := io.Out
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(out, regions)
	}

	var rows [][]string
	for _, region := range regions {
		count := fmt.Sprint(region.Count)
		row := []string{region.Region, count}
		rows = append(rows, row)
	}
	cols := []string{"Region", "Count"}

	return render.Table(out, "", rows, cols...)
}

func getWeights(ctx context.Context) (*flaps.Weights, error) {
	weightStr := flag.GetStringSlice(ctx, "weights")
	if len(weightStr) == 0 {
		return nil, nil
	}
	weights := make(flaps.Weights)
	for _, weight := range weightStr {
		parts := strings.SplitN(weight, "=", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid weight: %q", weight)
		}
		w, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid weight: %q", weight)
		}
		weights[parts[0]] = w
	}

	return &weights, nil
}
