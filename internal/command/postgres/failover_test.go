package postgres

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestStartFlexMachineRetriesIncompleteStopCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		starts := 0
		client := &mock.FlapsClient{
			StartFunc: func(context.Context, string, string, string) (*fly.MachineStartResponse, error) {
				starts++
				if starts == 1 {
					return nil, &flaps.FlapsError{
						ResponseStatusCode: 412,
						OriginalError:      errors.New("machine still active, refusing to start"),
					}
				}

				return &fly.MachineStartResponse{}, nil
			},
			GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
				return &fly.Machine{State: "stopped"}, nil
			},
		}
		ctx := flapsutil.NewContextWithClient(t.Context(), client)

		_, err := startFlexMachine(ctx, "pg-app", "machine", "lease")
		require.NoError(t, err)
		assert.Equal(t, 2, starts)
	})
}

func TestStartFlexMachineAcceptsConcurrentStart(t *testing.T) {
	client := &mock.FlapsClient{
		StartFunc: func(context.Context, string, string, string) (*fly.MachineStartResponse, error) {
			return nil, &flaps.FlapsError{
				ResponseStatusCode: 412,
				OriginalError:      errors.New("machine still active, refusing to start"),
			}
		},
		GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
			return &fly.Machine{State: "started"}, nil
		},
	}
	ctx := flapsutil.NewContextWithClient(t.Context(), client)

	response, err := startFlexMachine(ctx, "pg-app", "machine", "lease")
	require.NoError(t, err)
	require.NotNil(t, response)
}

func TestStartFlexMachineWaitsForConcurrentStart(t *testing.T) {
	waits := 0
	client := &mock.FlapsClient{
		StartFunc: func(context.Context, string, string, string) (*fly.MachineStartResponse, error) {
			return nil, &flaps.FlapsError{
				ResponseStatusCode: 409,
				OriginalError:      errors.New("machine still attempting to start"),
			}
		},
		WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error {
			waits++
			return nil
		},
	}
	ctx := flapsutil.NewContextWithClient(t.Context(), client)

	response, err := startFlexMachine(ctx, "pg-app", "machine", "lease")
	require.NoError(t, err)
	require.NotNil(t, response)
	assert.Equal(t, 1, waits)
}

func TestStartFlexMachineDoesNotRetryUnrelatedErrors(t *testing.T) {
	starts := 0
	wantErr := &flaps.FlapsError{ResponseStatusCode: 412, OriginalError: errors.New("machine is being replaced")}
	client := &mock.FlapsClient{
		StartFunc: func(context.Context, string, string, string) (*fly.MachineStartResponse, error) {
			starts++
			return nil, wantErr
		},
	}
	ctx := flapsutil.NewContextWithClient(t.Context(), client)

	_, err := startFlexMachine(ctx, "pg-app", "machine", "lease")
	assert.ErrorIs(t, err, wantErr)
	assert.Equal(t, 1, starts)
}

func TestHandleFlexFailoverFailureLeavesStartedLeaderAlone(t *testing.T) {
	leader := &fly.Machine{
		ID:     "leader",
		State:  "started",
		Checks: []*fly.MachineCheckStatus{{Name: "role", Status: fly.Passing, Output: "primary"}},
	}
	client := &mock.FlapsClient{
		GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
			return leader, nil
		},
		FindLeaseFunc: func(context.Context, string, string) (*fly.MachineLease, error) {
			t.Fatal("must not release or reacquire a lease for an already-started leader")
			return nil, nil
		},
		StartFunc: func(context.Context, string, string, string) (*fly.MachineStartResponse, error) {
			t.Fatal("must not start an already-started leader")
			return nil, nil
		},
	}
	io, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), io)
	ctx = flapsutil.NewContextWithClient(ctx, client)

	err := handleFlexFailoverFail(ctx, &flaps.App{Name: "pg-app"}, []*fly.Machine{leader})
	require.NoError(t, err)
}

func TestHandleFlexFailoverFailurePreservesReplacementLease(t *testing.T) {
	leader := &fly.Machine{
		ID: "leader", LeaseNonce: "original",
		Checks: []*fly.MachineCheckStatus{{Name: "role", Status: fly.Passing, Output: "primary"}},
	}
	currentNonce := "replacement"
	leaseConflict := &flaps.FlapsError{ResponseStatusCode: 409, OriginalError: errors.New("lease mismatch")}
	client := &mock.FlapsClient{
		GetFunc: func(context.Context, string, string) (*fly.Machine, error) {
			return &fly.Machine{ID: leader.ID, State: "stopped"}, nil
		},
		FindLeaseFunc: func(context.Context, string, string) (*fly.MachineLease, error) {
			return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: currentNonce}}, nil
		},
		ReleaseLeaseFunc: func(_ context.Context, _, _, nonce string) error {
			if nonce != currentNonce {
				return leaseConflict
			}
			currentNonce = ""

			return nil
		},
		StartFunc: func(_ context.Context, _, _, nonce string) (*fly.MachineStartResponse, error) {
			assert.Equal(t, "original", nonce)
			if nonce != currentNonce {
				return nil, leaseConflict
			}

			return &fly.MachineStartResponse{}, nil
		},
	}
	io, _, _, _ := iostreams.Test()
	ctx := flapsutil.NewContextWithClient(iostreams.NewContext(t.Context(), io), client)

	err := handleFlexFailoverFail(ctx, &flaps.App{Name: "pg-app"}, []*fly.Machine{leader})
	assert.ErrorIs(t, err, leaseConflict)
	assert.Equal(t, "replacement", currentNonce)
}
