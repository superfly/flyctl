package cmdv2

import (
	"context"
	"fmt"
	"time"

	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	mpgv2 "github.com/superfly/flyctl/internal/uiex/mpg/v2"
	"github.com/superfly/flyctl/iostreams"
)

const statusClusterWaking = flaps.StatusCode("cluster_waking")

// notChangedHint goes with a write the API refused because the cluster isn't
// updated yet. The API checks that before it writes.
const notChangedHint = "Nothing was changed."

// notUpdatedYet reports whether the API answered that the cluster can't do
// this yet (status "maintenance_required").
func notUpdatedYet(err error) bool {
	return flaps.IsMaintenanceRequiredError(err)
}

// withNotChangedHint adds notChangedHint to a write's error.
func withNotChangedHint(err error) error {
	if notUpdatedYet(err) {
		return flyerr.WithSuggestion(err, notChangedHint)
	}

	return err
}

// whileWaking runs call again while the API answers that the cluster is
// waking up, for as long as GetAwakeClusterById waits for credentials. The
// API answers that before the request reaches the database, so a write is
// safe to send again. After the wait it returns the API's own error.
func whileWaking[T any](ctx context.Context, clusterID string, call func(context.Context) (T, error)) (T, error) {
	wait := mpgv2.WakeWaitFromContext(ctx)
	deadline := time.Now().Add(wait.Timeout)
	announced := false

	for {
		result, err := call(ctx)
		if !flapsutil.HasErrorStatusCode(err, statusClusterWaking) || time.Until(deadline) <= 0 {
			return result, err
		}

		if !announced {
			fmt.Fprintf(iostreams.FromContext(ctx).ErrOut, "Cluster %s is paused and waking up, waiting for it...\n", clusterID)
			announced = true
		}

		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-time.After(wait.Interval):
		}
	}
}

// writeWhileWaking is whileWaking for a call that returns only an error.
// Every write uses it.
func writeWhileWaking(ctx context.Context, clusterID string, call func(context.Context) error) error {
	_, err := whileWaking(ctx, clusterID, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, call(ctx)
	})

	return err
}
