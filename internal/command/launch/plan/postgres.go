package plan

import (
	"context"
	"fmt"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/command/mpg"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/mpgutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
)

type PostgresPlan struct {
	FlyPostgres     *FlyPostgresPlan     `json:"fly_postgres"`
	ManagedPostgres *ManagedPostgresPlan `json:"managed_postgres"`
}

func (p *PostgresPlan) Provider() any {
	if p == nil {
		return nil
	}
	if p.FlyPostgres != nil {
		return p.FlyPostgres
	}
	if p.ManagedPostgres != nil {
		return p.ManagedPostgres
	}

	return nil
}

// NormalizeDBFlag canonicalizes the --db flag to "true" (default postgres),
// "mpg" (managed postgres), "upg" (unmanaged postgres), or "" when postgres
// is disabled. The second return value is false for unrecognized values.
func NormalizeDBFlag(dbFlag string) (normalized string, ok bool) {
	switch dbFlag {
	case "", "false", "0", "no":
		return "", true
	case "true", "1", "yes":
		return "true", true
	case "mpg", "managed":
		return "mpg", true
	case "upg", "unmanaged", "legacy":
		return "upg", true
	default:
		return "", false
	}
}

// DefaultPostgres returns the default postgres configuration, with support for forcing postgres type and interactive region selection
func DefaultPostgres(ctx context.Context, plan *LaunchPlan, mpgEnabled bool) (PostgresPlan, error) {
	io := iostreams.FromContext(ctx)
	isInteractive := io != nil && io.IsInteractive()

	// Check the --db flag value to determine postgres type preference.
	// Unrecognized values were already rejected by validatePostgresFlags.
	dbFlag, _ := NormalizeDBFlag(flag.GetString(ctx, "db"))

	var forceType string
	switch dbFlag {
	case "mpg":
		forceType = "managed" // Force managed postgres
	case "upg":
		forceType = "unmanaged" // Force unmanaged postgres
	default:
		forceType = "default" // Default behavior for empty or unrecognized values
	}

	// If forced to use unmanaged postgres, use it regardless of mpgEnabled
	if forceType == "unmanaged" {
		return createFlyPostgresPlan(plan), nil
	}

	// If forced to use managed postgres, handle region availability
	if forceType == "managed" {
		return handleForcedManagedPostgres(ctx, plan)
	}

	// Normal flow: prefer managed if enabled and available
	if _, err := mpg.ResolveOrganizationSlug(ctx, plan.OrgSlug); err == nil && mpgEnabled {
		// 2025-08-06: only default to MPG in interactive for now, we should update this down the road
		validRegion, err := mpgutil.IsValidRegion(ctx, plan.RegionCode)
		if isInteractive {
			mpgPlan := defaultManagedPostgresPlan(ctx, plan.OrgSlug)
			if err == nil && validRegion {
				// Managed postgres is available in this region, use it
				return createManagedPostgresPlan(ctx, plan, mpgPlan), nil
			}

			// Offer to switch to a nearby region that supports managed postgres
			return handleInteractiveRegionSwitch(ctx, plan, mpgPlan)
		} else {
			// Non-interactive: log warning and fall back to FlyPostgres
			if io != nil && err == nil {
				if validRegion {
					fmt.Fprintf(io.ErrOut, "Warning: Using Unmanaged Postgres because non-interactive launch defaults to Unmanaged Postgres to maintain backwards compatibility for now\n")
				} else {
					fmt.Fprintf(io.ErrOut, "Warning: Using Unmanaged Postgres because Managed Postgres isn't yet available in region %s\n", plan.RegionCode)
				}
			}
		}
	}

	// Default to FlyPostgres
	fmt.Fprintf(io.ErrOut, "Deprecation Warning: We will soon default to Managed Postgres when launching new apps in compatible regions. Pass --db=mpg to use Managed Postgres now and --db=upg to use Unmanaged Postgres.\n")

	return createFlyPostgresPlan(plan), nil
}

// basicManagedPostgresPlan is the plan a launch offers when someone is there to
// confirm what it costs, or asks for Managed Postgres with --db=mpg.
const basicManagedPostgresPlan = "basic"

