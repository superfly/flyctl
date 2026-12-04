//go:build !windows

package machine

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
)

func TestRunMachineDestroyImageSelection(t *testing.T) {
	for _, answer := range []string{"n", "y"} {
		t.Run(answer, func(t *testing.T) {
			cmd := newDestroy()
			require.NoError(t, cmd.ParseFlags([]string{"--image", "app:target", "--force"}))
			ios, out, _ := mock.ConfirmationIO(answer)
			ctx := iostreams.NewContext(flag.NewContext(t.Context(), cmd.Flags()), ios)
			ctx = appconfig.WithName(ctx, "selected-app")
			calls := 0
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				ListActiveFunc: func(_ context.Context, app string) ([]*fly.Machine, error) {
					require.Equal(t, "selected-app", app)
					return []*fly.Machine{
						{ID: "target", State: "started", ImageRef: fly.MachineImageRef{Registry: "registry.example", Repository: "app", Tag: "target"}},
						{ID: "unrelated", State: "started", ImageRef: fly.MachineImageRef{Registry: "registry.example", Repository: "app", Tag: "other"}},
					}, nil
				},
				GetAppFunc: func(_ context.Context, app string) (*flaps.App, error) { return &flaps.App{Name: app}, nil },
				DestroyFunc: func(_ context.Context, app string, input fly.RemoveMachineInput, _ string) error {
					calls++
					require.Equal(t, "selected-app", app)
					require.Equal(t, "target", input.ID)
					require.True(t, input.Kill)
					return nil
				},
			})
			require.NoError(t, runMachineDestroy(ctx))
			if answer == "y" {
				require.Equal(t, 1, calls)
			} else {
				require.Zero(t, calls)
			}
			require.NotContains(t, out.String(), "unrelated has been destroyed")
		})
	}
}

// Without a terminal, --image needs --yes to destroy anything, and --yes
// destroys the matching machines without asking.
func TestRunMachineDestroyImageYesWithoutTerminal(t *testing.T) {
	for _, yes := range []bool{false, true} {
		t.Run(fmt.Sprintf("yes=%t", yes), func(t *testing.T) {
			cmd := newDestroy()
			args := []string{"--image", "app:target", "--force"}
			if yes {
				args = append(args, "--yes")
			}
			require.NoError(t, cmd.ParseFlags(args))
			ios, _, _, _ := iostreams.Test()
			ctx := iostreams.NewContext(flag.NewContext(t.Context(), cmd.Flags()), ios)
			ctx = appconfig.WithName(ctx, "selected-app")
			var destroyed []string
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				ListActiveFunc: func(context.Context, string) ([]*fly.Machine, error) {
					return []*fly.Machine{
						{ID: "target", State: "started", ImageRef: fly.MachineImageRef{Registry: "registry.example", Repository: "app", Tag: "target"}},
						{ID: "unrelated", State: "started", ImageRef: fly.MachineImageRef{Registry: "registry.example", Repository: "app", Tag: "other"}},
					}, nil
				},
				GetAppFunc: func(_ context.Context, app string) (*flaps.App, error) { return &flaps.App{Name: app}, nil },
				DestroyFunc: func(_ context.Context, _ string, input fly.RemoveMachineInput, _ string) error {
					destroyed = append(destroyed, input.ID)
					return nil
				},
			})

			err := runMachineDestroy(ctx)

			if yes {
				require.NoError(t, err)
				require.Equal(t, []string{"target"}, destroyed)
			} else {
				require.ErrorIs(t, err, prompt.ErrNonInteractive)
				require.ErrorContains(t, err, "--yes")
				require.Empty(t, destroyed)
			}
		})
	}
}

// --image checks every match before destroying any. Without a terminal, a
// run that matches nothing still needs --yes, as it did before --yes existed.
func TestRunMachineDestroyImageEdgeCases(t *testing.T) {
	stopped := &fly.Machine{ID: "stopped", State: "stopped", ImageRef: fly.MachineImageRef{Registry: "registry.example", Repository: "app", Tag: "target"}}
	started := &fly.Machine{ID: "started", State: "started", ImageRef: fly.MachineImageRef{Registry: "registry.example", Repository: "app", Tag: "target"}}

	for _, tc := range []struct {
		name     string
		args     []string
		machines []*fly.Machine
		wantErr  string
	}{
		{"no match without yes", []string{"--image", "app:typo"}, []*fly.Machine{stopped}, "--yes must be passed"},
		{"no match with yes", []string{"--image", "app:typo", "--yes"}, []*fly.Machine{stopped}, ""},
		{"started without force", []string{"--image", "app:target", "--yes"}, []*fly.Machine{stopped, started}, "nothing was destroyed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newDestroy()
			require.NoError(t, cmd.ParseFlags(tc.args))
			ios, _, _, _ := iostreams.Test()
			ctx := iostreams.NewContext(flag.NewContext(t.Context(), cmd.Flags()), ios)
			ctx = appconfig.WithName(ctx, "selected-app")
			var destroyed []string
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				ListActiveFunc: func(context.Context, string) ([]*fly.Machine, error) { return tc.machines, nil },
				GetAppFunc:     func(_ context.Context, app string) (*flaps.App, error) { return &flaps.App{Name: app}, nil },
				DestroyFunc: func(_ context.Context, _ string, input fly.RemoveMachineInput, _ string) error {
					destroyed = append(destroyed, input.ID)
					return nil
				},
			})

			err := runMachineDestroy(ctx)

			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			require.Empty(t, destroyed)
		})
	}
}
