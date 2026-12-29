package config

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Khan/genqlient/graphql"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestValidateStoredRelease(t *testing.T) {
	t.Chdir(t.TempDir())
	ios, _, out, _ := iostreams.Test()
	ctx := appconfig.WithName(iostreams.NewContext(t.Context(), ios), "sample")
	flags := newValidate().Flags()
	ctx = flag.NewContext(ctx, flags)
	strategy := "rolling"
	ctx = flyutil.NewContextWithClient(ctx, &mock.Client{GenqClientFunc: func() graphql.Client {
		return mock.GraphQLClient(func(_ context.Context, _ *graphql.Request, resp *graphql.Response) error {
			return json.Unmarshal([]byte(`{"app":{"currentReleaseUnprocessed":{"configDefinition":{
				"deploy":{"strategy":"`+strategy+`"},
				"files":[{"guest_path":"/config","local_path":"settings"}]
			}}}}`), resp.Data)
		})
	}})
	require.NoError(t, runValidate(ctx), out.String())
	local := &appconfig.Config{AppName: "sample", MachineConfig: "missing.json"}
	require.Error(t, runValidate(appconfig.WithConfig(ctx, local)))
	require.Contains(t, out.String(), "missing.json")
	strategy = "invalid"
	require.Error(t, runValidate(ctx))
	require.Contains(t, out.String(), "unsupported deployment strategy")

	require.NoError(t, flags.Set("strict", "true"))
	require.ErrorContains(t, runValidate(ctx), "--strict requires a local fly.toml")
}
