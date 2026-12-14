package mpg

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	cmdv2 "github.com/superfly/flyctl/internal/command/mpg/v2"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/mpgutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/requestauth"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/iostreams"
)

func newCreate() *cobra.Command {
	const (
		short = "Create a Managed Postgres cluster"
		long  = `Create a Managed Postgres cluster and wait until it's ready, then print
its connection string, including the password. The plan sets the
cluster's CPU, memory and monthly price.

The name, organization, region and plan come from --name, --org (or
FLY_ORG), --region and --plan, or you're asked for them in a terminal. If
your only organization is your personal one, it's used without asking.
Without a terminal, --name and --region are required, so is --org unless
FLY_ORG is set or you only have a personal organization, and the plan
defaults to Basic if the organization can use it, otherwise to the cheapest
plan the organization can use (for example, Developer for Free organizations).
If flyctl can't fetch the organization's plans, it defaults to Basic.
` + "`fly mpg plans`" + ` lists the plans; ` + "`fly platform regions`" + ` marks the regions
where Managed Postgres is available (mpg_available in --json).

The connection string reaches the cluster only over your organization's
private network, from its apps. To connect from this machine, run
` + "`fly mpg proxy`" + ` and use the cluster through localhost.

With --json, progress goes to stderr and stdout gets one JSON object once
the cluster is ready, with the keys id, name, organization, region, plan,
volume_size_gb, postgis, connection_string (private network only),
proxy_command, proxy_connection_string and dashboard_url. The
proxy_connection_string works while proxy_command runs; both use local port
16380, so change the port in both if it's taken.

You can stop waiting with Ctrl+C; the cluster keeps provisioning. Then use
` + "`fly mpg status`" + ` to check on it and ` + "`fly mpg attach`" + ` to connect an app.`
	)

	cmd := command.New("create", short, long, runCreate,
		command.RequireSession,
		requireMacaroonToken,
	)
	cmd.Example = `  fly mpg create --name my-db --org my-org --region iad
  fly mpg create --name my-db --org my-org --region iad --plan Launch --volume-size 50
  fly mpg create --name my-db --org my-org --region iad --json`

	flag.Add(
		cmd,
		flag.JSONOutput(),
		flag.YesNoop(),
		flag.Region(),
		flag.Org(),
		flag.String{
			Name:        "name",
			Shorthand:   "n",
			Description: "The name of your Postgres cluster",
		},
		flag.Bool{
			Name:        "v2",
			Description: "Deprecated: Managed Postgres clusters are always created on v2",
			Default:     true,
			Hidden:      true,
		},
		flag.String{
			Name:        "plan",
			Description: "The plan to use for the Postgres cluster: " + planNames() + " (fly mpg plans lists them)",
		},
		flag.Int{
			Name:        "volume-size",
			Description: "Initial volume size in GB. Defaults to the plan's size.",
		},
		flag.Bool{
			Name:        "enable-postgis-support",
			Description: "Enable PostGIS for the Postgres cluster",
			Default:     false,
		},
		flag.Int{
			Name:        "pg-major-version",
			Description: "The major version of Postgres to use for the Postgres cluster. Supported versions are " + mpgutil.SupportedPGMajorVersionsText() + ".",
			Default:     mpgutil.DefaultPGMajorVersion,
		},
	)

	return cmd
}

// warnIfV2FlagUsed tells the user that --v2 no longer does anything. The flag is
// kept so scripts passing it keep working, since cobra rejects unknown flags.
func warnIfV2FlagUsed(ctx context.Context) {
	if !flag.IsSpecified(ctx, "v2") {
		return
	}

	io := iostreams.FromContext(ctx)
	fmt.Fprintln(io.ErrOut, io.ColorScheme().Yellow("The '--v2' flag is deprecated and no longer has any effect. Managed Postgres clusters are always created on v2."))
}

