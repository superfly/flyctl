package agent_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/tokens"

	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/agent/agenttest"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func testBringUpApp() *fly.AppCompact {
	return &fly.AppCompact{
		Name: "acme-app",
		Organization: &fly.OrganizationBasic{
			Slug: "acme",
		},
	}
}

func testBringUpContext(t *testing.T, ios *iostreams.IOStreams) context.Context {
	t.Helper()

	ctx := iostreams.NewContext(t.Context(), ios)

	return config.NewContext(ctx, &config.Config{Tokens: new(tokens.Tokens)})
}

func TestBringUpAgentStopsProgressIndicatorOnTunnelError(t *testing.T) {
	agenttest.Start(t, "establish acme ", `Error contacting Fly.io API when probing "acme": network is unreachable`)

	ios, _, _, _ := iostreams.Test()
	ios.SetProgressIndicatorEnabled(true)

	ctx, cancel := context.WithTimeout(testBringUpContext(t, ios), 2*time.Second)
	defer cancel()

	_, _, err := agent.BringUpAgent(ctx, nil, testBringUpApp(), "", false)
	require.ErrorContains(t, err, "tunnel unavailable")
	require.False(t, ios.HasProgressIndicator(), "progress indicator should stop when WaitForTunnel fails")
}

func TestBringUpAgentStopsProgressIndicatorOnSuccess(t *testing.T) {
	agenttest.Start(t, "establish acme ", "")

	ios, _, _, _ := iostreams.Test()
	ios.SetProgressIndicatorEnabled(true)

	ctx, cancel := context.WithTimeout(testBringUpContext(t, ios), 2*time.Second)
	defer cancel()

	client, dialer, err := agent.BringUpAgent(ctx, nil, testBringUpApp(), "", false)
	require.NoError(t, err)
	require.NotNil(t, client)
	require.NotNil(t, dialer)
	require.False(t, ios.HasProgressIndicator(), "progress indicator should stop when WaitForTunnel succeeds")
}

func TestBringUpAgentQuietSkipsProgressIndicator(t *testing.T) {
	agenttest.Start(t, "establish acme ", `Error contacting Fly.io API when probing "acme": network is unreachable`)

	ios, _, _, _ := iostreams.Test()
	ios.SetProgressIndicatorEnabled(true)

	ctx, cancel := context.WithTimeout(testBringUpContext(t, ios), 2*time.Second)
	defer cancel()

	_, _, err := agent.BringUpAgent(ctx, nil, testBringUpApp(), "", true)
	require.ErrorContains(t, err, "tunnel unavailable")
	require.False(t, ios.HasProgressIndicator())
}

func TestBringUpAgentOrgSlug(t *testing.T) {
	for _, tc := range []struct {
		name, slug, network, wantRequest string
		wantLookups                      int
	}{
		{"slug only", "demo", "blue", "establish renamed blue", 1},
		{"alias only", "personal", "default", "establish personal ", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agenttest.Start(t, tc.wantRequest, "")
			ios, _, _, _ := iostreams.Test()
			ctx, cancel := context.WithTimeout(testBringUpContext(t, ios), 2*time.Second)
			defer cancel()
			org := &uiex.Organization{Slug: "renamed"}
			lookups := 0
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
				GetOrganizationFunc: func(_ context.Context, slug string) (*uiex.Organization, error) {
					lookups++
					require.Equal(t, tc.slug, slug)

					return org, nil
				},
			})

			_, _, err := agent.BringUpAgentOrgSlug(ctx, nil, tc.slug, tc.network, true)
			require.NoError(t, err)
			require.Equal(t, tc.wantLookups, lookups)
		})
	}
}
