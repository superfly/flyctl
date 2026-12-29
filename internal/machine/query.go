package machine

import (
	"context"

	"github.com/samber/lo"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/flapsutil"
)

func ListActive(ctx context.Context, appName string) ([]*fly.Machine, error) {
	machines, _, err := ListActiveWithMissingConfigs(ctx, appName)

	return machines, err
}

// ListActiveWithMissingConfigs also reports active Machine IDs omitted from
// ListActive because their full config was unavailable.
func ListActiveWithMissingConfigs(ctx context.Context, appName string) ([]*fly.Machine, []string, error) {
	flapsClient := flapsutil.ClientFromContext(ctx)

	machines, err := flapsClient.List(ctx, appName, "")
	if err != nil {
		return nil, nil, err
	}

	var missing []string
	machines = lo.Filter(machines, func(m *fly.Machine, _ int) bool {
		if !m.IsActive() || m.IsReleaseCommandMachine() || m.IsFlyAppsConsole() {
			return false
		}
		if m.Config == nil {
			missing = append(missing, m.ID)
			return false
		}

		return true
	})

	return machines, missing, nil
}
