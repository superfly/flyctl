package mpg

import (
	"context"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/mock"
)

// The API has none of these for v1 clusters, so the commands must say so
// instead of sending a request.
func TestV2OnlyCommandsRefuseV1Clusters(t *testing.T) {
	for _, tt := range []struct {
		name string
		cmd  *cobra.Command
		run  func(context.Context) error
		args []string
	}{
		{"queries active", newQueriesActive(), runQueriesActive, []string{"cluster-123", "--database", "app"}},
		{"queries slow", newQueriesSlow(), runQueriesSlow, []string{"cluster-123"}},
		{"databases delete", newDatabasesDelete(), runDatabasesDelete, []string{"cluster-123", "--name", "app", "--yes"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, err := maintenanceWindowCommandContext(t, tt.cmd, 1, &mock.FlapsClient{}, tt.args...)
			require.NoError(t, err)
			require.ErrorContains(t, tt.run(ctx), "'fly mpg "+tt.name+"' is not supported for v1 clusters")
		})
	}
}

func TestRunQueriesSlowRejectsBadRange(t *testing.T) {
	for _, value := range []string{"0s", "-1h", "500ms", "1500ms", "169h", "8d", "0d", "-1d", "1.5d", "d", "200000000000d", "soon", ""} {
		t.Run(value, func(t *testing.T) {
			ctx, err := maintenanceWindowCommandContext(t, newQueriesSlow(), 2, &mock.FlapsClient{}, "cluster-123", "--range="+value)
			require.NoError(t, err)
			require.ErrorContains(t, runQueriesSlow(ctx), "--range must be a whole number of seconds from 1s to 7d")
		})
	}
}

func TestParseSlowQueryRange(t *testing.T) {
	for value, want := range map[string]time.Duration{
		"1s": time.Second, "1h30m": 90 * time.Minute, "168h": maxSlowQueryRange, "1d": 24 * time.Hour, "7d": maxSlowQueryRange,
	} {
		got, err := parseSlowQueryRange(value)
		require.NoError(t, err, value)
		require.Equal(t, want, got, value)
	}
}
