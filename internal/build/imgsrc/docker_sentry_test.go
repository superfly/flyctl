package imgsrc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	getsentry "github.com/getsentry/sentry-go"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"

	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/agent/agenttest"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/sentry"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func TestRemoteBuilderSetupReportedOnce(t *testing.T) {
	t.Setenv("FLY_REMOTE_BUILDER_HOST_WG", "")
	t.Setenv("FLY_RCHAB_OVERRIDE_HOST", "tcp://[fd00::1]:2375")
	const probe = `Error contacting Fly.io API when probing "personal": timed out (context deadline exceeded)`

	var features []string
	client, err := getsentry.NewClient(getsentry.ClientOptions{BeforeSend: func(event *getsentry.Event, _ *getsentry.EventHint) *getsentry.Event {
		features = append(features, event.Tags["feature"])

		return nil
	}})
	require.NoError(t, err)
	hub := getsentry.CurrentHub()
	previous := hub.Client()
	hub.BindClient(client)
	t.Cleanup(func() { hub.BindClient(previous) })

	ios, _, _, _ := iostreams.Test()
	ctx := config.NewContext(iostreams.NewContext(t.Context(), ios), &config.Config{Tokens: new(tokens.Tokens)})
	app := &flaps.App{Name: "builder", Organization: flaps.AppOrganizationInfo{Slug: "personal"}}
	machine := &fly.Machine{PrivateIP: "fd00::1"}
	unavailable := tracing.WithWorkflowErrorCode(agent.ErrTunnelUnavailable, tracing.WorkflowErrorWireGuardTunnelUnavailable)
	// A workflow code alone doesn't mean the agent reported the error.
	lookup := tracing.WithWorkflowErrorCode(errors.New("lookup failed"), tracing.WorkflowErrorWireGuardTunnelSetup)
	for _, tc := range []struct {
		name           string
		lookupErr      error
		wantFeature    string
		wantError      string
		missingLockDir bool
		establishErr   string
	}{
		{"establish", nil, "agent-remote", "can't build tunnel for personal: setup failed", false, "setup failed"},
		{"probe", nil, "agent-remote", probe, false, ""},
		{"unavailable", unavailable, "agent-remote", agent.ErrTunnelUnavailable.Error(), false, ""},
		{"app lookup", lookup, "remote-build", "lookup failed", false, ""},
		{"agent start lock", nil, "", "failed to acquire agent start lock", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			features = nil
			if tc.missingLockDir {
				t.Setenv(agent.TokenModeEnvKey, "1")
				t.Setenv(agent.SocketPathEnvKey, filepath.Join(t.TempDir(), "missing", "agent.sock"))
			} else if tc.establishErr != "" {
				agenttest.StartWithEstablishError(t, "establish personal ", tc.establishErr)
			} else if tc.lookupErr == nil {
				agenttest.Start(t, "establish personal ", probe)
			}
			api := &mock.FlapsClient{GetAppFunc: func(context.Context, string) (*flaps.App, error) {
				// The fake agent returns plain text, which loses the sentinel.
				// Simulate the agent's report and typed error at the setup boundary.
				if errors.Is(tc.lookupErr, agent.ErrTunnelUnavailable) {
					sentry.CaptureException(agent.ErrTunnelUnavailable, sentry.WithTag("feature", "agent-remote"))
				}

				return app, tc.lookupErr
			}}
			ctx := flapsutil.NewContextWithClient(ctx, api)
			factory := &dockerClientFactory{appName: "test", session: new(BuilderSession)}
			_, err := factory.newRemoteDockerClient(ctx, api, ios, nil, true, false, app, machine)
			require.ErrorContains(t, err, tc.wantError)
			if tc.missingLockDir {
				require.ErrorIs(t, err, os.ErrNotExist)
			}
			if tc.lookupErr != nil {
				require.ErrorIs(t, err, tc.lookupErr)
			}
			require.Equal(t, []string{tc.wantFeature}, features)
			if tc.establishErr != "" {
				require.Equal(t, tracing.WorkflowErrorWireGuardTunnelSetup, tracing.WorkflowErrorCodeFor(err))
				require.False(t, agent.IsReportedTunnelError(errors.Join(err, lookup)))
			}
		})
	}
}

func TestCreateBuildReportsAllButMissingApp(t *testing.T) {
	var features []string
	client, err := getsentry.NewClient(getsentry.ClientOptions{BeforeSend: func(event *getsentry.Event, _ *getsentry.EventHint) *getsentry.Event {
		features = append(features, event.Tags["feature"])

		return nil
	}})
	require.NoError(t, err)
	hub := getsentry.CurrentHub()
	previous := hub.Client()
	hub.BindClient(client)
	t.Cleanup(func() { hub.BindClient(previous) })

	for _, tc := range []struct {
		name string
		err  error
		want []string
	}{
		{"missing app", fmt.Errorf("create build failed (status 404): %w", uiex.ErrBuildAppNotFound), nil},
		{"same text without the sentinel", errors.New("create build failed (status 404): " + uiex.ErrBuildAppNotFound.Error()), []string{"build-api-create-build"}},
		{"server error", errors.New("create build failed (status 500): internal error"), []string{"build-api-create-build"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			features = nil
			ctx := uiexutil.NewContextWithClient(t.Context(), &mock.UiexClient{CreateBuildFunc: func(context.Context, uiex.CreateBuildRequest) (*uiex.BuildResponse, error) {
				return nil, tc.err
			}})
			r := &Resolver{appName: "test", dockerFactory: &dockerClientFactory{appName: "test"}}

			bld, err := r.createBuildGql(ctx, nil, nil)
			require.ErrorIs(t, err, tc.err)
			require.True(t, bld.CreateApiFailed)
			require.Equal(t, tc.want, features)
		})
	}
}
