package imgsrc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/util/grpcerrors"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiex"
	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Readiness is retried once a second. Give a new worker time to finish starting,
// but do not spend the full five-minute provisioning deadline on a broken TLS endpoint.
const depotTLSHandshakeEOFLimit = 30

var errDepotProxyForbidden = errors.New("proxy refused CONNECT (HTTP 403). Check that the proxy allows CONNECT to the Depot worker")

// Keep the one-second readiness retry and retain the last completed error when
// cancellation wins.
func (w *depotWorker) connectDepotSDK(ctx context.Context, getClient func(context.Context) (*client.Client, error), meta *uiex.BuilderMeta) (c *client.Client, hostname string, err error) {
	return w.connectDepotSDKWithRetry(ctx, getClient, meta, time.Second)
}

func (w *depotWorker) connectDepotSDKWithRetry(ctx context.Context, getClient func(context.Context) (*client.Client, error), meta *uiex.BuilderMeta, retryDelay time.Duration) (c *client.Client, hostname string, err error) {
	ctx, span := tracing.GetTracer().Start(ctx, "depot.connect_worker")
	if deadline, ok := ctx.Deadline(); ok {
		span.SetAttributes(attribute.Int64("depot.connect.budget_ms", max(0, time.Until(deadline).Milliseconds())))
	}
	var attempts, probes, dialFailures, tlsFailures, prefaceFailures int
	var clientTime, probeTime time.Duration
	var last error
	var handshakeEOFs int
	defer func() {
		meta.DepotConnectionStage = depotConnectionStage(last)
		if err == nil {
			meta.DepotConnectionStage = "ready"
		}
		meta.DepotConnectionOutcome = depotConnectOutcome(ctx, err)
		span.SetAttributes(
			attribute.String("depot.connect.stage", meta.DepotConnectionStage),
			attribute.String("depot.connect.outcome", meta.DepotConnectionOutcome),
			attribute.Int("depot.connect.attempts", attempts),
			attribute.Int64("depot.connect.client_duration_ms", clientTime.Milliseconds()),
			attribute.Int("depot.connect.list_workers_calls", probes),
			attribute.Int64("depot.connect.list_workers_duration_ms", probeTime.Milliseconds()),
			attribute.Int("depot.connect.dial_errors", dialFailures),
			attribute.Int("depot.connect.tls_errors", tlsFailures),
			attribute.Int("depot.connect.preface_errors", prefaceFailures),
		)
		if err != nil {
			span.SetStatus(otelcodes.Error, "Depot worker connection failed")
		}
		span.End()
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
		attempts++
		started := time.Now()
		c, err = getClient(ctx)
		clientTime += time.Since(started)
		if err == nil {
			probes++
			started = time.Now()
			// The span above counts and times the probes, so trace only the
			// ones that fail for a reason other than the worker still starting.
			hostname, err = workerHostname(tracing.WithFailuresOnly(withReadinessProbe(ctx)), c)
			probeTime += time.Since(started)
			if st, ok := grpcerrors.AsGRPCStatus(err); ok && st.Code() == codes.Unavailable && st.Message() == buildkitStartupEOF {
				w.startupEOFs++
			}
		}
		if err == nil {
			return c, hostname, nil
		}
		// gRPC can reuse a connection error across probes. Count observations,
		// not physical connections, and leave pending handshakes unattributed.
		switch depotConnectionStage(err) {
		case "tcp_connect":
			dialFailures++
		case "tls_handshake":
			tlsFailures++
		case "post_handshake":
			prefaceFailures++
		}
		// gRPC flattens the dialer's error into Unavailable. Match only
		// dialDepotProxy's CONNECT refusal, not a 403 from the worker.
		if status.Code(err) == codes.Unavailable && strings.HasSuffix(status.Convert(err).Message(),
			`connection error: desc = "transport: Error while dialing: builder proxy CONNECT returned HTTP 403"`) {
			last = err
			// Keep the refusal non-retryable even if the provisioning deadline won.
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, "", fmt.Errorf("%w: %w", ctxErr, errDepotProxyForbidden)
			}

			return nil, "", errDepotProxyForbidden
		}
		if isDepotUnknownAuthorityHandshake(err) {
			last = err
			return nil, "", err
		}
		if isDepotTLSHandshakeEOF(err) {
			handshakeEOFs++
			if handshakeEOFs >= depotTLSHandshakeEOFLimit {
				last = err
				return nil, "", err
			}
		} else {
			handshakeEOFs = 0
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

func isDepotTLSHandshakeEOF(err error) bool {
	if status.Code(err) != codes.Unavailable {
		return false
	}

	return strings.Contains(status.Convert(err).Message(), "transport: authentication handshake failed: EOF")
}

// The provisioning deadline wraps the last completed ListWorkers error.
// A reset during the TLS handshake happens before the worker can accept a build.
func isDepotTLSResetTimeout(err error) bool {
	if !errors.Is(err, context.DeadlineExceeded) || status.Code(err) != codes.Unavailable {
		return false
	}
	message := status.Convert(err).Message()
	return strings.Contains(message, "transport: authentication handshake failed: read tcp ") &&
		(strings.HasSuffix(message, `: read: connection reset by peer"`) ||
			strings.HasSuffix(message, `: wsarecv: An existing connection was forcibly closed by the remote host."`))
}

// The provisioning deadline and the handshake deadline are distinct. Match
// the original ListWorkers status without the text added by error wrappers.
func isDepotTLSHandshakeDeadline(err error) bool {
	var rpcErr interface{ GRPCStatus() *status.Status }
	if !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &rpcErr) {
		return false
	}
	st := rpcErr.GRPCStatus()

	return st.Code() == codes.Unavailable &&
		st.Message() == `connection error: desc = "transport: authentication handshake failed: context deadline exceeded"`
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
	case errors.Is(outcomeErr, context.DeadlineExceeded), errors.Is(outcomeErr, os.ErrDeadlineExceeded):
		return "deadline_exceeded"
	default:
		return "error"
	}
}
