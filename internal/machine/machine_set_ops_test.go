package machine

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func newTestMachineSet(client *mock.FlapsClient, ids ...string) *machineSet {
	ios, _, _, _ := iostreams.Test()
	machines := make([]*fly.Machine, 0, len(ids))
	for _, id := range ids {
		machines = append(machines, &fly.Machine{ID: id})
	}
	ms := NewMachineSet(client, ios, "test-app", machines, false)
	for _, m := range ms.machines {
		m.(*leasableMachine).retryDelay = func(time.Duration) time.Duration { return time.Millisecond }
	}

	return ms
}

func TestMachineSetAcquireLeases(t *testing.T) {
	t.Run("empty set", func(t *testing.T) {
		ms := newTestMachineSet(&mock.FlapsClient{})
		assert.True(t, ms.IsEmpty())
		assert.NoError(t, ms.AcquireLeases(t.Context(), time.Minute))
	})

	t.Run("all succeed", func(t *testing.T) {
		client := &mock.FlapsClient{
			AcquireLeaseFunc: func(_ context.Context, _ string, id string, _ *int) (*fly.MachineLease, error) {
				return successLease("nonce-"+id, ""), nil
			},
		}
		ms := newTestMachineSet(client, "a", "b")
		require.NoError(t, ms.AcquireLeases(t.Context(), time.Minute))
		for _, m := range ms.GetMachines() {
			assert.True(t, m.HasLease(), m.Machine().ID)
		}
	})

	t.Run("a failure releases the leases already taken", func(t *testing.T) {
		var mu sync.Mutex
		released := map[string]string{}
		client := &mock.FlapsClient{
			AcquireLeaseFunc: func(_ context.Context, _ string, id string, _ *int) (*fly.MachineLease, error) {
				if id == "bad" {
					return nil, errors.New("held")
				}
				return successLease("nonce-"+id, ""), nil
			},
			ReleaseLeaseFunc: func(ctx context.Context, _ string, id, nonce string) error {
				mu.Lock()
				defer mu.Unlock()
				released[id] = nonce
				return nil
			},
		}
		ms := newTestMachineSet(client, "a", "bad", "c")
		err := ms.AcquireLeases(t.Context(), time.Minute)
		require.ErrorContains(t, err, "held")

		// The good machines may or may not have been leased before the errgroup
		// context was canceled; every lease that was taken must be released.
		for id, nonce := range released {
			assert.Equal(t, "nonce-"+id, nonce)
		}
		for _, m := range ms.GetMachines() {
			assert.False(t, m.HasLease(), "%s still holds a lease", m.Machine().ID)
		}
	})
}

func TestMachineSetReleaseLeasesIgnoresNotFound(t *testing.T) {
	client := &mock.FlapsClient{
		ReleaseLeaseFunc: func(_ context.Context, _ string, id, _ string) error {
			if id == "gone" {
				return &flaps.FlapsError{ResponseStatusCode: http.StatusNotFound}
			}
			return nil
		},
	}
	ms := newTestMachineSet(client, "a", "gone")
	for _, m := range ms.machines {
		m.(*leasableMachine).leaseNonce = "n"
	}
	assert.NoError(t, ms.ReleaseLeases(t.Context()))

	client.ReleaseLeaseFunc = func(context.Context, string, string, string) error { return errors.New("boom") }
	for _, m := range ms.machines {
		m.(*leasableMachine).leaseNonce = "n"
	}
	assert.ErrorContains(t, ms.ReleaseLeases(t.Context()), "error releasing leases on machines")
}

func TestWaitForMachineSetState(t *testing.T) {
	notFound := &flaps.FlapsError{ResponseStatusCode: http.StatusNotFound}

	t.Run("empty set", func(t *testing.T) {
		ids, err := newTestMachineSet(&mock.FlapsClient{}).WaitForMachineSetState(t.Context(), "started", time.Second, false, false)
		assert.NoError(t, err)
		assert.Nil(t, ids)
	})

	t.Run("all reach the state", func(t *testing.T) {
		client := &mock.FlapsClient{
			WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
		}
		ids, err := newTestMachineSet(client, "a", "b").WaitForMachineSetState(t.Context(), "started", time.Second, false, false)
		assert.NoError(t, err)
		assert.Nil(t, ids)
	})

	t.Run("not found is an error unless allowed", func(t *testing.T) {
		client := &mock.FlapsClient{
			WaitFunc: func(_ context.Context, _ string, id string, _ ...flaps.WaitOption) error {
				if id == "gone" {
					return notFound
				}
				return nil
			},
		}
		ms := newTestMachineSet(client, "a", "gone")

		ids, err := ms.WaitForMachineSetState(t.Context(), "stopped", time.Second, false, false)
		assert.ErrorContains(t, err, "error waiting for state on all machines")
		assert.Len(t, ids, 1)

		ids, err = ms.WaitForMachineSetState(t.Context(), "stopped", time.Second, false, true)
		assert.NoError(t, err)
		assert.Nil(t, ids)
	})

	t.Run("timeout reports each machine that did not arrive", func(t *testing.T) {
		client := &mock.FlapsClient{
			WaitFunc: func(ctx context.Context, _ string, _ string, _ ...flaps.WaitOption) error {
				<-ctx.Done()
				return ctx.Err()
			},
		}
		ids, err := newTestMachineSet(client, "a", "b").WaitForMachineSetState(t.Context(), "started", 20*time.Millisecond, false, false)
		require.Error(t, err)
		require.Len(t, ids, 2)
		for _, id := range ids {
			assert.Contains(t, id, "timeout reached waiting for machine")
		}
	})
}
