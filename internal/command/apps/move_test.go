package apps

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/iostreams"
)

func TestMoveReportsMachineUpdateFailures(t *testing.T) {
	denied := errors.New("update denied")
	for _, tc := range []struct {
		name   string
		failed []string
		want   string
	}{
		{"all updated", nil, ""},
		{"one fails, the rest are still updated", []string{"m1"}, "1 of 2 Machines were not updated"},
		{"all fail", []string{"m1", "m2"}, "2 of 2 Machines were not updated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Machines start on v1; an accepted update moves them to v2.
			machine := func(id, version string) *fly.Machine {
				return &fly.Machine{ID: id, Version: version, State: fly.MachineStateStopped, Config: &fly.MachineConfig{}}
			}
			var updated []string
			ios, _, _, _ := iostreams.Test()
			ctx := flapsutil.NewContextWithClient(iostreams.NewContext(t.Context(), ios), &mock.FlapsClient{
				UpdateFunc: func(_ context.Context, _ string, in fly.LaunchMachineInput, _ string) (*fly.Machine, error) {
					updated = append(updated, in.ID)
					if slices.Contains(tc.failed, in.ID) {
						return nil, denied
					}

					return machine(in.ID, "v2"), nil
				},
				WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
				GetFunc:  func(_ context.Context, _, id string) (*fly.Machine, error) { return machine(id, "v2"), nil },
			})

			err := updateMovedMachines(ctx, "app", []*fly.Machine{machine("m1", "v1"), machine("m2", "v1")}, true, nil)
			require.Equal(t, []string{"m1", "m2"}, updated)
			if tc.want == "" {
				require.NoError(t, err)

				return
			}
			require.ErrorIs(t, err, denied)
			require.ErrorContains(t, err, tc.want)
			for _, id := range tc.failed {
				// Named once: mach.Update's error already carries the ID.
				require.Equal(t, 1, strings.Count(err.Error(), id), err.Error())
			}
		})
	}
}

// finishMove must update every Machine even when an earlier post-move step
// failed: the app has already moved, so skipping the updates would strand
// the Machines in the old org, and re-running the move can't reach them.
func TestFinishMoveUpdatesMachinesDespiteStepFailure(t *testing.T) {
	denied := errors.New("update denied")
	for _, tc := range []struct {
		name    string
		stepErr error
		failed  []string
		want    string
	}{
		{"no failures", nil, nil, ""},
		{"step fails, machines still update", errors.New("failed to move statics bucket"), nil, "failed to move statics bucket"},
		{"step fails and a machine update fails", errors.New("failed to move statics bucket"), []string{"m1"}, "failed to move statics bucket"},
		{"machines fail, no step error", nil, []string{"m1", "m2"}, "2 of 2 Machines were not updated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			machine := func(id, version string) *fly.Machine {
				return &fly.Machine{ID: id, Version: version, State: fly.MachineStateStopped, Config: &fly.MachineConfig{}}
			}
			var updated []string
			ios, _, _, _ := iostreams.Test()
			ctx := flapsutil.NewContextWithClient(iostreams.NewContext(t.Context(), ios), &mock.FlapsClient{
				UpdateFunc: func(_ context.Context, _ string, in fly.LaunchMachineInput, _ string) (*fly.Machine, error) {
					updated = append(updated, in.ID)
					if slices.Contains(tc.failed, in.ID) {
						return nil, denied
					}

					return machine(in.ID, "v2"), nil
				},
				WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
				GetFunc:  func(_ context.Context, _, id string) (*fly.Machine, error) { return machine(id, "v2"), nil },
			})

			app := &flaps.App{Name: "app"}
			org := &uiex.Organization{Name: "org"}
			err := finishMove(ctx, ios, app, org, []*fly.Machine{machine("m1", "v1"), machine("m2", "v1")}, true, nil, tc.stepErr)
			// Every Machine is updated, even when a step failed.
			require.Equal(t, []string{"m1", "m2"}, updated)
			if tc.want == "" {
				require.NoError(t, err)

				return
			}
			require.ErrorContains(t, err, "moved app to org, but")
			require.ErrorContains(t, err, tc.want)
			for _, id := range tc.failed {
				require.ErrorContains(t, err, id)
			}
			if len(tc.failed) > 0 {
				// movedButErr flattens errors to text on purpose, so the
				// denied error is only visible in the message, not the chain.
				require.ErrorContains(t, err, "update denied")
			}
		})
	}
}

func TestMoveStopsUpdatingMachinesWhenCancelled(t *testing.T) {
	ios, _, _, _ := iostreams.Test()
	ctx, cancel := context.WithCancel(iostreams.NewContext(t.Context(), ios))
	var updated []string
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		UpdateFunc: func(_ context.Context, _ string, in fly.LaunchMachineInput, _ string) (*fly.Machine, error) {
			updated = append(updated, in.ID)
			cancel() // The user presses Ctrl-C during the first update.

			return nil, context.Canceled
		},
	})

	machines := []*fly.Machine{
		{ID: "m1", Config: &fly.MachineConfig{}},
		{ID: "m2", Config: &fly.MachineConfig{}},
		{ID: "m3", Config: &fly.MachineConfig{}},
	}
	err := updateMovedMachines(ctx, "app", machines, true, nil)
	require.Equal(t, []string{"m1"}, updated)
	require.ErrorContains(t, err, "3 of 3 Machines were not updated")
	require.ErrorContains(t, err, "stopped before updating 2 Machines")
}

// The CLI exits 127 without printing anything for an error that wraps
// context.Canceled, and 126 for DeadlineExceeded. Once the app has moved, the
// user must always see the error, so movedButErr must not wrap either.
func TestMovedButErrIsAlwaysPrinted(t *testing.T) {
	app := &flaps.App{Name: "app"}
	org := &uiex.Organization{Name: "org"}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		err := movedButErr(app, org, fmt.Errorf("1 of 1 Machines were not updated:\n%w", cause))
		require.NotErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "moved app to org, but 1 of 1 Machines were not updated")
	}
}
