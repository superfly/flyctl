package v2

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// Credentials statuses ui-ex reports for a cluster that is paused, pausing or
// resuming, whose credentials can't be read until it runs again.
const (
	// CredentialsStatusWaking: the cluster is on its way up, or will be once
	// a lookup finds it paused and asks for its resume, so a later lookup
	// can succeed.
	CredentialsStatusWaking = "waking"
	// CredentialsStatusPaused: the cluster stays down until it is resumed.
	CredentialsStatusPaused = "paused"
)

var (
	// ErrClusterWaking is returned when a cluster is still waking after the wait.
	ErrClusterWaking = errors.New("the cluster is still waking up, which is taking longer than usual; it keeps waking, so try again in a minute or two")
	// ErrClusterPaused is returned for a paused cluster a lookup doesn't wake.
	ErrClusterPaused = errors.New("the cluster is paused and a connection won't wake it, so its credentials can't be read; this is usually a billing hold on its organization, and the cluster resumes once that is resolved")
)

// WakeWait is how long GetAwakeClusterById waits for a waking cluster, and
// how often it looks.
type WakeWait struct {
	Timeout  time.Duration
	Interval time.Duration
}

// The interval is the Retry-After ui-ex sends with a waking cluster.
var defaultWakeWait = WakeWait{Timeout: 45 * time.Second, Interval: 5 * time.Second}

type wakeWaitContextKey struct{}

// WithWakeWait returns a context in which GetAwakeClusterById waits as wait
// says instead of its default.
func WithWakeWait(ctx context.Context, wait WakeWait) context.Context {
	return context.WithValue(ctx, wakeWaitContextKey{}, wait)
}

func wakeWaitFromContext(ctx context.Context) WakeWait {
	if wait, ok := ctx.Value(wakeWaitContextKey{}).(WakeWait); ok {
		return wait
	}

	return defaultWakeWait
}

// GetAwakeClusterById is GetClusterById for callers that need the cluster's
// credentials. While ui-ex reports the cluster waking it looks again, until
// the wait's timeout (45 seconds unless WithWakeWait set another), and says
// so once on out. It returns ErrClusterWaking when the cluster is still
// waking after that, and ErrClusterPaused for a pause the lookup doesn't wake.
func GetAwakeClusterById(ctx context.Context, client ClientV2, id string, out io.Writer) (GetClusterResponse, error) {
	wait := wakeWaitFromContext(ctx)
	deadline := time.Now().Add(wait.Timeout)
	announced := false

	for {
		response, err := client.GetClusterById(ctx, id)
		if err != nil {
			return response, err
		}

		switch response.Credentials.Status {
		case CredentialsStatusPaused:
			return response, ErrClusterPaused
		case CredentialsStatusWaking:
		default:
			return response, nil
		}

		left := time.Until(deadline)
		if left <= 0 {
			return response, ErrClusterWaking
		}

		if !announced {
			fmt.Fprintf(out, "Cluster %s is paused and waking up, waiting for it...\n", id)
			announced = true
		}

		select {
		case <-ctx.Done():
			return response, ctx.Err()
		case <-time.After(min(wait.Interval, left)):
		}
	}
}
