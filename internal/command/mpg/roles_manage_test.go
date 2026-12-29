package mpg

import (
	"context"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
)

func TestRolesMembersJSONNeedsRoleBeforeLookup(t *testing.T) {
	cmd := newRolesMembers()
	require.NoError(t, cmd.Flags().Parse([]string{"mpg-123"}))
	ctx := flagctx.NewContext(setupTestContext(), cmd.Flags())
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: true})
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		GetManagedPostgresClusterFunc: func(context.Context, string) (flaps.ManagedPostgresCluster, error) {
			t.Error("the cluster was looked up")

			return flaps.ManagedPostgresCluster{ID: "mpg-123"}, nil
		},
		ListManagedPostgresRoleMembersFunc: func(context.Context, string, string) ([]flaps.ManagedPostgresRoleMember, error) {
			t.Error("the members were listed")

			return nil, nil
		},
	})

	require.EqualError(t, runRolesMembers(ctx), "role must be specified with --role flag when using --json")
}

// usersSubcommand is the command as fly mpg users offers it.
func usersSubcommand(t *testing.T, name string) *cobra.Command {
	t.Helper()
	cmd, _, err := newUsers().Find([]string{name})
	require.NoError(t, err)
	require.Equal(t, name, cmd.Name())

	return cmd
}

func TestNewCommandsRefusedOnV1(t *testing.T) {
	for _, tt := range []struct {
		name string
		cmd  *cobra.Command
		run  command.Runner
		args []string
	}{
		{name: "roles create", cmd: newRolesCreate(), run: runRolesCreate, args: []string{"--role", "analytics"}},
		{name: "roles delete", cmd: newRolesDelete(), run: runRolesDelete, args: []string{"--role", "analytics", "--yes"}},
		{name: "roles add-member", cmd: newRolesAddMember(), run: runRolesAddMember, args: []string{"--role", "analytics", "--member", "alice"}},
		{name: "roles remove-member", cmd: newRolesRemoveMember(), run: runRolesRemoveMember, args: []string{"--role", "analytics", "--member", "alice", "--yes"}},
		{name: "roles grant", cmd: newRolesGrant(), run: runRolesGrant, args: []string{"--role", "analytics", "--database", "app", "--level", "read"}},
		{name: "roles revoke", cmd: newRolesRevoke(), run: runRolesRevoke, args: []string{"--role", "analytics", "--database", "app", "--yes"}},
		{name: "users grant", cmd: usersSubcommand(t, "grant"), run: runUsersGrant, args: []string{"--username", "analyst", "--database", "app", "--level", "read"}},
		{name: "users revoke", cmd: usersSubcommand(t, "revoke"), run: runUsersRevoke, args: []string{"-u", "analyst", "-d", "app", "--yes"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := v1ClusterContext(t, tt.cmd, append([]string{"mpg-v1"}, tt.args...)...)
			require.EqualError(t, tt.run(ctx), "'fly mpg "+tt.name+"' is not supported for v1 clusters; migrate the cluster to v2 first")
		})
	}
}
