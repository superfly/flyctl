package secrets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
)

var releaseV1 = time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)

func machineOnRelease(id, state, version string) *fly.Machine {
	return &fly.Machine{
		ID:    id,
		State: state,
		Config: &fly.MachineConfig{
			Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyReleaseVersion: version},
		},
	}
}

func secretUpdatedAt(name string, at time.Time) fly.AppSecret {
	s := at.Format(time.RFC3339)
	return fly.AppSecret{Name: name, Digest: "d-" + name, UpdatedAt: &s}
}

func listClients(secrets []fly.AppSecret, machines []*fly.Machine, releases []uiex.Release) (*mock.FlapsClient, *mock.UiexClient) {
	flaps := &mock.FlapsClient{
		ListAppSecretsFunc: func(context.Context, string, *uint64, bool) ([]fly.AppSecret, error) {
			return secrets, nil
		},
		ListFlyAppsMachinesFunc: func(context.Context, string) ([]*fly.Machine, *fly.Machine, error) {
			return machines, nil, nil
		},
	}
	ui := &mock.UiexClient{
		ListReleasesFunc: func(context.Context, string, int) ([]uiex.Release, error) {
			return releases, nil
		},
	}

	return flaps, ui
}

func TestBuildSecretRowsMarksStagedDeployedAndPartial(t *testing.T) {
	releaseV2 := releaseV1.Add(2 * time.Hour)
	secrets := []fly.AppSecret{
		secretUpdatedAt("OLD", releaseV1.Add(-time.Hour)),   // before both releases
		secretUpdatedAt("MIDDLE", releaseV1.Add(time.Hour)), // only in v2
		secretUpdatedAt("NEW", releaseV2.Add(time.Hour)),    // in neither
	}
	machines := []*fly.Machine{
		machineOnRelease("m1", "started", "1"),
		machineOnRelease("m2", "started", "2"),
		machineOnRelease("gone", "destroyed", "2"),
		machineOnRelease("going", "destroying", "2"),
	}
	releases := []uiex.Release{{Version: 1, CreatedAt: releaseV1}, {Version: 2, CreatedAt: releaseV2}}
	flaps, ui := listClients(secrets, machines, releases)

	rows, withStatus, staged, partial, statusAvailable, err := buildSecretRows(t.Context(), flaps, ui, "app")
	require.NoError(t, err)
	assert.True(t, statusAvailable)
	assert.Equal(t, 1, staged)
	assert.Equal(t, 1, partial)
	assert.Equal(t, [][]string{
		{"OLD", "d-OLD", "Deployed"},
		{"! MIDDLE", "d-MIDDLE", "Partial"},
		{"* NEW", "d-NEW", "Staged"},
	}, rows)
	require.Len(t, withStatus, 3)
	assert.Equal(t, "MIDDLE", withStatus[1].Name, "the JSON name has no table marker")
}

func TestBuildSecretRowsSkipsStatusForLargeApps(t *testing.T) {
	machines := make([]*fly.Machine, 0, maxMachinesToCheck+1)
	for i := range maxMachinesToCheck + 1 {
		machines = append(machines, machineOnRelease(fmt.Sprintf("m%d", i), "started", "1"))
	}
	flaps, ui := listClients([]fly.AppSecret{secretUpdatedAt("A", releaseV1)}, machines, nil)
	ui.ListReleasesFunc = func(context.Context, string, int) ([]uiex.Release, error) {
		t.Fatal("releases should not be fetched when status is skipped")
		return nil, nil
	}

	rows, withStatus, staged, partial, statusAvailable, err := buildSecretRows(t.Context(), flaps, ui, "app")
	require.NoError(t, err)
	assert.False(t, statusAvailable)
	assert.Zero(t, staged)
	assert.Zero(t, partial)
	assert.Equal(t, [][]string{{"A", "d-A"}}, rows)
	assert.Empty(t, withStatus[0].Status)
}

func TestBuildSecretRowsReturnsSecretListError(t *testing.T) {
	boom := errors.New("boom")
	flaps := &mock.FlapsClient{
		ListAppSecretsFunc: func(context.Context, string, *uint64, bool) ([]fly.AppSecret, error) {
			return nil, boom
		},
	}
	_, _, _, _, _, err := buildSecretRows(t.Context(), flaps, &mock.UiexClient{}, "app")
	assert.ErrorIs(t, err, boom)
}

func TestBuildSecretRowsWithoutMachinesIsStaged(t *testing.T) {
	flaps, ui := listClients([]fly.AppSecret{secretUpdatedAt("A", releaseV1)}, nil, nil)
	rows, _, staged, _, statusAvailable, err := buildSecretRows(t.Context(), flaps, ui, "app")
	require.NoError(t, err)
	assert.True(t, statusAvailable)
	assert.Equal(t, 1, staged)
	assert.Equal(t, [][]string{{"* A", "d-A", "Staged"}}, rows)
}

