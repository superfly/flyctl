package secrets

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"

	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestRunKeysListEmptyJSON(t *testing.T) {
	io, _, out, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), io)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: true})
	ctx = appconfig.WithName(ctx, "test-app")
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		ListSecretKeysFunc: func(context.Context, string, *uint64) ([]fly.SecretKey, error) {
			return nil, nil
		},
	})

	require.NoError(t, runKeysList(ctx))
	require.Equal(t, "[]", strings.TrimSpace(out.String()))
}
