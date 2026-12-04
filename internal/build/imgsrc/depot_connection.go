package imgsrc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	depotmachine "github.com/depot/depot-go/machine"
	"github.com/moby/buildkit/client"
	"github.com/superfly/flyctl/internal/uiex"
)

// Keep SDK client/TLS/Release ownership and the one-second readiness retry.
// Unlike Connect, retain the last completed error when cancellation wins.
func connectDepotSDK(ctx context.Context, machine *depotmachine.Machine, meta *uiex.BuilderMeta) (c *client.Client, hostname string, err error) {
	return connectDepotSDKWithRetry(ctx, machine, meta, time.Second)
}

func connectDepotSDKWithRetry(ctx context.Context, machine *depotmachine.Machine, meta *uiex.BuilderMeta, retryDelay time.Duration) (c *client.Client, hostname string, err error) {
	var last error
	defer func() {
		meta.DepotConnectionStage = depotConnectionStage(last)
		if err == nil {
			meta.DepotConnectionStage = "ready"
		}
		meta.DepotConnectionOutcome = depotConnectOutcome(ctx, err)
	}()
	for {
		if ctx.Err() != nil {
			if last == nil {
				return nil, "", ctx.Err()
			}
			if ctx.Err() == context.DeadlineExceeded {
				return nil, "", fmt.Errorf("timed out connecting to machine: %w: %w", ctx.Err(), last)
			}

			return nil, "", fmt.Errorf("%w: %w", ctx.Err(), last)
		}
		// Keep the hostname from the readiness probe to avoid another ListWorkers after Solve.
		c, err = machine.Client(ctx)
		if err == nil {
			hostname, err = workerHostname(ctx, c)
		}
		if err == nil {
			return c, hostname, nil
		}
		if isDepotUnknownAuthorityHandshake(err) {
			last = err
			return nil, "", err
		}
		// A terminal context-only error must not erase an earlier observation.
		if last == nil || !contextEnded(ctx) || depotConnectionStage(err) != "connecting" {
			last = err
		}
		timer := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

func isDepotUnknownAuthorityHandshake(err error) bool {
	if err == nil {
		return false
	}
	text := err.Error()

	return strings.Contains(text, "transport: authentication handshake failed:") &&
		strings.Contains(text, "x509: certificate signed by unknown authority")
}

// contextEnded also treats a passed deadline as ended. gRPC labels an RPC that
// fails after the deadline as DeadlineExceeded before the context timer fires,
// so a deadline-caused failure can be observed while ctx.Err() is still nil.
func contextEnded(ctx context.Context) bool {
	if ctx.Err() != nil {
		return true
	}
	deadline, ok := ctx.Deadline()

	return ok && !time.Now().Before(deadline)
}

// These markers belong to the pinned BuildKit/gRPC transport. They describe
// observed failures, not proof of an ingress authentication or routing cause.
// Unknown errors (including a still-pending handshake) stay connecting.
func depotConnectionStage(err error) string {
	if err == nil {
		return "connecting"
	}
	switch text := err.Error(); {
	case strings.Contains(text, "transport: Error while dialing:"):
		return "tcp_connect"
	case strings.Contains(text, "transport: authentication handshake failed:"):
		return "tls_handshake"
	case strings.Contains(text, "error reading server preface:"):
		return "post_handshake"
	case strings.Contains(text, "could not read certificate/key:"), strings.Contains(text, "failed to append ca certs"):
		return "client_configuration"
	default:
		return "connecting"
	}
}

func depotConnectOutcome(ctx context.Context, err error) string {
	if err == nil {
		return "success"
	}
	outcomeErr := ctx.Err()
	if outcomeErr == nil {
		outcomeErr = err
	}
	switch {
	case errors.Is(outcomeErr, context.Canceled):
		return "canceled"
	case errors.Is(outcomeErr, context.DeadlineExceeded):
		return "deadline_exceeded"
	default:
		return "error"
	}
}
