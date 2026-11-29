package status

import (
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
)

func TestGetImage(t *testing.T) {
	type testcase struct {
		name     string
		machines []*fly.Machine
		expected string
	}

	cases := []testcase{
		{
			name:     "2 machines with different images",
			expected: "library/redis:latest",
			machines: []*fly.Machine{
				{
					ImageRef: fly.MachineImageRef{
						Repository: "library/redis",
						Tag:        "latest",
					},
					Config: &fly.MachineConfig{
						Metadata: map[string]string{
							fly.MachineConfigMetadataKeyFlyReleaseVersion: "2",
						},
					},
				},
				{
					ImageRef: fly.MachineImageRef{
						Repository: "library/nginx",
						Tag:        "latest",
					},
					Config: &fly.MachineConfig{
						Metadata: map[string]string{
							fly.MachineConfigMetadataKeyFlyReleaseVersion: "1",
						},
					},
				},
			},
		},
		{
			name:     "2 machines with same images",
			expected: "library/nginx:latest",
			machines: []*fly.Machine{
				{
					ImageRef: fly.MachineImageRef{
						Repository: "library/nginx",
						Tag:        "latest",
					},
					Config: &fly.MachineConfig{
						Metadata: map[string]string{
							fly.MachineConfigMetadataKeyFlyReleaseVersion: "2",
						},
					},
				},
				{
					ImageRef: fly.MachineImageRef{
						Repository: "library/nginx",
						Tag:        "latest",
					},
					Config: &fly.MachineConfig{
						Metadata: map[string]string{
							fly.MachineConfigMetadataKeyFlyReleaseVersion: "1",
						},
					},
				},
			},
		},
	}

	for _, tc := range cases {
		img, err := getImage(tc.machines)
		require.NoError(t, err)
		require.Equal(t, tc.expected, img, tc.name)
	}
}

// FLYCTL-1P3: a machine whose host isn't reporting ok has no config.
func TestIsQuorumMetWithoutConfig(t *testing.T) {
	pg := func(id, region string) *fly.Machine {
		return &fly.Machine{ID: id, Region: region, State: fly.MachineStateStarted, Config: &fly.MachineConfig{Env: map[string]string{"PRIMARY_REGION": "ord"}}}
	}

	t.Run("first machine has no config", func(t *testing.T) {
		machines := []*fly.Machine{
			{ID: "unreachable", Region: "ord", State: fly.MachineStateStarted, HostStatus: "unreachable"},
			pg("a", "ord"),
			pg("b", "ord"),
		}
		ok, note := isQuorumMet(machines)
		require.True(t, ok, note)
	})

	t.Run("no machine has config", func(t *testing.T) {
		machines := []*fly.Machine{{ID: "unreachable", Region: "ord", HostStatus: "unreachable"}}
		require.NotPanics(t, func() { isQuorumMet(machines) })
	})
}
