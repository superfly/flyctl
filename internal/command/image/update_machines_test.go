package image

import (
	"cmp"
	"context"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestUpdateImageSkipsUnchangedMachines(t *testing.T) {
	const current = "registry.fly.io/test-app:current"

	machines := func(images ...string) (out []*fly.Machine) {
		for _, image := range images {
			out = append(out, &fly.Machine{
				ID:         "machine" + image[len(image)-1:],
				State:      "started",
				HostStatus: fly.HostStatusOk,
				Config:     &fly.MachineConfig{Image: image},
			})
		}

		return out
	}

	for _, tc := range []struct {
		name     string
		machines []*fly.Machine
		wantErr  string
		wantOut  string
	}{
		{"all current", machines(current, current), "", "No changes to apply"},
		// Getting past the first Machine shows as the prompt failing, since
		// the test has no terminal.
		{"one outdated", machines(current, "registry.fly.io/test-app:old"), "yes flag must be specified", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &mock.FlapsClient{
				ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) { return tc.machines, nil },
				AcquireLeaseFunc: func(context.Context, string, string, *int) (*fly.MachineLease, error) {
					return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: "nonce"}}, nil
				},
				ReleaseLeaseFunc: func(context.Context, string, string, string) error { return nil },
			}
			flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
			flags.Bool("yes", false, "")
			flags.Bool("skip-health-checks", false, "")
			flags.String("image", current, "")
			io, _, out, _ := iostreams.Test()
			ctx := iostreams.NewContext(t.Context(), io)
			ctx = flag.NewContext(ctx, flags)
			ctx = flapsutil.NewContextWithClient(ctx, client)

			err := updateImageForMachines(ctx, &flaps.App{Name: "test-app"})
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			require.Contains(t, out.String(), tc.wantOut)
		})
	}
}

func TestUpdateImageYes(t *testing.T) {
	const (
		repo    = "registry.fly.io/test-app"
		current = repo + ":current"
		digest  = "sha256:aaa"
		pin     = current + "@" + digest
	)

	for _, tc := range []struct {
		name, target, runningDigest string
		wantUpdates                 int
	}{
		{"automatic lookup already current", "", digest, 0},
		{"automatic lookup newer digest", "", "sha256:bbb", 1},
		{"same tag and digest", pin, digest, 0},
		{"no tag, same digest", repo + "@" + digest, digest, 0},
		{"different tag, same digest", repo + ":other@" + digest, digest, 1},
		{"same tag, different digest", pin, "sha256:bbb", 1},
		{"tag only", current, digest, 1},
		{"unknown digest", pin, "", 1},
		{"different repository", "registry.fly.io/other-app:current@" + digest, digest, 1},
		{"different registry", "docker.io/test-app:current@" + digest, digest, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			machine := &fly.Machine{
				ID:         "machine1",
				State:      "started",
				HostStatus: fly.HostStatusOk,
				ImageRef: fly.MachineImageRef{
					Registry:   "registry.fly.io",
					Repository: "test-app",
					Tag:        "current",
					Digest:     tc.runningDigest,
				},
				Config: &fly.MachineConfig{Image: current},
			}
			var updates int
			updated := &fly.Machine{ID: machine.ID, Version: "updated", State: "started"}
			client := &mock.FlapsClient{
				ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
					return []*fly.Machine{machine}, nil
				},
				AcquireLeaseFunc: func(context.Context, string, string, *int) (*fly.MachineLease, error) {
					return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: "nonce"}}, nil
				},
				ReleaseLeaseFunc: func(context.Context, string, string, string) error { return nil },
				UpdateFunc: func(_ context.Context, _ string, in fly.LaunchMachineInput, nonce string) (*fly.Machine, error) {
					updates++
					require.Equal(t, machine.ID, in.ID)
					require.Equal(t, cmp.Or(tc.target, pin), in.Config.Image)
					require.Equal(t, "nonce", nonce)

					return updated, nil
				},
				WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
				GetFunc:  func(context.Context, string, string) (*fly.Machine, error) { return updated, nil },
			}
			flags := newUpdate().Flags()
			require.NoError(t, flags.Set("yes", "true"))
			if tc.target != "" {
				require.NoError(t, flags.Set("image", tc.target))
			}
			io, _, out, _ := iostreams.Test()
			ctx := iostreams.NewContext(t.Context(), io)
			ctx = flag.NewContext(ctx, flags)
			ctx = flapsutil.NewContextWithClient(ctx, client)
			ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
				GetLatestImageDetailsFunc: func(context.Context, string, string) (*fly.ImageVersion, error) {
					require.Empty(t, tc.target)

					return &fly.ImageVersion{
						Registry:   "registry.fly.io",
						Repository: "test-app",
						Tag:        "current",
						Digest:     digest,
					}, nil
				},
			})

			require.NoError(t, updateImageForMachines(ctx, &flaps.App{Name: "test-app"}))
			require.Equal(t, tc.wantUpdates, updates)
			if tc.wantUpdates == 0 {
				require.Contains(t, out.String(), "No changes to apply")
			}
		})
	}
}
