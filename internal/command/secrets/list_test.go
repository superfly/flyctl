package secrets

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	fly "github.com/superfly/fly-go"
)

func TestComputeSecretStatus(t *testing.T) {
	releaseTime := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	secretUpdated := releaseTime.Add(-time.Hour)
	updatedAtStr := secretUpdated.Format(time.RFC3339)

	secret := fly.AppSecret{
		Name:      "MY_SECRET",
		Digest:    "digest",
		UpdatedAt: &updatedAtStr,
	}

	machines := []*fly.Machine{
		{
			ID:    "m1",
			State: "started",
			Config: &fly.MachineConfig{
				Metadata: map[string]string{
					fly.MachineConfigMetadataKeyFlyReleaseVersion: "100",
				},
			},
		},
		{
			ID:    "m2",
			State: "started",
			Config: &fly.MachineConfig{
				Metadata: map[string]string{
					fly.MachineConfigMetadataKeyFlyReleaseVersion: "100",
				},
			},
		},
	}

	releaseTimestamps := map[string]time.Time{
		"100": releaseTime,
	}

	vc := buildVersionCounts(machines, releaseTimestamps)
	assert.Equal(t, StatusDeployed, computeSecretStatus(secret, vc))
}

func TestComputeSecretStatus_NotDeployed(t *testing.T) {
	releaseTime := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	secretUpdated := releaseTime.Add(time.Hour)
	updatedAtStr := secretUpdated.Format(time.RFC3339)

	secret := fly.AppSecret{
		Name:      "MY_SECRET",
		Digest:    "digest",
		UpdatedAt: &updatedAtStr,
	}

	machines := []*fly.Machine{
		{
			ID:    "m1",
			State: "started",
			Config: &fly.MachineConfig{
				Metadata: map[string]string{
					fly.MachineConfigMetadataKeyFlyReleaseVersion: "100",
				},
			},
		},
	}

	releaseTimestamps := map[string]time.Time{
		"100": releaseTime,
	}

	vc := buildVersionCounts(machines, releaseTimestamps)
	assert.Equal(t, StatusStaged, computeSecretStatus(secret, vc))
}

func TestComputeSecretStatus_PartiallyDeployed(t *testing.T) {
	releaseTime := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	secretUpdated := releaseTime.Add(-time.Minute)
	updatedAtStr := secretUpdated.Format(time.RFC3339)

	secret := fly.AppSecret{
		Name:      "MY_SECRET",
		Digest:    "digest",
		UpdatedAt: &updatedAtStr,
	}

	machines := []*fly.Machine{
		{
			ID:    "m1",
			State: "started",
			Config: &fly.MachineConfig{
				Metadata: map[string]string{
					fly.MachineConfigMetadataKeyFlyReleaseVersion: "100",
				},
			},
		},
		{
			ID:    "m2",
			State: "started",
			Config: &fly.MachineConfig{
				Metadata: map[string]string{
					fly.MachineConfigMetadataKeyFlyReleaseVersion: "101",
				},
			},
		},
	}

	releaseTimestamps := map[string]time.Time{
		"100": releaseTime,
		// 101 missing -> treated as not deployed on that machine
	}

	vc := buildVersionCounts(machines, releaseTimestamps)
	assert.Equal(t, StatusPartiallyDeployed, computeSecretStatus(secret, vc))
}

func TestComputeSecretStatus_UnknownScenarios(t *testing.T) {
	now := time.Now()
	nowStr := now.Format(time.RFC3339)
	secret := fly.AppSecret{
		Name:      "MY_SECRET",
		Digest:    "digest",
		UpdatedAt: &nowStr,
	}

	// empty versionCounts (no machines) -> staged
	emptyVC := buildVersionCounts(nil, nil)
	assert.Equal(t, StatusStaged, computeSecretStatus(secret, emptyVC))

	// missing updated_at -> unknown
	machineWithRelease := []*fly.Machine{
		{
			ID:    "m1",
			State: "started",
			Config: &fly.MachineConfig{
				Metadata: map[string]string{
					fly.MachineConfigMetadataKeyFlyReleaseVersion: "100",
				},
			},
		},
	}
	releases := map[string]time.Time{"100": now}
	vcWithRelease := buildVersionCounts(machineWithRelease, releases)
	assert.Equal(t, StatusUnknown, computeSecretStatus(fly.AppSecret{Name: "X", Digest: "d"}, vcWithRelease))
}

