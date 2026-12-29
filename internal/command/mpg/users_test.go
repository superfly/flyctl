package mpg

import (
	"context"
	"errors"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	mpgv1 "github.com/superfly/flyctl/internal/uiex/mpg/v1"
	"github.com/superfly/flyctl/iostreams"
)

func TestRunUsersRotatePasswordJSONRequiresClusterBeforePicker(t *testing.T) {
	io, _, stdout, stderr := iostreams.Test()
	io.SetStdinTTY(true)
	io.SetStdoutTTY(true)
	ctx := iostreams.NewContext(context.Background(), io)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: true})
	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	ctx = flagctx.NewContext(ctx, flags)
	// No client context: reaching lookup or selection before validating the
	// arguments would panic, as well as potentially corrupting JSON stdout.
	err := runUsersRotatePassword(ctx)
	require.ErrorContains(t, err, "CLUSTER_ID must be specified when using --json")
	require.Empty(t, stdout.String())
	require.Empty(t, stderr.String())
}

// v1ClusterContext parses args for cmd and serves "mpg-v1" as a v1 cluster.
// The v1 client has no user functions, so reaching them would panic.
func v1ClusterContext(t *testing.T, cmd *cobra.Command, args ...string) context.Context {
	t.Helper()
	require.NoError(t, cmd.Flags().Parse(args))
	ctx := flagctx.NewContext(setupTestContext(), cmd.Flags())
	ctx = config.NewContext(ctx, &config.Config{})
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		GetManagedPostgresClusterFunc: func(context.Context, string) (flaps.ManagedPostgresCluster, error) {
			return flaps.ManagedPostgresCluster{}, flaps.ErrFlapsNotFound
		},
	})

	return mpgv1.NewContextWithClient(ctx, &mock.MpgV1Client{
		GetManagedClusterByIdFunc: func(_ context.Context, id string) (mpgv1.GetManagedClusterResponse, error) {
			if id != "mpg-v1" {
				return mpgv1.GetManagedClusterResponse{}, errors.New("not found")
			}

			return mpgv1.GetManagedClusterResponse{Data: mpgv1.ManagedCluster{Id: id, Version: 1}}, nil
		},
	})
}

func TestUsersDatabaseLimitsRefusedOnV1(t *testing.T) {
	ctx := v1ClusterContext(t, newUsersCreate(), "mpg-v1", "-u", "analyst", "-r", "custom", "-d", "app1")
	require.EqualError(t, runUsersCreate(ctx), "--database is not supported for v1 clusters; migrate the cluster to v2 first")

	ctx = v1ClusterContext(t, newUsersSetDatabases(), "mpg-v1", "-u", "analyst", "--all-databases")
	require.EqualError(t, runUsersSetDatabases(ctx), "'fly mpg users set-databases' is not supported for v1 clusters; migrate the cluster to v2 first")
}

func TestUsersCustomRoleRefusedOnV1(t *testing.T) {
	const want = "--role custom is not supported for v1 clusters; migrate the cluster to v2 first"

	ctx := v1ClusterContext(t, newUsersCreate(), "mpg-v1", "-u", "x", "--role", "custom")
	require.EqualError(t, runUsersCreate(ctx), want)

	ctx = v1ClusterContext(t, newUsersSetRole(), "mpg-v1", "-u", "x", "--role", "custom")
	require.EqualError(t, runUsersSetRole(ctx), want)
}

func TestRolesRefusedOnV1(t *testing.T) {
	ctx := v1ClusterContext(t, newRolesList(), "mpg-v1")
	require.EqualError(t, runRolesList(ctx), "'fly mpg roles list' is not supported for v1 clusters; migrate the cluster to v2 first")

	ctx = v1ClusterContext(t, newRolesMembers(), "mpg-v1", "--role", "analytics")
	require.EqualError(t, runRolesMembers(ctx), "'fly mpg roles members' is not supported for v1 clusters; migrate the cluster to v2 first")
}

func TestListsJSONRequireClusterBeforePicker(t *testing.T) {
	for name, run := range map[string]func(context.Context) error{"roles list": runRolesList, "roles members": runRolesMembers, "users list": runUsersList, "users set-databases": runUsersSetDatabases} {
		t.Run(name, func(t *testing.T) {
			io, _, stdout, _ := iostreams.Test()
			io.SetStdinTTY(true)
			io.SetStdoutTTY(true)
			ctx := iostreams.NewContext(context.Background(), io)
			ctx = config.NewContext(ctx, &config.Config{JSONOutput: true})
			ctx = flagctx.NewContext(ctx, pflag.NewFlagSet("test", pflag.ContinueOnError))
			// No client context: a cluster lookup or picker would panic.
			require.EqualError(t, run(ctx), "CLUSTER_ID must be specified when using --json")
			require.Empty(t, stdout.String())
		})
	}
}

