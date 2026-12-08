package mpg

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
)

// availablePlans returns known plans in local price order. A failed lookup
// returns the full local catalog and the error so callers can explain the fallback.
func availablePlans(ctx context.Context, orgSlug string) ([]flaps.ManagedPostgresPlan, error) {
	plans, err := flapsutil.ClientFromContext(ctx).ListManagedPostgresPlans(ctx, orgSlug)
	if err != nil {
		plans = make([]flaps.ManagedPostgresPlan, 0, len(MPGPlans))
		for key := range MPGPlans {
			plans = append(plans, flaps.ManagedPostgresPlan{Plan: key})
		}
	}
	if len(plans) == 0 {
		return nil, fmt.Errorf("no Managed Postgres plans available for organization %s", orgSlug)
	}
	known := make([]flaps.ManagedPostgresPlan, 0, len(plans))
	for _, p := range plans {
		// The API's plan names don't all match the MPGPlans keys' case (#4612).
		if key, ok := planKey(p.Plan); ok {
			p.Plan = key
			known = append(known, p)
		}
	}
	plans = known
	if len(plans) == 0 {
		return nil, fmt.Errorf("Managed Postgres plans for organization %s are not supported by this flyctl version; upgrade flyctl", orgSlug)
	}

	sort.Slice(plans, func(i, j int) bool { return MPGPlans[plans[i].Plan].PricePerMo < MPGPlans[plans[j].Plan].PricePerMo })

	return plans, err
}

// defaultPlan prefers Basic and otherwise picks the cheapest available plan.
// plans must be nonempty and in local price order, as returned by availablePlans.
func defaultPlan(plans []flaps.ManagedPostgresPlan) string {
	for _, p := range plans {
		if p.Plan == "basic" {
			return p.Plan
		}
	}

	return plans[0].Plan
}

// PlanDetails holds the details for each managed postgres plan.
type PlanDetails struct {
	Name       string
	CPU        string
	Memory     string
	PricePerMo int
	// DefaultDiskGB is the disk a new cluster on the plan gets. The API
	// rejects a disk over the plan's maximum (5 GB for Developer).
	DefaultDiskGB int
}

// DefaultDiskGB returns the disk size a new cluster on plan gets.
func DefaultDiskGB(plan string) int {
	if d := MPGPlans[plan].DefaultDiskGB; d > 0 {
		return d
	}

	return 10
}

var MPGPlans = map[string]PlanDetails{
	"dev-256": {
		Name:       "Developer",
		CPU:        "Shared x 1",
		Memory:     "256 MB",
		PricePerMo: 4,
		// The API's default for the plan, which includes up to 5 GB.
		DefaultDiskGB: 1,
	},
	"basic": {
		Name:       "Basic",
		CPU:        "Shared x 2",
		Memory:     "1 GB",
		PricePerMo: 38,
	},
	"starter": {
		Name:       "Starter",
		CPU:        "Shared x 2",
		Memory:     "2 GB",
		PricePerMo: 72,
	},
	"launch": {
		Name:       "Launch",
		CPU:        "Performance x 2",
		Memory:     "8 GB",
		PricePerMo: 282,
	},
	"scale": {
		Name:       "Scale",
		CPU:        "Performance x 4",
		Memory:     "32 GB",
		PricePerMo: 962,
	},
	"Performance": {
		Name:       "Performance",
		CPU:        "Performance x 8",
		Memory:     "64 GB",
		PricePerMo: 1922,
	},
}

// DefaultPlanForOrg returns the plan fly mpg create would default to for the
// organization: Basic if it can use it, otherwise the cheapest plan it can use
// (Developer for Free organizations). ctx must carry the organization's
// request auth (requestauth.WithOrganizations). It returns no plan and the
// error if the organization has no plans or the lookup was canceled. If the
// lookup fails otherwise, it returns Basic and the error, so callers can warn
// and carry on.
func DefaultPlanForOrg(ctx context.Context, orgSlug string) (string, error) {
	plans, err := availablePlans(ctx, orgSlug)
	if err != nil && (len(plans) == 0 || errors.Is(err, context.Canceled)) {
		return "", err
	}

	return defaultPlan(plans), err
}
