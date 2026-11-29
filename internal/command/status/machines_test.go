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
	pg := func(id string) *fly.Machine {
		return &fly.Machine{ID: id, Region: "ord", State: fly.MachineStateStarted, Config: &fly.MachineConfig{Env: map[string]string{"PRIMARY_REGION": "ord"}}}
	}
	unreachable := func(id string) *fly.Machine {
		return &fly.Machine{ID: id, Region: "ord", State: fly.MachineStateStarted, HostStatus: "unreachable"}
	}

	t.Run("first machine has no config", func(t *testing.T) {
		ok, note := isQuorumMet([]*fly.Machine{unreachable("x"), pg("a"), pg("b")})
		require.True(t, ok, note)
	})

	t.Run("machines with no config don't count toward quorum", func(t *testing.T) {
		ok, note := isQuorumMet([]*fly.Machine{pg("a"), unreachable("x"), unreachable("y")})
		require.False(t, ok)
		require.Contains(t, note, `primary region "ord"`)
		require.Contains(t, note, "got 1")
	})

	t.Run("no machine has config", func(t *testing.T) {
		ok, note := isQuorumMet([]*fly.Machine{unreachable("x")})
		require.True(t, ok)
		require.Empty(t, note)
	})
}
