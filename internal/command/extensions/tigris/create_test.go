package tigris

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Khan/genqlient/graphql"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/gql"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func TestCreateAccessKeyScope(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       []string
		restricted bool
	}{
		{name: "default"},
		{name: "explicit false", args: []string{"--no-default-permissions=false"}},
		{name: "no default permissions", args: []string{"--no-default-permissions"}, restricted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := create()
			args := []string{"-o", "test-org", "-n", "photos", "-y", "--public"}
			require.NoError(t, cmd.Flags().Parse(append(args, tc.args...)))
			streams, _, _, _ := iostreams.Test()
			ctx := flag.NewContext(t.Context(), cmd.Flags())
			ctx = iostreams.NewContext(ctx, streams)
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
				GetOrganizationFunc: func(_ context.Context, slug string) (*uiex.Organization, error) {
					return &uiex.Organization{Slug: slug}, nil
				},
			})

			var creates int
			client := mock.GraphQLClient(func(_ context.Context, req *graphql.Request, resp *graphql.Response) error {
				switch req.OpName {
				case "GetAddOnProvider":
					return json.Unmarshal([]byte(`{"addOnProvider":{"name":"tigris","selectName":true}}`), resp.Data)
				case "AgreedToProviderTos":
					return json.Unmarshal([]byte(`{"viewer":{"__typename":"User","agreedToProviderTos":true}}`), resp.Data)
				case "GetOrganization":
					return json.Unmarshal([]byte(`{"organization":{"id":"org"}}`), resp.Data)
				case "CreateExtension":
					creates++
					input := req.Variables.(interface{ GetInput() gql.CreateAddOnInput }).GetInput()
					options := input.Options.(map[string]any)
					require.Equal(t, true, options["public"])
					if tc.restricted {
						require.Equal(t, "no_default_allow", options["access_key_scope"])
					} else {
						require.NotContains(t, options, "access_key_scope")
					}

					return json.Unmarshal([]byte(`{"createAddOn":{"addOn":{"name":"photos"}}}`), resp.Data)
				default:
					t.Fatalf("unexpected operation %q", req.OpName)

					return nil
				}
			})
			ctx = flyutil.NewContextWithClient(ctx, &mock.Client{GenqClientFunc: func() graphql.Client { return client }})
			require.NoError(t, runCreate(ctx))
			require.Equal(t, 1, creates)
		})
	}
}
