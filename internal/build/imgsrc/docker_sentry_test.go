package imgsrc

import (
	"context"
	"errors"
	"testing"

	getsentry "github.com/getsentry/sentry-go"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"

	"github.com/superfly/flyctl/agent/agenttest"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/iostreams"
)

func TestRemoteBuilderProbeReportedOnce(t *testing.T) {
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
	for _, tc := range []struct {
		name        string
		lookupErr   error
		wantFeature string
		wantError   string
	}{
		{"probe", nil, "agent-remote", probe},
		{"app lookup", errors.New("lookup failed"), "remote-build", "lookup failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			features = nil
			if tc.lookupErr == nil {
				agenttest.Start(t, "establish personal ", probe)
			}
			api := &mock.FlapsClient{GetAppFunc: func(context.Context, string) (*flaps.App, error) {
				return app, tc.lookupErr
			}}
			ctx := flapsutil.NewContextWithClient(ctx, api)
			_, err := newRemoteDockerClient(ctx, nil, api, "test", ios, nil, nil, true, false, app, machine)
			require.ErrorContains(t, err, tc.wantError)
			require.Equal(t, []string{tc.wantFeature}, features)
		})
	}
}