// defaultManagedPostgresPlan returns the Managed Postgres plan a launch uses
// when --db doesn't ask for Managed Postgres by name. --yes accepts the plan
// unseen and skips the question about the cluster's cost, so it gets the
// cheapest plan, Developer, when the organization can use it. If it can't, or
// the lookup fails, the launch keeps Basic as before.
func defaultManagedPostgresPlan(ctx context.Context, orgSlug string) string {
	if !flag.GetYes(ctx) {
		return basicManagedPostgresPlan
	}

	ok, err := mpg.PlanAvailable(ctx, orgSlug, mpgutil.DeveloperPlan)
	if err != nil {
		if io := iostreams.FromContext(ctx); io != nil {
			fmt.Fprintf(io.ErrOut, "Warning: couldn't check whether your organization can use the Managed Postgres Developer plan: %v. Using the Basic plan.\n", err)
		}

		return basicManagedPostgresPlan
	}
	if !ok {
		return basicManagedPostgresPlan
	}

	return mpgutil.DeveloperPlan
}

// createFlyPostgresPlan creates a FlyPostgres plan with default values
func createFlyPostgresPlan(plan *LaunchPlan) PostgresPlan {
	return PostgresPlan{
		FlyPostgres: &FlyPostgresPlan{
			// NOTE: Until Legacy Launch is removed, we have to maintain
			//       "%app_name%-db" as the app name for the database.
			//       (legacy launch does not have a single source-of-truth name for the db,
			//        so it constructs the name on-the-spot each time it needs it)
			AppName:    plan.AppName + "-db",
			VmSize:     "shared-cpu-1x",
			VmRam:      256,
			Nodes:      1,
			DiskSizeGB: 1,
			Price:      -1,
		},
	}
}

// createManagedPostgresPlan creates a managed postgres plan and displays cost information
func createManagedPostgresPlan(ctx context.Context, plan *LaunchPlan, planType string) PostgresPlan {
	io := iostreams.FromContext(ctx)

	// Display plan details if we have an IO context
	if io != nil && planType != "" {
		if planDetails, exists := mpg.MPGPlans[planType]; exists {
			colorize := io.ColorScheme()
			fmt.Fprintf(io.Out, "\nSelected Managed Postgres Plan: %s\n", colorize.Purple(planDetails.Name))
			fmt.Fprintf(io.Out, "  CPU: %s\n", planDetails.CPU)
			fmt.Fprintf(io.Out, "  Memory: %s\n", planDetails.Memory)
			fmt.Fprintf(io.Out, "  Price: $%d per month\n\n", planDetails.PricePerMo)
			fmt.Fprintf(io.Out, "Check out Managed Postgres pricing details at %s\n\n", colorize.Purple("https://fly.io/mpg"))
		}
	}

	return PostgresPlan{
		ManagedPostgres: &ManagedPostgresPlan{
			DbName:   plan.AppName + "-db",
			Region:   plan.RegionCode,
			Plan:     planType,
			DiskSize: managedPostgresDiskSize(planType),
		},
	}
}

// managedPostgresDiskSize is the disk size in GB a launch asks for. It asks for
// none on Developer, so the API gives the cluster that plan's own default, as
// fly mpg create does.
func managedPostgresDiskSize(planType string) int {
	if planType == mpgutil.DeveloperPlan {
		return 0
	}

	return 10
}

// handleForcedManagedPostgres handles the case where managed postgres is forced but may not be available
func handleForcedManagedPostgres(ctx context.Context, plan *LaunchPlan) (PostgresPlan, error) {
	io := iostreams.FromContext(ctx)

	if _, err := mpg.ResolveOrganizationSlug(ctx, plan.OrgSlug); err != nil {
		return createFlyPostgresPlan(plan), nil
	}

	validRegion, err := mpgutil.IsValidRegion(ctx, plan.RegionCode)

	if err == nil && validRegion {
		// Region supports managed postgres
		return createManagedPostgresPlan(ctx, plan, basicManagedPostgresPlan), nil
	}

	// Region doesn't support managed postgres
	isInteractive := io != nil && io.IsInteractive()
	if isInteractive {
		// Interactive: suggest switching to a supported region
		return handleInteractiveRegionSwitch(ctx, plan, basicManagedPostgresPlan)
	} else {
		// Non-interactive: fail with error
		availableCodes, _ := mpgutil.AvailableRegionCodes(ctx)

		return PostgresPlan{}, fmt.Errorf("managed postgres is not available in region %s. Available regions: %v", plan.RegionCode, availableCodes)
	}
}

