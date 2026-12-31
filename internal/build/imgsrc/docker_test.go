package imgsrc

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func TestAllowedDockerDaemonMode(t *testing.T) {
	tests := []struct {
		allowLocal        bool
		allowRemote       bool
		preferslocal      bool
		useDepot          bool
		useNixpacks       bool
		useManagedBuilder bool
		expected          DockerDaemonType
	}{
		{false, false, false, false, false, false, DockerDaemonTypeNone},
		{false, false, true, false, false, false, DockerDaemonTypeNone | DockerDaemonTypePrefersLocal},
		{false, true, false, false, false, false, DockerDaemonTypeNone | DockerDaemonTypeRemote},
		{false, true, true, false, false, false, DockerDaemonTypeNone | DockerDaemonTypeRemote | DockerDaemonTypePrefersLocal},
		{true, false, false, false, false, false, DockerDaemonTypeNone | DockerDaemonTypeLocal},
		{true, false, true, false, false, false, DockerDaemonTypeNone | DockerDaemonTypeLocal | DockerDaemonTypePrefersLocal},
		{true, true, false, false, false, false, DockerDaemonTypeNone | DockerDaemonTypeLocal | DockerDaemonTypeRemote},
		{true, true, true, false, false, false, DockerDaemonTypeNone | DockerDaemonTypeLocal | DockerDaemonTypeRemote | DockerDaemonTypePrefersLocal},
		{true, true, false, true, false, false, DockerDaemonTypeNone | DockerDaemonTypeDepot | DockerDaemonTypeRemote | DockerDaemonTypeLocal},
		{true, true, false, false, false, true, DockerDaemonTypeNone | DockerDaemonTypeRemote | DockerDaemonTypeLocal | DockerDaemonTypeManaged},
		{true, true, false, true, false, true, DockerDaemonTypeNone | DockerDaemonTypeRemote | DockerDaemonTypeLocal | DockerDaemonTypeManaged},
		{false, false, false, false, false, true, DockerDaemonTypeNone | DockerDaemonTypeRemote | DockerDaemonTypeManaged},
	}

	for _, test := range tests {
		m := NewDockerDaemonType(test.allowLocal, test.allowRemote, test.preferslocal, test.useDepot, test.useNixpacks, test.useManagedBuilder)
		assert.Equal(t, test.expected, m)
	}
}

func TestUsesRecreatableBuilder(t *testing.T) {
	assert.False(t, (&dockerClientFactory{}).usesRecreatableBuilder())
	assert.True(t, (&dockerClientFactory{remote: true}).usesRecreatableBuilder())
	assert.False(t, (&dockerClientFactory{remote: true, usedManagedBuilder: true}).usesRecreatableBuilder())
}

func TestManagedBuilderSetupErrors(t *testing.T) {
	failed := errors.New("builder allocation failed")
	calls := 0
	ctx := uiexutil.NewContextWithClient(t.Context(), &mock.UiexClient{
		CreateFlyManagedBuilderFunc: func(context.Context, string, string) (uiex.CreateFlyManagedBuilderResponse, error) {
			calls++

			return uiex.CreateFlyManagedBuilderResponse{}, failed
		},
	})
	t.Setenv("FLY_REMOTE_BUILDER_HOST", "tcp://builder.invalid:2375")
	_, _, err := remoteManagedBuilderMachine(ctx, "org")
	require.ErrorContains(t, err, "FLY_REMOTE_BUILDER_HOST")
	require.Zero(t, calls)

	t.Setenv("FLY_REMOTE_BUILDER_HOST", "")
	_, _, err = remoteManagedBuilderMachine(ctx, "org")
	require.ErrorIs(t, err, failed)
	require.Equal(t, 1, calls)
}

