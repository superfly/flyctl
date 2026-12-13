package image

import (
	"context"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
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

func TestImageAlreadyCurrent(t *testing.T) {
	machine := &fly.Machine{ImageRef: fly.MachineImageRef{
		Registry:   "registry.fly.io",
		Repository: "test-app",
		Tag:        "current",
		Digest:     "sha256:aaa",
	}}

	for _, tc := range []struct {
		name  string
		image string
		want  bool
	}{
		{"same tag and digest", "registry.fly.io/test-app:current@sha256:aaa", true},
		{"different tag, same digest", "registry.fly.io/test-app:other@sha256:aaa", true},
		{"no tag, same digest", "registry.fly.io/test-app@sha256:aaa", true},
		{"same tag, different digest", "registry.fly.io/test-app:current@sha256:bbb", false},
		// A tag can be repointed at a newer image, so a tag-only
		// target must never be treated as already current.
		{"tag only", "registry.fly.io/test-app:current", false},
		{"different repository, same digest", "registry.fly.io/other-app:current@sha256:aaa", false},
		{"different registry, same digest", "docker.io/test-app:current@sha256:aaa", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, imageAlreadyCurrent(machine, tc.image))
		})
	}

	noDigest := &fly.Machine{ImageRef: fly.MachineImageRef{
		Registry:   "registry.fly.io",
		Repository: "test-app",
		Tag:        "current",
	}}
	require.False(t, imageAlreadyCurrent(noDigest, "registry.fly.io/test-app:current@sha256:aaa"))
	require.False(t, imageAlreadyCurrent(nil, "registry.fly.io/test-app:current@sha256:aaa"))
}

// With --yes there is no confirmation prompt to notice that nothing
// changed, so up-to-date Machines must be skipped before that point
// instead of being updated (and restarted) anyway.
func TestUpdateImageYesSkipsMachinesAlreadyOnTargetDigest(t *testing.T) {
	machine := &fly.Machine{
		ID:         "machine1",
		State:      "started",
		HostStatus: fly.HostStatusOk,
		ImageRef: fly.MachineImageRef{
			Registry:   "registry.fly.io",
			Repository: "test-app",
			Tag:        "current",
			Digest:     "sha256:aaa",
		},
		Config: &fly.MachineConfig{Image: "registry.fly.io/test-app:current@sha256:aaa"},
	}

	updates := 0
	client := &mock.FlapsClient{
		ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
			return []*fly.Machine{machine}, nil
		},
		AcquireLeaseFunc: func(context.Context, string, string, *int) (*fly.MachineLease, error) {
			return &fly.MachineLease{Data: &fly.MachineLeaseData{Nonce: "nonce"}}, nil
		},
		ReleaseLeaseFunc: func(context.Context, string, string, string) error { return nil },
		UpdateFunc: func(context.Context, string, fly.LaunchMachineInput, string) (*fly.Machine, error) {
			updates++

			return machine, nil
		},
	}
	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	flags.Bool("yes", true, "")
	flags.Bool("skip-health-checks", false, "")
	flags.String("image", "registry.fly.io/test-app:current@sha256:aaa", "")
	io, _, out, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), io)
	ctx = flag.NewContext(ctx, flags)
	ctx = flapsutil.NewContextWithClient(ctx, client)

	require.NoError(t, updateImageForMachines(ctx, &flaps.App{Name: "test-app"}))
	require.Contains(t, out.String(), "No changes to apply")
	require.Zero(t, updates)
}
