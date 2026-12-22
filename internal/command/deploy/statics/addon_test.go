package statics

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Khan/genqlient/graphql"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
)

func TestConfigureReturnsFirstBucketError(t *testing.T) {
	for _, message := range []string{
		"The requested bucket maybe recently deleted and unavailable for creation yet.",
		"A Tigris bucket already exists for app demo",
	} {
		t.Run(message, func(t *testing.T) {
			refusal := errors.New(message)
			var lookups, creates int
			client := mock.GraphQLClient(func(_ context.Context, req *graphql.Request, resp *graphql.Response) error {
				switch req.OpName {
				case "ListOrganizationAddOns":
					return json.Unmarshal([]byte(`{"organization":{"addOns":{"nodes":[]}}}`), resp.Data)
				case "GetAddOnProvider":
					lookups++
					return json.Unmarshal([]byte(`{"addOnProvider":{"name":"tigris","internal":true,"selectName":true}}`), resp.Data)
				case "GetOrganization":
					return json.Unmarshal([]byte(`{"organization":{"id":"org"}}`), resp.Data)
				case "CreateExtension":
					creates++
					return refusal
				default:
					t.Fatalf("unexpected operation %s", req.OpName)
					return nil
				}
			})
			ctx := flyutil.NewContextWithClient(t.Context(), &mock.Client{GenqClientFunc: func() graphql.Client { return client }})
			d := Deployer(&appconfig.Config{AppName: "demo"}, &flaps.App{Name: "demo"}, &uiex.Organization{Slug: "org"}, 1)
			require.ErrorIs(t, d.Configure(ctx), refusal)
			require.Equal(t, 1, lookups)
			require.Equal(t, 1, creates)
		})
	}
}
