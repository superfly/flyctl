package secrets

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/requestauth/authtest"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/iostreams"
)

func TestSecretUpdateAndAppRefreshUseResolvedOrg(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	previous := viper.Get(flyctl.ConfigAppSecretsMinvers)
	t.Cleanup(func() { viper.Set(flyctl.ConfigAppSecretsMinvers, previous) })
	check := authtest.Organization(t, 7)
	stop := errors.New("stop after app refresh")
	app := &flaps.App{Name: "test-app", Organization: flaps.AppOrganizationInfo{InternalNumericID: 7}}
	client := &mock.FlapsClient{
		UpdateAppSecretsFunc: func(ctx context.Context, name string, _ map[string]*string) (*fly.UpdateAppSecretsResp, error) {
			check(ctx)
			require.Equal(t, app.Name, name)
			return &fly.UpdateAppSecretsResp{}, nil
		},
		GetAppFunc: func(ctx context.Context, name string) (*flaps.App, error) {
			check(ctx)
			require.Equal(t, app.Name, name)
			return nil, stop
		},
	}
	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), ios)
	ctx = state.WithConfigDirectory(ctx, dir)
	ctx = flapsutil.NewContextWithClient(ctx, client)
	require.ErrorIs(t, SetSecretsAndDeploy(ctx, client, app, map[string]string{"KEY": "test"}, DeploymentArgs{}), stop)
}

func TestSetRefusedAppLookup(t *testing.T) {
	for _, tc := range []struct {
		name, flagApp, envApp, wantApp, source string
		lookupErr                              error
	}{
		{"flag overrides environment", "flag-app", "env-app", "flag-app", "--app", flaps.ErrFlapsNotFound},
		{"environment overrides config", "", "env-app", "env-app", "FLY_APP", flaps.ErrFlapsNotFound},
		{"config", "", "", "config-app", "app configuration", flaps.ErrFlapsNotFound},
		{"unauthorized", "", "", "config-app", "", &flaps.FlapsError{ResponseStatusCode: 401}},
		{"forbidden", "", "", "config-app", "", &flaps.FlapsError{ResponseStatusCode: 403}},
		{"transport", "", "", "config-app", "", errors.New("connection refused")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("FLY_APP", tc.envApp)
			cmd := newSet()
			args := []string{"PRIVATE=fixture"}
			if tc.flagApp != "" {
				args = append(args, "--app", tc.flagApp)
			}
			require.NoError(t, cmd.ParseFlags(args))
			ctx := flag.NewContext(t.Context(), cmd.Flags())
			ctx = appconfig.WithConfig(ctx, &appconfig.Config{AppName: "config-app"})
			ctx, err := command.RequireAppName(ctx)
			require.NoError(t, err)
			calls := 0
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				GetAppFunc: func(_ context.Context, app string) (*flaps.App, error) {
					calls++
					require.Equal(t, tc.wantApp, app)
					return nil, tc.lookupErr
				},
			})
			err = runSet(ctx)
			require.Equal(t, 1, calls)
			require.ErrorIs(t, err, tc.lookupErr)
			hint := flyerr.GetErrorSuggestion(err)
			if tc.source == "" {
				require.Empty(t, hint)
				return
			}
			require.Contains(t, hint, fmt.Sprintf("Selected app %q from %s", tc.wantApp, tc.source))
			require.Contains(t, hint, "fly apps list")
			require.Contains(t, hint, "--app APP_NAME")
			require.NotContains(t, hint, "PRIVATE")
		})
	}
}
