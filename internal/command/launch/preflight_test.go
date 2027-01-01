package launch

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
)

// Ensure the image launch fixture identifies a stalled lookup even if
// name selection would normally tolerate the lookup error and continue.
func TestPreflightPlanningStall(t *testing.T) {
	for _, phase := range []string{"organization", "app name", "placement"} {
		t.Run(phase, func(t *testing.T) {
			e := newManifestEnv()
			ctx, _, stderr := e.launchContext(t, t.TempDir(), "--name", "fixture", "--org", "personal", "--image", "nginx", "--region", "lhr", "--internal-port", "80", "--ha=false")
			t.Setenv("FLY_PREFLIGHT_LAUNCH_PHASES", "1")
			client := flapsutil.ClientFromContext(ctx).(*mock.FlapsClient)
			switch phase {
			case "organization":
				uiexutil.ClientFromContext(ctx).(*mock.UiexClient).ListOrganizationsFunc = func(ctx context.Context, _ bool) ([]uiex.Organization, error) { <-ctx.Done(); return nil, ctx.Err() }
			case "app name":
				client.GetAppFunc = func(ctx context.Context, _ string) (*flaps.App, error) { <-ctx.Done(); return nil, ctx.Err() }
			case "placement":
				client.GetPlacementsFunc = func(ctx context.Context, _ *flaps.GetPlacementsRequest) ([]flaps.RegionPlacement, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				}
			}
			synctest.Test(t, func(t *testing.T) {
				parent, cancel := context.WithTimeout(ctx, time.Minute)
				defer cancel()
				start := time.Now()
				_, _, err := buildManifest(parent, nil, &recoverableErrorBuilder{})
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.ErrorContains(t, err, phase)
				require.NoError(t, parent.Err())
				require.Equal(t, 20*time.Second, time.Since(start))
				require.Contains(t, stderr.String(), "preflight launch: "+phase)
				require.Empty(t, e.created)
			})
		})
	}
}
