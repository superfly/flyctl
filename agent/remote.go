package agent

import (
	"context"
	"fmt"

	"github.com/pkg/errors"
	"github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/internal/wireguard"
	"github.com/superfly/flyctl/iostreams"
	"go.opentelemetry.io/otel/trace"
)

type reportedTunnelError struct{ error }

func (e reportedTunnelError) Unwrap() error { return e.error }

// IsReportedTunnelError reports whether BringUpAgent handled a dialer
// failure. Stop at joined errors so an independent failure stays visible.
func IsReportedTunnelError(err error) bool {
	for ; err != nil; err = errors.Unwrap(err) {
		if _, ok := err.(reportedTunnelError); ok {
			return true
		}
	}

	return false
}

func BringUpAgent(ctx context.Context, client wireguard.WebClient, app *fly.AppCompact, network string, quiet bool) (*Client, Dialer, error) {
	io := iostreams.FromContext(ctx)

	span := trace.SpanFromContext(ctx)
	span.AddEvent("agent.startup.start")
	agentclient, err := Establish(ctx, client)
	span.AddEvent("agent.startup.finish")
	slug := app.Organization.Slug
	name := app.Name
	if err != nil {
		if !IsReportedStartError(err) {
			captureError(ctx, err, "agent-remote", slug, name)
		}

		return nil, nil, tracing.WithWorkflowErrorFallback(errors.Wrap(err, "can't establish agent"), tracing.WorkflowErrorWireGuardAgent)
	}

	span.AddEvent("agent.establish.start")
	dialer, err := agentclient.Dialer(ctx, slug, network)
	span.AddEvent("agent.establish.finish")
	if err != nil {
		captureError(ctx, err, "agent-remote", slug, name)

		code := tracing.WorkflowErrorCodeFor(err)
		if code == tracing.WorkflowErrorUnknown {
			code = tracing.WorkflowErrorWireGuardTunnelSetup
		}
		// Keep the existing CLI error chain while recording a typed cause.
		err = fmt.Errorf("ssh: can't build tunnel for %s: %w\n", slug, err)

		return nil, nil, tracing.WithWorkflowErrorCode(reportedTunnelError{err}, code)
	}

	if !quiet {
		io.StartProgressIndicatorMsg("Connecting to tunnel")
		defer io.StopProgressIndicator()
	}
	span.AddEvent("agent.probe.start")
	err = agentclient.WaitForTunnel(ctx, tunnelOrg(dialer.State(), slug), network)
	span.AddEvent("agent.probe.finish")
	if err != nil {
		captureError(ctx, err, "agent-remote", slug, name)

		code := tracing.WorkflowErrorWireGuardTunnelProbe
		if errors.Is(err, ErrTunnelUnavailable) {
			code = tracing.WorkflowErrorWireGuardTunnelUnavailable
		}

		return nil, nil, tracing.WithWorkflowErrorFallback(errors.Wrapf(err, "tunnel unavailable"), code)
	}

	return agentclient, dialer, nil
}

func BringUpAgentOrgSlug(ctx context.Context, client wireguard.WebClient, orgSlug string, network string, quiet bool) (*Client, Dialer, error) {
	return BringUpAgentForOrg(ctx, client, orgSlug, nil, network, quiet)
}

// BringUpAgentForOrg reuses the caller's organization lookup when available.
// Keep the original personal alias for older agents. Follow-up requests use
// the identity returned by the agent.
func BringUpAgentForOrg(ctx context.Context, client wireguard.WebClient, orgSlug string, org *uiex.Organization, network string, quiet bool) (*Client, Dialer, error) {
	if orgSlug != "personal" {
		if org == nil {
			var err error
			org, err = uiexutil.ClientFromContext(ctx).GetOrganization(ctx, orgSlug)
			if err != nil {
				return nil, nil, tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorOrganizationLookup)
			}
		}
		orgSlug = org.Slug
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
