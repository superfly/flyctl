//go:build !windows

package cmdv2

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestRunDatabasesDeleteConfirmation(t *testing.T) {
	const request = "DELETE /v1/postgres/mpg-123/databases/app"

	for answer, wantRequests := range map[string][]string{"n": nil, "y": {request}} {
		t.Run(answer, func(t *testing.T) {
			ctx, _, requests := machinesAPIContext(t, false, map[string]machinesAPIResponse{
				request: {200, `{"data":{"name":"app"}}`},
			})
			ios, stdout, stderr := mock.ConfirmationIO(answer)
			ctx = iostreams.NewContext(ctx, ios)
			flag.FromContext(ctx).Bool("yes", false, "")
			require.NoError(t, flag.SetString(ctx, "name", "app"))

			require.NoError(t, RunDatabasesDelete(ctx, "mpg-123", "my-cluster"))
			require.Equal(t, wantRequests, *requests)
			require.Contains(t, stdout.String(), "Delete database app from cluster my-cluster (mpg-123)? This cannot be undone.")
			require.Contains(t, stderr.String(), "not reversible")
		})
	}
}
