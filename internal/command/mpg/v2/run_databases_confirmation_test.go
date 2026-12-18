//go:build !windows

package cmdv2

import (
	"io"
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
			require.Contains(t, stdout.String(), "Delete database app from cluster my-cluster (mpg-123)?")
			require.Contains(t, stderr.String(), "not reversible")
		})
	}
}

// With no --name, the database picked from the list is the one deleted.
func TestRunDatabasesDeletePicksFromList(t *testing.T) {
	const request = "DELETE /v1/postgres/mpg-123/databases/metrics"

	ctx, _, requests := machinesAPIContext(t, false, map[string]machinesAPIResponse{
		"GET /v1/postgres/mpg-123/databases": {200, `{"data":[{"name":"app"},{"name":"metrics"},{"name":"zeta"}]}`},
		request:                              {200, `{"data":{"name":"metrics"}}`},
	})
	// Down once in the list, then yes to the confirmation, which first asks
	// for the screen size and the cursor position.
	ios, stdout, _ := mock.PromptIO()
	input := &keyInput{keys: []string{"\x1b[B", "\r", "\x1b[24;80R", "\x1b[1;1R", "y", "\r"}}
	ios.In = input
	ctx = iostreams.NewContext(ctx, ios)
	flag.FromContext(ctx).Bool("yes", false, "")

	require.NoError(t, RunDatabasesDelete(ctx, "mpg-123", "my-cluster"))
	require.Empty(t, input.keys)
	require.Equal(t, []string{"GET /v1/postgres/mpg-123/databases", request}, *requests)
	require.Contains(t, stdout.String(), "Delete database metrics from cluster my-cluster (mpg-123)?")
}

// keyInput returns one keystroke per Read. Survey takes an escape that ends a
// read for the Esc key, so an arrow key's bytes must arrive together, which
// mock.PromptIO's one-byte reads don't allow.
type keyInput struct{ keys []string }

func (k *keyInput) Read(p []byte) (int, error) {
	if len(k.keys) == 0 {
		return 0, io.EOF
	}

	n := copy(p, k.keys[0])
	k.keys = k.keys[1:]

	return n, nil
}

func (*keyInput) Fd() uintptr  { return ^uintptr(0) }
func (*keyInput) Close() error { return nil }
