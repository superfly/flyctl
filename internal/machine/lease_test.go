package machine

import (
	"context"
	"errors"
	"sort"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func leaseTestContext(t *testing.T, client *mock.FlapsClient) (context.Context, *iostreams.IOStreams) {
	t.Helper()
	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), ios)
	return flapsutil.NewContextWithClient(ctx, client), ios
}

func successLease(nonce, version string) *fly.MachineLease {
	return &fly.MachineLease{Status: "success", Data: &fly.MachineLeaseData{Nonce: nonce, Version: version}}
}

// releaseRecorder records which machine IDs had their lease released, with which nonce.
type releaseRecorder struct {
	mu       sync.Mutex
	released map[string]string
}

func (r *releaseRecorder) release(_ context.Context, _ string, id, nonce string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.released == nil {
		r.released = map[string]string{}
	}
	r.released[id] = nonce

	return nil
}

func TestAcquireLeaseSkipsRefetchWhenVersionMatches(t *testing.T) {
	client := &mock.FlapsClient{
		AcquireLeaseFunc: func(_ context.Context, app, id string, ttl *int) (*fly.MachineLease, error) {
			assert.Equal(t, "app", app)
			assert.Equal(t, "m1", id)
			assert.Equal(t, 120, *ttl)
			return successLease("n1", "v1"), nil
		},
	}
	ctx, _ := leaseTestContext(t, client)
	m, release, err := AcquireLease(ctx, "app", &fly.Machine{ID: "m1", Version: "v1"})
	require.NoError(t, err)
	assert.Equal(t, "n1", m.LeaseNonce)

	rec := &releaseRecorder{}
	client.ReleaseLeaseFunc = rec.release
	release()
	assert.Equal(t, map[string]string{"m1": "n1"}, rec.released)
}

func TestAcquireLeaseRefetchesWhenVersionChanged(t *testing.T) {
	client := &mock.FlapsClient{
		AcquireLeaseFunc: func(context.Context, string, string, *int) (*fly.MachineLease, error) {
			return successLease("n1", "v2"), nil
		},
		GetFunc: func(_ context.Context, _ string, id string) (*fly.Machine, error) {
			return &fly.Machine{ID: id, Version: "v2", State: "started"}, nil
		},
	}
	ctx, _ := leaseTestContext(t, client)
	m, release, err := AcquireLease(ctx, "app", &fly.Machine{ID: "m1", Version: "v1"})
	require.NoError(t, err)
	assert.Equal(t, "v2", m.Version, "the returned machine is the re-fetched one")
	assert.Equal(t, "n1", m.LeaseNonce)

	rec := &releaseRecorder{}
	client.ReleaseLeaseFunc = rec.release
	release()
	assert.Equal(t, map[string]string{"m1": "n1"}, rec.released)
}

func TestAcquireLeaseRefetchErrorStillReleasable(t *testing.T) {
	boom := errors.New("get failed")
	client := &mock.FlapsClient{
		AcquireLeaseFunc: func(context.Context, string, string, *int) (*fly.MachineLease, error) {
			return successLease("n1", "v2"), nil
		},
		GetFunc: func(context.Context, string, string) (*fly.Machine, error) { return nil, boom },
	}
	ctx, _ := leaseTestContext(t, client)
	m, release, err := AcquireLease(ctx, "app", &fly.Machine{ID: "m1", Version: "v1"})
	require.ErrorIs(t, err, boom)
	require.NotNil(t, m)

	rec := &releaseRecorder{}
	client.ReleaseLeaseFunc = rec.release
	release()
	assert.Equal(t, map[string]string{"m1": "n1"}, rec.released, "the lease taken before the failed GET must still be released")
}

func TestAcquireLeaseAPIError(t *testing.T) {
	client := &mock.FlapsClient{
		AcquireLeaseFunc: func(context.Context, string, string, *int) (*fly.MachineLease, error) {
			return nil, errors.New("lease held")
		},
	}
	ctx, _ := leaseTestContext(t, client)
	m, release, err := AcquireLease(ctx, "app", &fly.Machine{ID: "m1"})
	assert.ErrorContains(t, err, "failed to obtain lease: lease held")
	assert.Nil(t, m)
	release() // must be safe to call
}

