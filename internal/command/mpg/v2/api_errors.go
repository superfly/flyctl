package cmdv2

import (
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flyerr"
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