func TestSettings404AfterBuilderChanged(t *testing.T) {
	t.Setenv("FLY_REMOTE_BUILDER_HOST", "")
	t.Setenv("FLY_REMOTE_BUILDER_HOST_WG", "")
	t.Setenv("FLY_RCHAB_OVERRIDE_HOST", "tcp://[fd00::1]:2375")
	ios, _, _, _ := iostreams.Test()
	ctx := config.NewContext(iostreams.NewContext(t.Context(), ios), &config.Config{Tokens: new(tokens.Tokens)})
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = builderTransport(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "/flyio/v1/settings", r.URL.Path)

		return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
	})
	for _, scenario := range []string{"another builder", "reused name", "changed during probe", "new Machine", "after HTTPS", "same builder", "failed start", "invalid replacement", "host override", "lost delete response"} {
		t.Run(scenario, func(t *testing.T) {
			app := flaps.App{Name: "builder", ID: "original", Organization: flaps.AppOrganizationInfo{InternalNumericID: 7}}
			machine := &fly.Machine{ID: "m", PrivateIP: "fd00::1", State: "started"}
			var deleted string
			tunnelErr := errors.New("tunnel unavailable")
			deleteErr := errors.New("upgrade attempted")
			api := &mock.FlapsClient{
				ListAppsFunc: func(context.Context, flaps.ListAppsRequest) ([]flaps.App, error) {
					return []flaps.App{app}, nil
				},
				StartFunc: func(context.Context, string, string, string) (*fly.MachineStartResponse, error) {
					return nil, tunnelErr
				},
				GetAppFunc: func(_ context.Context, name string) (*flaps.App, error) {
					if name == "target" {
						return nil, tunnelErr
					}
					require.Equal(t, app.Name, name)
					if scenario == "changed during probe" {
						app.ID = "other"
					}

					return &app, nil
				},
				ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
					if scenario == "new Machine" {
						return []*fly.Machine{{ID: "replacement"}}, nil
					}

					return []*fly.Machine{machine}, nil
				},
				DeleteAppFunc: func(_ context.Context, name string) error {
					deleted = name

					return deleteErr
				},
			}
			ctx := flapsutil.NewContextWithClient(ctx, api)
			session := NewBuilderSession(nil, false)
			if scenario == "failed start" {
				machine.State = "stopped"
				p := &Provisioner{orgID: 7, session: session}
				_, _, err := p.EnsureBuilder(ctx, "iad", nil)
				require.ErrorIs(t, err, tunnelErr)
				machine.State = "started"
			} else {
				first := NewResolver(DockerDaemonTypeRemote, nil, "target", ios, true, session)
				_, err := first.dockerFactory.newRemoteDockerClient(ctx, api, ios, nil, true, false, &app, machine)
				require.ErrorIs(t, err, tunnelErr)
			}

			var attempts int
			switch scenario {
			case "host override":
				t.Setenv("FLY_REMOTE_BUILDER_HOST", "tcp://builder.invalid:2375")
			case "lost delete response":
				t.Setenv("FLY_FLAPS_BASE_URL", "http://builder.invalid")
				client, err := flaps.NewWithOptions(ctx, flaps.NewClientOpts{Transport: builderTransport(func(req *http.Request) (*http.Response, error) {
					require.Equal(t, http.MethodDelete, req.Method)
					require.Equal(t, "/v1/apps/builder", req.URL.Path)
					attempts++

					return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody, Request: req}, nil
				})})
				require.NoError(t, err)
				api.DeleteAppFunc = client.DeleteApp
			case "after HTTPS":
				session.compatibleBuilder.Store(new(dockerBuilderIdentity(&app, machine)))
				app.Name, app.ID = "other", "other"
			case "another builder", "failed start":
				app.Name, app.ID = "other", "other"
			case "invalid replacement":
				app.Name, app.ID = "other", "other"
				machine.Config = &fly.MachineConfig{Services: []fly.MachineService{{InternalPort: buildkitGRPCPort}}}
				p := &Provisioner{orgID: 7, session: session}
				_, _, err := p.EnsureBuilder(ctx, "iad", nil)
				require.ErrorIs(t, err, ShouldReplaceBuilderMachine)
				require.Empty(t, deleted)

				return
			case "reused name":
				app.ID = "other"
			}
			retry := NewResolver(DockerDaemonTypeRemote, nil, "target", ios, false, session)
			_, err := retry.dockerFactory.newRemoteDockerClient(ctx, api, ios, nil, false, false, &app, machine)
			switch scenario {
			case "same builder":
				require.ErrorIs(t, err, deleteErr)
				require.Equal(t, "builder", deleted)
			case "lost delete response":
				require.Error(t, err)
				require.Equal(t, 1, attempts)
			default:
				require.ErrorIs(t, err, errBuilderHTTPSUnsupported)
				require.Empty(t, deleted)
			}
		})
	}
}