// handleInteractiveRegionSwitch prompts user to switch to a region that supports managed postgres
func handleInteractiveRegionSwitch(ctx context.Context, plan *LaunchPlan, mpgPlan string) (PostgresPlan, error) {
	io := iostreams.FromContext(ctx)

	// Get available MPG regions
	availableRegions, err := mpgutil.AvailableRegions(ctx)
	if err != nil || len(availableRegions) == 0 {
		if io != nil {
			colorize := io.ColorScheme()
			fmt.Fprintf(io.ErrOut, "Warning: Unable to find regions that support Managed Postgres. %s\n", colorize.Yellow(fmt.Sprintf("Using Unmanaged Postgres in region %s", plan.RegionCode)))
		}

		return createFlyPostgresPlan(plan), nil
	}

	// Ask user if they want to switch regions
	if io != nil {
		colorize := io.ColorScheme()
		fmt.Fprintf(io.Out, "%s\n", colorize.Yellow(fmt.Sprintf("Managed Postgres is not available in region %s.", plan.RegionCode)))
	}

	confirmed, err := prompt.Confirm(ctx, "Would you like to switch to a region that supports Managed Postgres?")
	if err != nil || !confirmed {
		if io != nil {
			colorize := io.ColorScheme()
			fmt.Fprintf(io.ErrOut, "%s\n", colorize.Yellow(fmt.Sprintf("Using Unmanaged Postgres in region %s", plan.RegionCode)))
		}

		return createFlyPostgresPlan(plan), nil
	}

	// Present region options
	var regionOptions []string
	for _, region := range availableRegions {
		regionOptions = append(regionOptions, fmt.Sprintf("%s (%s)", region.Name, region.Code))
	}

	var selectedIndex int
	if err := prompt.Select(ctx, &selectedIndex, "Select a region for Managed Postgres", "", regionOptions...); err != nil {
		if io != nil {
			colorize := io.ColorScheme()
			fmt.Fprintf(io.ErrOut, "Failed to select region. %s\n", colorize.Yellow(fmt.Sprintf("Using Unmanaged Postgres in region %s", plan.RegionCode)))
		}

		return createFlyPostgresPlan(plan), nil
	}

	// Update the plan with the new region - this changes the overall app region,
	// not just the postgres region, so the entire app launches in the MPG-supported region
	selectedRegion := availableRegions[selectedIndex]
	plan.RegionCode = selectedRegion.Code

	if io != nil {
		fmt.Fprintf(io.Out, "Switched to region %s (%s) for Managed Postgres support.\nYour app will now launch in this region.\n", selectedRegion.Name, selectedRegion.Code)
	}

	return createManagedPostgresPlan(ctx, plan, mpgPlan), nil
}

type FlyPostgresPlan struct {
	AppName    string `json:"app_name"`
	VmSize     string `json:"vm_size"`
	VmRam      int    `json:"vm_ram"`
	Nodes      int    `json:"nodes"`
	DiskSizeGB int    `json:"disk_size_gb"`
	AutoStop   bool   `json:"auto_stop"`
	Price      int    `json:"price"`
}

func (p *FlyPostgresPlan) Guest() *fly.MachineGuest {
	guest := fly.MachineGuest{}
	guest.SetSize(p.VmSize)
	if p.VmRam != 0 {
		guest.MemoryMB = p.VmRam
	}

	return &guest
}

type ManagedPostgresPlan struct {
	DbName    string `json:"db_name"`
	Region    string `json:"region"`
	Plan      string `json:"plan"`
	DiskSize  int    `json:"disk_size"`
	ClusterID string `json:"cluster_id,omitempty"`
}

func (p *ManagedPostgresPlan) GetDbName(plan *LaunchPlan) string {
	if p.DbName == "" {
		return plan.AppName + "-db"
	}

	return p.DbName
}

func (p *ManagedPostgresPlan) GetRegion(plan *LaunchPlan) string {
	if p.Region == "" {
		return plan.RegionCode
	}

	return p.Region
}
