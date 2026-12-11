package scale

import (
	"context"
	"fmt"
	"github.com/superfly/flyctl/internal/tracing"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/samber/lo"
	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/completion"
)

func newScaleCount() *cobra.Command {
	const (
		short = "Change an app's VM count to the given value"
		long  = `Create or destroy Machines so a process group has the given count in each
selected region. For example, ` + "`fly scale count 4 --region ord,sjc`" + ` leaves
four Machines in ord and four in sjc. Without ` + "`--region`" + `, the count applies
to each region where the group has Machines; groups without Machines use
the primary region. Relative counts adjust each selected region, as in
` + "`fly scale count +1`" + ` or ` + "`fly scale count -- -1`" + `. Set several groups at
once with ` + "`fly scale count web=2 worker=1`" + `. Targets above
` + "`--max-per-region`" + ` are rejected.

fly prints the plan, including any volumes it will create or reuse, and
asks you to confirm. Pass ` + "`--yes`" + ` to skip the prompt; it's required without
a terminal. Scaling down destroys Machines.

For pricing, see https://docs.fly.io/about/pricing`
	)
	cmd := command.New("count [count]", short, long, runScaleCount,
		command.RequireSession,
		command.RequireAppName,
	)
	cmd.Args = cobra.MinimumNArgs(1)
	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.Yes(),
		flag.ProcessGroup("The process group to scale"),
		flag.Int{Name: "max-per-region", Description: "Max number of VMs per region", Default: -1},
		flag.String{Name: "region", Shorthand: "r", Description: "Comma separated list of regions to act on. Defaults to all regions where the group has machines", CompletionFn: completion.CompleteRegions},
		flag.Bool{Name: "with-new-volumes", Description: "New machines each get a new volume even if there are unattached volumes available"},
		flag.String{Name: "from-snapshot", Description: "Restore new volumes from a snapshot ID (e.g. vs_..., see 'fly volumes snapshots list'). The default is an empty volume"},
		flag.VMSizeFlags,
		flag.Env(),
	)

	return cmd
}

func runScaleCount(ctx context.Context) (err error) {
	defer func() { recordScaleFailure(ctx, err) }()
	appName := appconfig.NameFromContext(ctx)

	args := flag.Args(ctx)

	groupName := flag.GetProcessGroup(ctx)

	if groupName == "" {
		groupName = fly.MachineProcessGroupApp
	}

	groups, err := parseGroupCounts(args, groupName)
	if err != nil {
		return withScaleFailure(err, scaleInputInvalid, scaleFailureCounts{})
	}

	requested := slices.Sorted(maps.Keys(groups))
	appConfig, err := tracing.WorkflowStepWithCode(ctx, "load_configuration", tracing.WorkflowErrorScaleConfiguration, func(ctx context.Context) (*appconfig.Config, error) {
		return appconfig.FromRemoteAppForGroups(ctx, appName, requested)
	})
	if err != nil {
		return err
	}
	processNames := appConfig.ProcessNames()
	unknownNames := lo.Filter(requested, func(x string, _ int) bool {
		return !slices.Contains(processNames, x)
	})
	if len(unknownNames) > 0 {
		return withScaleFailure(fmt.Errorf(
			"Attempting to scale unknown process groups %v but valid names are %v.\n"+
				" Use `fly scale count COUNT --process-group=NAME` \n"+
				" or multi group syntax `fly scale count NAME1=COUNT1 NAME2=COUNT2 ...`",
			unknownNames,
			processNames,
		), scaleUnknownGroup, scaleFailureCounts{requestedGroups: new(len(requested)), validGroups: new(len(processNames)), unknownGroups: new(len(unknownNames))})
	}

	maxPerRegion := flag.GetInt(ctx, "max-per-region")

	return tracing.WorkflowPhaseWithCode(ctx, "apply_scale", tracing.WorkflowErrorScaleApply, func(ctx context.Context) error {
		return runMachinesScaleCount(ctx, appName, appConfig, groups, maxPerRegion)
	})
}

type groupCount struct{ absolute, relative int }
type groupCounts map[string]groupCount

func parseGroupCounts(args []string, defaultGroupName string) (groupCounts, error) {
	groups := make(groupCounts)
	apply := func(group string, countStr string) error {
		var count groupCount
		countNum, err := strconv.Atoi(countStr)
		if err != nil {
			return err
		}
		if strings.HasPrefix(countStr, "+") || strings.HasPrefix(countStr, "-") {
			if countNum == 0 {
				return fmt.Errorf("invalid relative scale count: %v", countStr)
			}
			count.relative = countNum
		} else {
			count.absolute = countNum
		}
		groups[group] = count

		return nil
	}

	// single numeric arg: fly scale count 3
	if len(args) == 1 {
		_ = apply(defaultGroupName, args[0]) // fall-through on error
	}

	// group labels: fly scale count web=X worker=Y
	if len(groups) < 1 {
		for _, arg := range args {
			parts := strings.Split(arg, "=")
			if len(parts) != 2 {
				return nil, fmt.Errorf("'%s' is not a valid process=count option", arg)
			}
			if err := apply(parts[0], parts[1]); err != nil {
				return nil, err
			}
		}
	}

	return groups, nil
}
