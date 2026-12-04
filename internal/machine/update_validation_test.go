package machine

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestUpdateRejectsInvalidGuestBeforeCallingAPI(t *testing.T) {
	for _, tc := range []struct {
		name        string
		guest       fly.MachineGuest
		reason      invalidConfigReason
		description string
		suggestion  string
	}{
		{
			name:        "unknown CPU kind",
			guest:       fly.MachineGuest{CPUKind: "turbo", CPUs: 1, MemoryMB: 256},
			reason:      invalidCpuKind,
			description: "The CPU kind given: turbo, is not valid",
			suggestion:  "Valid values are [performance shared]",
		},
		{
			name:        "CPU count not offered",
			guest:       fly.MachineGuest{CPUKind: "shared", CPUs: 3, MemoryMB: 768},
			reason:      invalidNumCPUs,
			description: "For the CPU kind shared, 3 CPUs is not valid",
			suggestion:  "Valid numbers are [1 2 4 6 8]",
		},
		{
			name:        "shared memory not a 256MiB step",
			guest:       fly.MachineGuest{CPUKind: "shared", CPUs: 1, MemoryMB: 300},
			reason:      invalidMemorySize,
			description: "300MiB of memory is not valid",
			suggestion:  "Memory size must be in a 256 MiB increment (256MiB would work)",
		},
		{
			name:       "performance memory not a 1GiB step",
			guest:      fly.MachineGuest{CPUKind: "performance", CPUs: 1, MemoryMB: 512},
			reason:     invalidMemorySize,
			suggestion: "Memory size must be in a 1024 MiB increment (1024MiB would work)",
		},
		{
			name:        "too little memory for the CPUs",
			guest:       fly.MachineGuest{CPUKind: "performance", CPUs: 2, MemoryMB: 1024},
			reason:      memoryTooLow,
			description: "For performance VMs with 2 CPUs, 1024MiB of memory is too low",
			suggestion:  "Try setting memory to a value >= 4096MiB",
		},
		{
			name:        "too much memory for the CPUs",
			guest:       fly.MachineGuest{CPUKind: "shared", CPUs: 1, MemoryMB: 4096},
			reason:      memoryTooHigh,
			description: "For shared VMs with 1 CPUs, 4096MiB of memory is too high",
			suggestion:  "Try setting memory to a value <= 2048MiB",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// No UpdateFunc: calling the API would panic.
			ctx := flapsutil.NewContextWithClient(t.Context(), &mock.FlapsClient{})
			ios, _, _, _ := iostreams.Test()
			ctx = iostreams.NewContext(ctx, ios)

			guest := tc.guest
			err := Update(ctx, "app", &fly.Machine{ID: "m1"}, &fly.LaunchMachineInput{Config: &fly.MachineConfig{Guest: &guest}})
			var invalid InvalidConfigErr
			require.True(t, errors.As(err, &invalid), "got %v", err)
			assert.Equal(t, tc.reason, invalid.Reason)
			if tc.description != "" {
				assert.Equal(t, tc.description, invalid.Description())
			}
			if tc.suggestion != "" {
				assert.Contains(t, invalid.Suggestion(), tc.suggestion)
			}
			assert.NotEmpty(t, invalid.DocURL())
		})
	}
}

func TestUpdateWrapsAPIError(t *testing.T) {
	boom := errors.New("boom")
	client := &mock.FlapsClient{
		UpdateFunc: func(_ context.Context, app string, in fly.LaunchMachineInput, nonce string) (*fly.Machine, error) {
			assert.Equal(t, "app", app)
			assert.Equal(t, "m1", in.ID)
			assert.Equal(t, "n1", nonce)
			return nil, boom
		},
	}
	ctx := flapsutil.NewContextWithClient(t.Context(), client)
	ios, _, _, _ := iostreams.Test()
	ctx = iostreams.NewContext(ctx, ios)

	guest := fly.MachineGuest{CPUKind: "shared", CPUs: 1, MemoryMB: 256}
	err := Update(ctx, "app", &fly.Machine{ID: "m1", LeaseNonce: "n1"}, &fly.LaunchMachineInput{Config: &fly.MachineConfig{Guest: &guest}})
	assert.ErrorIs(t, err, boom)
	assert.ErrorContains(t, err, "could not update machine m1")
}

func TestUpdateRequiresVersionInResponse(t *testing.T) {
	client := &mock.FlapsClient{
		UpdateFunc: func(context.Context, string, fly.LaunchMachineInput, string) (*fly.Machine, error) {
			return &fly.Machine{ID: "m1"}, nil
		},
	}
	ctx := flapsutil.NewContextWithClient(t.Context(), client)
	ios, _, _, _ := iostreams.Test()
	ctx = iostreams.NewContext(ctx, ios)

	err := Update(ctx, "app", &fly.Machine{ID: "m1"}, &fly.LaunchMachineInput{})
	assert.ErrorContains(t, err, "update response omitted version")
}
