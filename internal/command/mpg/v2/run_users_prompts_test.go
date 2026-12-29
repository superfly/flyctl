//go:build !windows

package cmdv2

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
)

// A limited user picked from the list is refused before any write: the list
// already says it is limited.
func TestSetRoleRefusesPickedLimitedUser(t *testing.T) {
	ctx, _, _ := usersTestContext(t, false)
	require.NoError(t, flag.SetString(ctx, "role", "reader"))
	ctx, input, _ := withKeys(ctx, keyEnter)
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		ListManagedPostgresUsersWithSupportFunc: func(context.Context, string) (flaps.ManagedPostgresUserList, error) {
			return flaps.ManagedPostgresUserList{Users: []flaps.ManagedPostgresUser{{Username: "analyst", Role: flaps.ManagedPostgresUserRoleCustom, Roles: []string{}, DatabasesLimited: true, Databases: []string{"app1"}}}}, nil
		},
		UpdateManagedPostgresUserRoleFunc: func(context.Context, string, string, flaps.UpdateManagedPostgresUserRoleRequest) error {
			t.Fatal("update called")

			return nil
		},
	})

	err := RunUsersSetRole(ctx, "mpg-123")
	require.EqualError(t, err, "user analyst is limited to some databases, and only custom users can be")
	require.Equal(t, "Give it every database first: fly mpg users set-databases mpg-123 --username analyst --all-databases", flyerr.GetErrorSuggestion(err))
	require.Empty(t, input.keys)
}