func TestAcquireLeases(t *testing.T) {
	t.Run("skips unreachable hosts and releases the rest", func(t *testing.T) {
		var mu sync.Mutex
		var acquired []string
		client := &mock.FlapsClient{
			AcquireLeaseFunc: func(_ context.Context, _ string, id string, _ *int) (*fly.MachineLease, error) {
				mu.Lock()
				acquired = append(acquired, id)
				mu.Unlock()
				return successLease("nonce-"+id, ""), nil
			},
		}
		ctx, _ := leaseTestContext(t, client)
		machines := []*fly.Machine{
			{ID: "a", HostStatus: fly.HostStatusOk},
			{ID: "b", HostStatus: fly.HostStatusUnreachable},
			{ID: "c", HostStatus: fly.HostStatusOk},
		}
		got, release, err := AcquireLeases(ctx, "app", machines)
		require.NoError(t, err)
		require.Len(t, got, 3, "unreachable machines are still returned, just without a lease")
		sort.Strings(acquired)
		assert.Equal(t, []string{"a", "c"}, acquired)

		rec := &releaseRecorder{}
		client.ReleaseLeaseFunc = rec.release
		release()
		assert.Equal(t, map[string]string{"a": "nonce-a", "c": "nonce-c"}, rec.released)
	})

	t.Run("one failure returns an error and still releases the others", func(t *testing.T) {
		client := &mock.FlapsClient{
			AcquireLeaseFunc: func(_ context.Context, _ string, id string, _ *int) (*fly.MachineLease, error) {
				if id == "bad" {
					return nil, errors.New("held")
				}
				return successLease("nonce-"+id, ""), nil
			},
		}
		ctx, _ := leaseTestContext(t, client)
		// The failing machine is in the middle: the leases taken on the
		// machines after it must be released too.
		machines := []*fly.Machine{
			{ID: "a", HostStatus: fly.HostStatusOk},
			{ID: "bad", HostStatus: fly.HostStatusOk},
			{ID: "c", HostStatus: fly.HostStatusOk},
		}
		_, release, err := AcquireLeases(ctx, "app", machines)
		require.ErrorContains(t, err, "failed to obtain lease: held")

		rec := &releaseRecorder{}
		client.ReleaseLeaseFunc = rec.release
		release()
		assert.Equal(t, map[string]string{"a": "nonce-a", "c": "nonce-c"}, rec.released)
	})

	t.Run("a failed re-read after leasing still releases that lease", func(t *testing.T) {
		client := &mock.FlapsClient{
			AcquireLeaseFunc: func(_ context.Context, _ string, id string, _ *int) (*fly.MachineLease, error) {
				return successLease("nonce-"+id, "v2"), nil
			},
			GetFunc: func(_ context.Context, _, id string) (*fly.Machine, error) {
				if id == "stale" {
					return nil, errors.New("get failed")
				}
				return &fly.Machine{ID: id, Version: "v2"}, nil
			},
		}
		ctx, _ := leaseTestContext(t, client)
		machines := []*fly.Machine{
			{ID: "a", Version: "v1", HostStatus: fly.HostStatusOk},
			{ID: "stale", Version: "v1", HostStatus: fly.HostStatusOk},
			{ID: "c", Version: "v1", HostStatus: fly.HostStatusOk},
		}
		_, release, err := AcquireLeases(ctx, "app", machines)
		require.ErrorContains(t, err, "get failed")

		rec := &releaseRecorder{}
		client.ReleaseLeaseFunc = rec.release
		release()
		assert.Equal(t, map[string]string{"a": "nonce-a", "stale": "nonce-stale", "c": "nonce-c"}, rec.released)
	})
}

func TestReleaseLease(t *testing.T) {
	t.Run("no nonce is a no-op", func(t *testing.T) {
		ctx, _ := leaseTestContext(t, &mock.FlapsClient{})
		releaseLease(ctx, "app", nil)
		releaseLease(ctx, "app", &fly.Machine{ID: "m1"})
	})

	t.Run("canceled context still releases", func(t *testing.T) {
		rec := &releaseRecorder{}
		client := &mock.FlapsClient{
			ReleaseLeaseFunc: func(ctx context.Context, app, id, nonce string) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				return rec.release(ctx, app, id, nonce)
			},
		}
		ctx, ios := leaseTestContext(t, client)
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		releaseLease(ctx, "app", &fly.Machine{ID: "m1", LeaseNonce: "n1"})
		assert.Equal(t, map[string]string{"m1": "n1"}, rec.released)
		assert.Contains(t, ios.Out.(interface{ String() string }).String(), "Releasing lease for machine m1")
	})

	t.Run("lease not found is quiet, other errors are reported", func(t *testing.T) {
		err := errors.New("lease not found")
		client := &mock.FlapsClient{
			ReleaseLeaseFunc: func(context.Context, string, string, string) error { return err },
		}
		ctx, ios := leaseTestContext(t, client)
		out := ios.Out.(interface{ String() string })
		releaseLease(ctx, "app", &fly.Machine{ID: "m1", LeaseNonce: "n1"})
		assert.Empty(t, out.String())

		err = errors.New("boom")
		releaseLease(ctx, "app", &fly.Machine{ID: "m1", LeaseNonce: "n1"})
		assert.Contains(t, out.String(), "failed to release lease for machine m1: boom")
	})
}