func runCreate(ctx context.Context) error {
	var (
		io      = iostreams.FromContext(ctx)
		appName = flag.GetString(ctx, "name")
		err     error
	)

	warnIfV2FlagUsed(ctx)

	if appName == "" {
		// If no name is provided, try to get the app name from context
		if appName = appconfig.NameFromContext(ctx); appName != "" {
			// If we have an app name, use it to create a default database name
			appName = appName + "-db"
		} else {
			// If no app name is available, prompt for a name
			appName, err = tracing.WorkflowStepWithCode(ctx, "select_cluster_name", tracing.WorkflowErrorPrompt, func(ctx context.Context) (string, error) {
				return prompt.SelectAppNameWithMsg(ctx, "Choose a database name:")
			})
			if err != nil {
				return err
			}
		}
	}

	org, err := tracing.WorkflowStepWithCode(ctx, "select_organization", tracing.WorkflowErrorOrganizationLookup, prompt.Org)
	if err != nil {
		return err
	}

	pgMajorVersion := flag.GetInt(ctx, "pg-major-version")
	if err := mpgutil.ValidatePGMajorVersion(pgMajorVersion); err != nil {
		return tracing.WithWorkflowErrorCode(err, tracing.WorkflowErrorMPGVersionInvalid)
	}

	// For ui-ex request we need the real org slug
	slug := org.Slug
	if org.Slug == "personal" {
		slug = org.RawSlug
	}

	// Plan selection and validation
	plan, ok := planKey(flag.GetString(ctx, "plan"))
	if !ok {
		if !io.IsInteractive() && flag.IsSpecified(ctx, "plan") {
			return tracing.WithWorkflowErrorCode(fmt.Errorf("unknown plan %q; valid plans are %s (fly mpg plans lists the ones your organization can use)", flag.GetString(ctx, "plan"), planNames()), tracing.WorkflowErrorMPGPlanInvalid)
		}

		plans, err := tracing.WorkflowStepWithCode(ctx, "lookup_plans", tracing.WorkflowErrorMPGPlanLookup, func(ctx context.Context) ([]flaps.ManagedPostgresPlan, error) {
			return availablePlans(requestauth.WithOrganizations(ctx, org.InternalNumericID), slug)
		})
		if err != nil {
			if len(plans) == 0 || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			if io.IsInteractive() {
				fmt.Fprintf(io.ErrOut, "Warning: %v. Listing every plan; your organization may not be able to use all of them.\n", err)
			} else {
				fmt.Fprintf(io.ErrOut, "Warning: %v. Defaulting to Basic; pass --plan to choose.\n", err)
			}
		}
		plan = defaultPlan(plans)
		if io.IsInteractive() {
			options, keys, defaultOption := planPromptOptions(plans, plan)
			var selectedIndex int
			if err := tracing.WorkflowPhaseWithCode(ctx, "select_plan", tracing.WorkflowErrorPrompt, func(ctx context.Context) error {
				return prompt.Select(ctx, &selectedIndex, "Select a plan for your Managed Postgres cluster", defaultOption, options...)
			}); err != nil {
				return err
			}
			plan = keys[selectedIndex]
		}
	}

	params := &cmdv2.CreateClusterParams{
		Name:           appName,
		OrgSlug:        slug,
		OrgID:          org.InternalNumericID,
		Plan:           plan,
		PGMajorVersion: pgMajorVersion,
		PostGISEnabled: flag.GetBool(ctx, "enable-postgis-support"),
		JSONOutput:     config.FromContext(ctx).JSONOutput,
	}

	// Without --volume-size no size is sent, so the API gives the cluster
	// its plan's own default disk size.
	if flag.IsSpecified(ctx, "volume-size") {
		params.StorageInGb = flag.GetInt(ctx, "volume-size")
	}

	planDetails := MPGPlans[plan]

	return cmdv2.RunCreate(ctx, org.RawSlug, params, &cmdv2.CreatePlanDisplay{
		Name:       planDetails.Name,
		CPU:        planDetails.CPU,
		Memory:     planDetails.Memory,
		PricePerMo: planDetails.PricePerMo,
	})
}

// planPromptOptions uses the same selected default as non-interactive creation.
func planPromptOptions(plans []flaps.ManagedPostgresPlan, defaultPlan string) (options, keys []string, defaultOption string) {
	for _, p := range plans {
		details, ok := MPGPlans[p.Plan]
		if !ok {
			continue
		}
		option := fmt.Sprintf("%s: %s, %s RAM, $%d/mo", details.Name, details.CPU, details.Memory, details.PricePerMo)
		options = append(options, option)
		keys = append(keys, p.Plan)
		if p.Plan == defaultPlan {
			defaultOption = option
		}
	}

	return
}

// planKey returns the MPGPlans key for a plan given by its key or its name
// (Developer for dev-256), in any case. The keys are what the API expects, so
// "performance" has to find "Performance" (#4612) rather than be lowercased.
func planKey(name string) (string, bool) {
	name = strings.TrimSpace(name)
	for key, details := range MPGPlans {
		if strings.EqualFold(key, name) || strings.EqualFold(details.Name, name) {
			return key, true
		}
	}

	return "", false
}

// planNames lists the plans, cheapest first, by the names --plan takes.
func planNames() string {
	keys := slices.SortedFunc(maps.Keys(MPGPlans), func(a, b string) int {
		return cmp.Compare(MPGPlans[a].PricePerMo, MPGPlans[b].PricePerMo)
	})

	names := make([]string, 0, len(keys))
	for _, key := range keys {
		// A plan whose name isn't its key, like Developer (dev-256), is
		// listed by its key, capitalized like the others: Dev-256.
		name := MPGPlans[key].Name
		if !strings.EqualFold(name, key) {
			name = strings.ToUpper(key[:1]) + key[1:]
		}
		names = append(names, name)
	}

	return strings.Join(names, ", ")
}
