package machine

import (
	"context"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/flapsutil"
)

func ListActive(ctx context.Context, appName string) ([]*fly.Machine, error) {
	inventory, err := ListActiveInventory(ctx, appName)

	return inventory.WithConfig, err
}

// ListActiveWithMissingConfigs also reports active Machine IDs omitted from
// ListActive because their full config was unavailable.
func ListActiveWithMissingConfigs(ctx context.Context, appName string) ([]*fly.Machine, []string, error) {
	inventory, err := ListActiveInventory(ctx, appName)

	return inventory.WithConfig, inventory.MissingConfigIDs, err
}

type ActiveInventory struct {
	WithConfig        []*fly.Machine
	MissingConfigIDs  []string
	HasLaunchMachines bool
}

// ListActiveInventory recognizes Launch Machines by their metadata even when
// an unreachable host can't supply the full config.
func ListActiveInventory(ctx context.Context, appName string) (ActiveInventory, error) {
	flapsClient := flapsutil.ClientFromContext(ctx)

	machines, err := flapsClient.List(ctx, appName, "")
	if err != nil {
		return ActiveInventory{}, err
	}

	inventory := ActiveInventory{WithConfig: make([]*fly.Machine, 0, len(machines))}
	for _, m := range machines {
		if !m.IsActive() || m.IsReleaseCommandMachine() || m.IsFlyAppsConsole() {
			continue
		}
		if m.IsFlyAppsPlatform() {
			inventory.HasLaunchMachines = true
		}
		if m.Config == nil {
			inventory.MissingConfigIDs = append(inventory.MissingConfigIDs, m.ID)
			continue
		}
		inventory.WithConfig = append(inventory.WithConfig, m)
	}

	return inventory, nil
}
