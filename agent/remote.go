package agent

import (
	"context"
	"fmt"

	"github.com/pkg/errors"
	"github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/internal/wireguard"
	"github.com/superfly/flyctl/iostreams"
)

func BringUpAgent(ctx context.Context, client wireguard.WebClient, app *fly.AppCompact, network string, quiet bool) (*Client, Dialer, error) {
	io := iostreams.FromContext(ctx)

	agentclient, err := Establish(ctx, client)
	slug := app.Organization.Slug
	name := app.Name
	if err != nil {
		captureError(ctx, err, "agent-remote", slug, name)

		return nil, nil, tracing.WithWorkflowErrorFallback(errors.Wrap(err, "can't establish agent"), tracing.WorkflowErrorWireGuardAgent)
	}

	dialer, err := agentclient.Dialer(ctx, slug, network)
	if err != nil {
		captureError(ctx, err, "agent-remote", slug, name)

		code := tracing.WorkflowErrorCodeFor(err)
		if code == tracing.WorkflowErrorUnknown {
			code = tracing.WorkflowErrorWireGuardTunnelSetup
		}
		// Keep the existing CLI error chain while recording a typed cause.
		return nil, nil, tracing.WithWorkflowErrorCode(fmt.Errorf("ssh: can't build tunnel for %s: %s\n", slug, err), code)
	}

	if !quiet {
		io.StartProgressIndicatorMsg("Connecting to tunnel")
	}
	if err := agentclient.WaitForTunnel(ctx, tunnelOrg(dialer.State(), slug), network); err != nil {
		captureError(ctx, err, "agent-remote", slug, name)

		code := tracing.WorkflowErrorWireGuardTunnelProbe
		if errors.Is(err, ErrTunnelUnavailable) {
			code = tracing.WorkflowErrorWireGuardTunnelUnavailable
		}

		return nil, nil, tracing.WithWorkflowErrorFallback(errors.Wrapf(err, "tunnel unavailable"), code)
	}
	if !quiet {
		io.StopProgressIndicator()
	}

	return agentclient, dialer, nil
}

func BringUpAgentOrgSlug(ctx context.Context, client wireguard.WebClient, orgSlug string, network string, quiet bool) (*Client, Dialer, error) {
	if orgSlug != "personal" {
		// Preserve the account-relative alias for establishment with older agents.
		// Follow-up requests use the identity returned by the agent.
		uiexClient := uiexutil.ClientFromContext(ctx)
		uiexOrg, err := uiexClient.GetOrganization(ctx, orgSlug)
		if err != nil {
			return nil, nil, tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorOrganizationLookup)
		}

		orgSlug = uiexOrg.Slug
	}

	appCompact := &fly.AppCompact{
		// Name is only used for additional context in error reporting, so for
		// simplicity we're going to ignore it.
		Name: "",
		Organization: &fly.OrganizationBasic{
			Slug: orgSlug,
		},
	}

	// The default network is referred "default" by flaps and "" by web.
	if network == "default" {
		network = ""
	}

	return BringUpAgent(ctx, client, appCompact, network, quiet)
}
