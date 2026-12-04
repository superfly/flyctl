package consul

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command/secrets"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
)

// fly consul detach takes --yes only so scripts can pass it to every
// destructive command. The redeploy must ignore it, or --yes would confirm
// detaching a volume the deployed config doesn't declare.
func TestRunDetachYesDoesNotAnswerDeploymentPrompts(t *testing.T) {
	cmd := newDetach()
	require.NoError(t, cmd.ParseFlags([]string{"--yes"}))
	ctx := flag.NewContext(t.Context(), cmd.Flags())
	ctx = appconfig.WithName(ctx, "test-app")
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		GetAppFunc: func(_ context.Context, name string) (*flaps.App, error) {
			return &flaps.App{Name: name}, nil
		},
	})

	stop := errors.New("stop before unsetting")
	var got *secrets.DeploymentArgs
	previous := unsetSecretsAndDeploy
	t.Cleanup(func() { unsetSecretsAndDeploy = previous })
	unsetSecretsAndDeploy = func(_ context.Context, _ flapsutil.FlapsClient, app *flaps.App, names []string, args secrets.DeploymentArgs) error {
		require.Equal(t, "test-app", app.Name)
		require.Equal(t, []string{consulUrlDefaultVariableName}, names)
		got = &args
		return stop
	}

	require.ErrorIs(t, runDetach(ctx), stop)
	require.NotNil(t, got)
	require.True(t, got.IgnoreYes)
}
