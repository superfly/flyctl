package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/command/deploycontext"
	"github.com/superfly/flyctl/internal/env"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/requestauth"
)

// A deprecated region can still accept creates for an organization with
// resources there, even in another app. Only the create can settle that.
func (md *machineDeployment) checkPrimaryRegion(ctx context.Context) error {
	region := flag.NormalizeRegion(md.appConfig.PrimaryRegion)
	if md.restartOnly || ctx.Value(deploycontext.IsFirstLaunchKey) == true || md.primaryRegionInUse {
		return nil
	}
	if len(region) != 3 || region == "any" || region == "usa" {
		return nil
	}

	diff := md.resolveProcessGroupChanges()
	newGroups := !md.updateOnly && len(diff.groupsNeedingMachines) > 0
	release := !md.skipReleaseCommand && md.appConfig.Deploy != nil && md.appConfig.Deploy.ReleaseCommand != ""
	canary := md.strategy == "canary" && !md.isFirstDeploy
	volumes := md.isFirstDeploy && len(md.appConfig.Mounts) > 0
	if !newGroups && !release && !canary && !volumes {
		return nil
	}

	// Don't warn when we already know of a resource that will stay there.
	for _, m := range md.machineSet.GetMachines() {
		if m.Machine().Region == region && diff.groupsToRemove[m.Machine().ProcessGroup()] == 0 {
			return nil
		}
	}

	// Bluegreen may have already listed the regions to verify missing groups.
	data := md.inventoryRegions
	if data == nil {
		scoped := requestauth.WithOrganizations(ctx, uint64(md.app.Organization.InternalNumericID))
		lookup, cancel := context.WithTimeout(fly.WithoutHTTPRetries(scoped), 2*time.Second)
		var err error
		data, err = md.flapsClient.GetRegions(lookup)
		cancel()
		if err != nil || data == nil {
			return ctx.Err()
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !slices.ContainsFunc(data.Regions, func(r fly.Region) bool {
		return r.Code == region && r.Deprecated
	}) {
		return nil
	}

	// Deploy removes obsolete groups before creating new ones. Removing the
	// last Machine in this region can itself make the next create ineligible.
	if newGroups && len(diff.machinesToRemove) != 0 {
		err := fmt.Errorf("deploy would remove existing Machines before creating new ones in deprecated region %s", region)
		hint := "Keep the old process groups until the new ones are running, or change the primary region. "

		return flyerr.Expected(flyerr.WithSuggestion(err, hint+regionAdvice(ctx)))
	}

	fmt.Fprintf(md.io.ErrOut, "Warning: Primary region %s is deprecated. Your organization may not be able to create Machines or volumes there.\n", region)
	if md.io.IsInteractive() && !env.IsCI() && !flag.GetYes(ctx) {
		ok, err := prompt.Confirmf(ctx, "Try deploying to %s anyway?", region)
		if err != nil {
			return err
		}
		if !ok {
			return flyerr.Expected(flyerr.WithSuggestion(errors.New("deployment cancelled"), regionAdvice(ctx)))
		}
	}

	return ctx.Err()
}

func regionAdvice(ctx context.Context) string {
	const choose = "Choose a region from `fly platform regions`. "
	if _, ok := flagctx.Lookup(ctx); ok && flag.GetString(ctx, "from-manifest") != "" {
		return choose + "Regenerate the deploy manifest with `--primary-region REGION` before resuming it."
	}

	return choose + "Set `primary_region` in fly.toml or retry with `fly deploy --primary-region REGION`. This does not move existing Machines or volumes."
}

func withRegionAdvice(ctx context.Context, err error) error {
	var apiErr *flaps.FlapsError
	if ctx.Value(deploycontext.IsFirstLaunchKey) != true && errors.As(err, &apiErr) && flyerr.IsDeprecatedRegionRefusal(apiErr) {
		return flyerr.WithSuggestion(err, regionAdvice(ctx))
	}

	return err
}