func TestSecretWithStatusJSON_Timestamps(t *testing.T) {
	createdAt := "2024-01-01T10:00:00Z"
	updatedAt := "2024-01-02T11:30:00Z"

	withDates, err := json.Marshal(SecretWithStatus{
		Name:      "MY_SECRET",
		Digest:    "digest",
		Status:    StatusDeployed,
		CreatedAt: &createdAt,
		UpdatedAt: &updatedAt,
	})
	assert.NoError(t, err)
	assert.JSONEq(t, `{
		"name": "MY_SECRET",
		"digest": "digest",
		"status": "Deployed",
		"created_at": "2024-01-01T10:00:00Z",
		"updated_at": "2024-01-02T11:30:00Z"
	}`, string(withDates))

	// Missing timestamps are omitted rather than emitted as null.
	withoutDates, err := json.Marshal(SecretWithStatus{
		Name:   "MY_SECRET",
		Digest: "digest",
		Status: StatusUnknown,
	})
	assert.NoError(t, err)
	assert.JSONEq(t, `{"name": "MY_SECRET", "digest": "digest", "status": "Unknown"}`, string(withoutDates))
}

func TestFilterRelevantMachines(t *testing.T) {
	machines := []*fly.Machine{
		{ID: "m1", State: "started"},
		{ID: "m2", State: "stopped"},
		{ID: "m3", State: "destroyed"},
		{ID: "m4", State: "destroying"},
		{ID: "m5", State: "suspended"},
	}

	result := filterRelevantMachines(machines)

	assert.Len(t, result, 3)

	states := make([]string, len(result))
	for i, m := range result {
		states[i] = m.State
	}

	assert.Contains(t, states, "started")
	assert.Contains(t, states, "stopped")
	assert.Contains(t, states, "suspended")
	assert.NotContains(t, states, "destroyed")
	assert.NotContains(t, states, "destroying")
}

func TestFilterRelevantMachines_NilInput(t *testing.T) {
	result := filterRelevantMachines(nil)
	assert.Nil(t, result)
}

func TestGetMachineReleaseVersion(t *testing.T) {
	tests := []struct {
		name     string
		machine  *fly.Machine
		expected string
	}{
		{
			name:     "nil machine",
			machine:  nil,
			expected: "",
		},
		{
			name:     "nil config",
			machine:  &fly.Machine{ID: "m1", Config: nil},
			expected: "",
		},
		{
			name: "nil metadata",
			machine: &fly.Machine{
				ID:     "m1",
				Config: &fly.MachineConfig{Metadata: nil},
			},
			expected: "",
		},
		{
			name: "missing release version",
			machine: &fly.Machine{
				ID:     "m1",
				Config: &fly.MachineConfig{Metadata: map[string]string{}},
			},
			expected: "",
		},
		{
			name: "has release version",
			machine: &fly.Machine{
				ID: "m1",
				Config: &fly.MachineConfig{
					Metadata: map[string]string{
						fly.MachineConfigMetadataKeyFlyReleaseVersion: "123",
					},
				},
			},
			expected: "123",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getMachineReleaseVersion(tt.machine)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestBuildRowsWithoutStatus_KeepsTimestamps(t *testing.T) {
	createdAt := "2024-01-01T10:00:00Z"
	updatedAt := "2024-01-02T11:30:00Z"

	rows, secrets := buildRowsWithoutStatus([]fly.AppSecret{
		{Name: "WITH_DATES", Digest: "d1", CreatedAt: &createdAt, UpdatedAt: &updatedAt},
		{Name: "NO_DATES", Digest: "d2"},
	})

	assert.Equal(t, [][]string{{"WITH_DATES", "d1"}, {"NO_DATES", "d2"}}, rows)
	assert.Len(t, secrets, 2)
	assert.Equal(t, "WITH_DATES", secrets[0].Name)
	assert.Equal(t, &createdAt, secrets[0].CreatedAt)
	assert.Equal(t, &updatedAt, secrets[0].UpdatedAt)
	assert.Empty(t, secrets[0].Status)
	assert.Nil(t, secrets[1].CreatedAt)
	assert.Nil(t, secrets[1].UpdatedAt)
}
