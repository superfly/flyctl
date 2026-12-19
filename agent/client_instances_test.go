package agent

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Khan/genqlient/graphql"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
)

func TestInstancesLookupFailures(t *testing.T) {
	if !bindsUnixSocket() {
		t.Skip("named pipe client does not use the test TCP listener")
	}
	lookupErr := errors.New("lookup failed")
	for _, tc := range []struct {
		name, reply string
		gqlErr      error
		wantIP      string
	}{
		{"both fail", "err agent unavailable", lookupErr, ""},
		{"agent succeeds", `ok {"Addresses":["fd00::1"]}`, lookupErr, "fd00::1"},
		{"GraphQL succeeds", "err agent unavailable", nil, "fd00::2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, requests := traceClient(t, tc.reply)
			api := &mock.Client{GenqClientFunc: func() graphql.Client {
				return mock.GraphQLClient(func(_ context.Context, _ *graphql.Request, resp *graphql.Response) error {
					if tc.gqlErr != nil {
						return tc.gqlErr
					}
					return json.Unmarshal([]byte(`{"app":{"organization":{"slug":"org"},"allocations":[{"privateIP":"fd00::2"}]}}`), resp.Data)
				})
			}}
			ctx := flyutil.NewContextWithClient(t.Context(), api)
			got, err := client.Instances(ctx, "org", "app")
			require.Equal(t, "instances org app", <-requests)
			if tc.wantIP == "" {
				require.ErrorIs(t, err, lookupErr)
				require.Empty(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{tc.wantIP}, got.Addresses)
		})
	}
}