func TestRunUsersSetDatabasesJSONRequiresEveryInputBeforeLookup(t *testing.T) {
	for name, tc := range map[string]struct {
		args    []string
		wantErr string
	}{
		"no username": {
			args:    []string{"mpg-1", "--all-databases"},
			wantErr: "username must be specified with --username flag when using --json",
		},
		"no databases": {
			args:    []string{"mpg-1", "-u", "analyst", "--yes"},
			wantErr: "--database or --all-databases must be specified when using --json",
		},
		"limiting without yes": {
			args:    []string{"mpg-1", "-u", "analyst", "-d", "app1"},
			wantErr: "--yes flag must be specified with --database when using --json",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := newUsersSetDatabases()
			require.NoError(t, cmd.Flags().Parse(tc.args))
			io, _, stdout, _ := iostreams.Test()
			io.SetStdinTTY(true)
			io.SetStdoutTTY(true)
			ctx := iostreams.NewContext(context.Background(), io)
			ctx = config.NewContext(ctx, &config.Config{JSONOutput: true})
			ctx = flagctx.NewContext(ctx, cmd.Flags())
			// No client context: a cluster lookup or picker would panic.
			require.EqualError(t, runUsersSetDatabases(ctx), tc.wantErr)
			require.Empty(t, stdout.String())
		})
	}
}

func TestRunUsersCreateRefusesDatabaseWithBuiltInRoleBeforeAnyCall(t *testing.T) {
	cmd := newUsersCreate()
	require.NoError(t, cmd.Flags().Parse([]string{"-r", "writer", "-d", "app1"}))
	io, _, stdout, _ := iostreams.Test()
	io.SetStdinTTY(true)
	io.SetStdoutTTY(true)
	ctx := iostreams.NewContext(context.Background(), io)
	ctx = config.NewContext(ctx, &config.Config{})
	ctx = flagctx.NewContext(ctx, cmd.Flags())
	// No cluster ID and no client context: a picker or any API call would
	// panic.
	require.EqualError(t, runUsersCreate(ctx), "--database needs --role custom: only custom users can be limited to databases")
	require.Empty(t, stdout.String())
}

func TestUsersEmptyDatabaseRefusedBeforeLookup(t *testing.T) {
	for name, tc := range map[string]struct {
		cmd  *cobra.Command
		run  func(context.Context) error
		args []string
	}{
		"create":        {newUsersCreate(), runUsersCreate, []string{"mpg-123", "-u", "x", "-r", "custom", "--database", ""}},
		"set-databases": {newUsersSetDatabases(), runUsersSetDatabases, []string{"mpg-123", "-u", "x", "--database", "", "--all-databases", "--yes"}},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, tc.cmd.Flags().Parse(tc.args))
			io, _, stdout, _ := iostreams.Test()
			ctx := iostreams.NewContext(context.Background(), io)
			ctx = config.NewContext(ctx, &config.Config{})
			ctx = flagctx.NewContext(ctx, tc.cmd.Flags())
			// No client context: a cluster lookup would panic.
			require.EqualError(t, tc.run(ctx), "--database can't be empty")
			require.Empty(t, stdout.String())
		})
	}
}

func TestUsersBothDatabasesFlagsRefusedFirst(t *testing.T) {
	for name, tc := range map[string]struct {
		cmd *cobra.Command
		run func(context.Context) error
	}{
		"create":        {newUsersCreate(), runUsersCreate},
		"set-databases": {newUsersSetDatabases(), runUsersSetDatabases},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, tc.cmd.Flags().Parse([]string{"mpg-123", "-u", "x", "--database", "a", "--all-databases"}))
			io, _, stdout, _ := iostreams.Test()
			ctx := iostreams.NewContext(context.Background(), io)
			ctx = config.NewContext(ctx, &config.Config{JSONOutput: true})
			ctx = flagctx.NewContext(ctx, tc.cmd.Flags())
			// No client context: a cluster lookup would panic.
			require.EqualError(t, tc.run(ctx), "use either --database or --all-databases")
			require.Empty(t, stdout.String())
		})
	}
}
