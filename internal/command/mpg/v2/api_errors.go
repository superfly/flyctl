package cmdv2

import (
	"context"
	"errors"
	"fmt"
	"net/http"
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

// clusterWaking reports whether err is the API's answer for a waking cluster,
// a 409, or a 503 when the wake-up request failed. Any other status can come
// from a proxy, after the call may have applied.
func clusterWaking(err error) bool {
	var flapsErr *flaps.FlapsError
	if !errors.As(err, &flapsErr) {
		return false
	}
	switch flapsErr.ResponseStatusCode {
	case http.StatusConflict, http.StatusServiceUnavailable:
		return flapsutil.HasErrorStatusCode(err, statusClusterWaking)
	default:
		return false
	}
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
		if !clusterWaking(err) || time.Until(deadline) <= 0 {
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
func writeWhileWaking(ctx context.Context, clusterID string, call func(context.Context) error) error {
	_, err := whileWaking(ctx, clusterID, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, call(ctx)
	})

	return err
}

// apiCallError describes a failed Machines API call about a cluster that was
// found a moment ago. what is "failed to <do something>". write is whether
// the call changes anything.
func apiCallError(what, clusterID string, write bool, err error) error {
	if err == nil {
		return nil
	}

	var flapsErr *flaps.FlapsError
	if !errors.As(err, &flapsErr) {
		return fmt.Errorf("%s: %w", what, err)
	}
	if flapsutil.IsMissingRoute(err) {
		return &apiRefusalError{msg: what + ": the Machines API doesn't offer this yet", err: err}
	}

	// The API's own text, without the "failed to ..." fly-go puts in front.
	message := apiErrorMessage(flapsErr)
	refusal := &apiRefusalError{msg: what + ": " + message, err: err}
	switch {
	case notUpdatedYet(err):
		if write {
			return withNotChangedHint(refusal)
		}

		return refusal
	case flapsErr.ResponseStatusCode == http.StatusNotFound && message == "Cluster not found",
		flapsErr.ResponseStatusCode == http.StatusGone:
		return clusterRequestError(what, clusterID, err)
	default:
		return refusal
	}
}

// useLegacyAPI reports whether a public API error means the call should go to
// the older API: the Machines API has no such route, or doesn't know the
// cluster. A 404 that names something else, such as "User not found", is the
// API's own answer.
func useLegacyAPI(err error) bool {
	var flapsErr *flaps.FlapsError
	if !errors.As(err, &flapsErr) || flapsErr.ResponseStatusCode != http.StatusNotFound {
		return false
	}

	return flapsutil.IsMissingRoute(err) || apiErrorMessage(flapsErr) == "Cluster not found"
}