func TestFetchReleaseTimestamps(t *testing.T) {
	t.Run("asks for enough releases and keeps only the ones in use", func(t *testing.T) {
		var gotLimit int
		ui := &mock.UiexClient{ListReleasesFunc: func(_ context.Context, app string, limit int) ([]uiex.Release, error) {
			assert.Equal(t, "app", app)
			gotLimit = limit
			return []uiex.Release{{Version: 3, CreatedAt: releaseV1}, {Version: 4, CreatedAt: releaseV1.Add(time.Hour)}}, nil
		}}
		got, err := fetchReleaseTimestamps(t.Context(), ui, "app", []string{"3", "3", ""})
		require.NoError(t, err)
		assert.Equal(t, 20, gotLimit, "minimum page size")
		assert.Equal(t, map[string]time.Time{"3": releaseV1}, got)
	})

	t.Run("caps the page size", func(t *testing.T) {
		versions := make([]string, 150)
		for i := range versions {
			versions[i] = fmt.Sprint(i + 1)
		}
		ui := &mock.UiexClient{ListReleasesFunc: func(_ context.Context, _ string, limit int) ([]uiex.Release, error) {
			assert.Equal(t, 200, limit)
			return nil, nil
		}}
		_, err := fetchReleaseTimestamps(t.Context(), ui, "app", versions)
		require.NoError(t, err)
	})

	t.Run("no call without versions or client", func(t *testing.T) {
		ui := &mock.UiexClient{ListReleasesFunc: func(context.Context, string, int) ([]uiex.Release, error) {
			t.Fatal("unexpected call")
			return nil, nil
		}}
		for _, versions := range [][]string{nil, {""}} {
			got, err := fetchReleaseTimestamps(t.Context(), ui, "app", versions)
			require.NoError(t, err)
			assert.Empty(t, got)
		}
	})

	t.Run("errors when releases cannot be looked up", func(t *testing.T) {
		_, err := fetchReleaseTimestamps(t.Context(), nil, "app", []string{"1"})
		assert.Error(t, err)

		boom := errors.New("boom")
		ui := &mock.UiexClient{ListReleasesFunc: func(context.Context, string, int) ([]uiex.Release, error) {
			return nil, boom
		}}
		_, err = fetchReleaseTimestamps(t.Context(), ui, "app", []string{"1"})
		assert.ErrorIs(t, err, boom)
	})
}

// A secret set before the running release is deployed. If flyctl can't list
// the Machines or their releases it must not tell the user to redeploy.
func TestBuildSecretRowsOmitsStatusWhenLookupsFail(t *testing.T) {
	secrets := []fly.AppSecret{secretUpdatedAt("A", releaseV1.Add(-time.Hour))}
	machines := []*fly.Machine{machineOnRelease("m1", "started", "1")}
	releases := []uiex.Release{{Version: 1, CreatedAt: releaseV1}}

	t.Run("machines", func(t *testing.T) {
		flaps, ui := listClients(secrets, machines, releases)
		flaps.ListFlyAppsMachinesFunc = func(context.Context, string) ([]*fly.Machine, *fly.Machine, error) {
			return nil, nil, errors.New("machines unavailable")
		}
		rows, _, staged, partial, statusAvailable, err := buildSecretRows(t.Context(), flaps, ui, "app")
		require.NoError(t, err)
		assert.False(t, statusAvailable)
		assert.Zero(t, staged+partial)
		assert.Equal(t, [][]string{{"A", "d-A"}}, rows)
	})

	t.Run("releases", func(t *testing.T) {
		flaps, ui := listClients(secrets, machines, releases)
		ui.ListReleasesFunc = func(context.Context, string, int) ([]uiex.Release, error) {
			return nil, errors.New("releases unavailable")
		}
		rows, _, staged, partial, statusAvailable, err := buildSecretRows(t.Context(), flaps, ui, "app")
		require.NoError(t, err)
		assert.False(t, statusAvailable)
		assert.Zero(t, staged+partial)
		assert.Equal(t, [][]string{{"A", "d-A"}}, rows)
	})

	t.Run("lookups succeed", func(t *testing.T) {
		flaps, ui := listClients(secrets, machines, releases)
		rows, _, _, _, statusAvailable, err := buildSecretRows(t.Context(), flaps, ui, "app")
		require.NoError(t, err)
		assert.True(t, statusAvailable)
		assert.Equal(t, [][]string{{"A", "d-A", "Deployed"}}, rows)
	})
}

func TestCollectReleaseVersionsSkipsMachinesWithoutOne(t *testing.T) {
	machines := []*fly.Machine{
		machineOnRelease("a", "started", "7"),
		{ID: "no-config"},
		{ID: "no-metadata", Config: &fly.MachineConfig{}},
		machineOnRelease("b", "started", ""),
	}
	assert.Equal(t, []string{"7"}, collectReleaseVersions(machines))
	assert.Nil(t, collectReleaseVersions(nil))
}

func TestPrintDeploymentSummary(t *testing.T) {
	cases := []struct {
		staged, partial int
		want            string
	}{
		{0, 0, ""},
		{1, 0, "There is 1 secret not deployed."},
		{3, 0, "There are 3 secrets not deployed."},
		{0, 1, "There is 1 secret partially deployed."},
		{0, 2, "There are 2 secrets partially deployed."},
		{1, 2, "  * 1 secret staged (not yet deployed)\n  ! 2 secrets partially deployed"},
		{2, 1, "  * 2 secrets staged (not yet deployed)\n  ! 1 secret partially deployed"},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%d staged %d partial", c.staged, c.partial), func(t *testing.T) {
			var buf bytes.Buffer
			printDeploymentSummary(&buf, c.staged, c.partial)
			if c.want == "" {
				assert.Empty(t, buf.String())
				return
			}
			assert.Contains(t, buf.String(), c.want)
			assert.Contains(t, buf.String(), "fly secrets deploy")
		})
	}
}

func TestParseTimestampLayouts(t *testing.T) {
	for _, in := range []string{
		"2024-01-01T12:00:00Z",
		"2024-01-01T12:00:00.123456789Z",
		"2024-01-01T12:00:00",
		"2024-01-01T12:00:00.123456",
	} {
		assert.NotNil(t, parseTimestamp(&in), in)
	}
	bad := "yesterday"
	empty := ""
	assert.Nil(t, parseTimestamp(&bad))
	assert.Nil(t, parseTimestamp(&empty))
	assert.Nil(t, parseTimestamp(nil))
}
