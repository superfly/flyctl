package machine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/iostreams"
)

// flagContext parses args with cmd's flags and returns a context carrying
// those flags, test iostreams and an empty config.
func flagContext(t *testing.T, cmd *cobra.Command, args ...string) context.Context {
	t.Helper()
	require.NoError(t, cmd.ParseFlags(args))
	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(flag.NewContext(t.Context(), cmd.Flags()), ios)

	return config.NewContext(ctx, &config.Config{})
}

func TestRetryDelayForAttemptDoublesFromHalfASecond(t *testing.T) {
	for attempt, want := range map[int]time.Duration{
		-1: 500 * time.Millisecond,
		0:  500 * time.Millisecond,
		1:  500 * time.Millisecond,
		2:  time.Second,
		3:  2 * time.Second,
		5:  8 * time.Second,
	} {
		require.Equal(t, want, retryDelayForAttempt(attempt), "attempt %d", attempt)
	}
}

func TestSoManyErrors(t *testing.T) {
	require.NoError(t, soManyErrors("app", nil, "volume", nil))

	err := soManyErrors("app", nil, "volume", errors.New("volume not found"))
	require.EqualError(t, err, "volume: volume not found")

	err = soManyErrors("app", errors.New("app not found"), "volume", errors.New("volume not found"))
	require.EqualError(t, err, "Multiple errors:\n\tapp: app not found\n\tvolume: volume not found\n")
}

func TestGetWeights(t *testing.T) {
	ctx := flagContext(t, newPlace())
	weights, err := getWeights(ctx)
	require.NoError(t, err)
	require.Nil(t, weights, "no --weights means no weights are sent")

	ctx = flagContext(t, newPlace(), "--weights", "region=10", "--weights", "spread=-2")
	weights, err = getWeights(ctx)
	require.NoError(t, err)
	require.Equal(t, &flaps.Weights{"region": 10, "spread": -2}, weights)

	for _, bad := range []string{"region", "region=ten", "region=1.5"} {
		ctx = flagContext(t, newPlace(), "--weights", bad)
		_, err = getWeights(ctx)
		require.ErrorContains(t, err, "invalid weight", bad)
	}
}

func TestSortAndBuildOptions(t *testing.T) {
	machines := []*fly.Machine{
		{
			ID: "b", Name: "web-b", State: fly.MachineStateStarted, Region: "ord",
			Config: &fly.MachineConfig{Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: "web"}},
			Checks: []*fly.MachineCheckStatus{{Name: "role", Status: fly.Passing, Output: "primary"}},
		},
		{ID: "a", Name: "worker-a", State: "stopped", Region: "iad"},
	}

	require.Equal(t, []string{
		"a worker-a (stopped, region iad)",
		"b web-b (started, region ord, process group 'web', role 'primary')",
	}, sortAndBuildOptions(machines))
	require.Equal(t, "a", machines[0].ID, "machines are sorted in place so the selection index matches")
}

func TestGetMachineRole(t *testing.T) {
	role := func(state string, status fly.ConsulCheckStatus) string {
		return getMachineRole(&fly.Machine{State: state, Checks: []*fly.MachineCheckStatus{
			{Name: "http", Status: fly.Passing, Output: "ok"},
			{Name: "role", Status: status, Output: "replica"},
		}})
	}

	require.Equal(t, "replica", role(fly.MachineStateStarted, fly.Passing))
	require.Equal(t, "error", role(fly.MachineStateStarted, fly.Critical))
	require.Empty(t, role("stopped", fly.Passing), "only started machines report a role")
	require.Empty(t, getMachineRole(&fly.Machine{State: fly.MachineStateStarted}))
}

func TestSelectAppNameNonInteractive(t *testing.T) {
	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), ios)
	_, err := selectAppName(ctx)
	require.ErrorContains(t, err, "pass --app <name>")
}

func TestCheckSelectConditions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		app     string
		haveIDs bool
		want    string
	}{
		{name: "ids", haveIDs: true},
		{name: "select with ids", args: []string{"--select"}, app: "app", haveIDs: true, want: "can't be used with --select"},
		{name: "select without app", args: []string{"--select"}, want: "an app name must be specified"},
		{name: "nothing", want: "a machine ID or an app name is required"},
		{name: "app without terminal", app: "app", want: "must be specified when not running interactively"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := flagContext(t, newStop(), tc.args...)
			if tc.app != "" {
				ctx = appconfig.WithName(ctx, tc.app)
			}
			err := checkSelectConditions(ctx, tc.haveIDs)
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}
