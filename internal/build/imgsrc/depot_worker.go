package imgsrc

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"connectrpc.com/connect"
	depotapi "github.com/depot/depot-go/api"
	depotmachine "github.com/depot/depot-go/machine"
	cliv1 "github.com/depot/depot-go/proto/depot/cli/v1"
	"github.com/depot/depot-go/proto/depot/cli/v1/cliv1connect"
	"github.com/moby/buildkit/client"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiex"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

const depotBuilderPlatform = cliv1.BuilderPlatform_BUILDER_PLATFORM_AMD64

type depotWorker struct {
	machine     depotmachine.Machine
	client      *client.Client
	stopHealth  context.CancelFunc
	healthDone  chan struct{}
	proxy       *url.URL
	attempts    int
	startupEOFs int
}

func (w *depotWorker) connect(ctx context.Context, meta *uiex.BuilderMeta) (*client.Client, string, error) {
	c, hostname, err := w.connectDepotSDK(ctx, w.buildkitClient, meta)
	if err != nil && w.proxy != nil && isDepotUnknownAuthorityHandshake(err) {
		workerHost := (&url.URL{Host: strings.TrimPrefix(w.machine.Addr, "tcp://")}).Hostname()
		err = fmt.Errorf("the HTTPS proxy may be inspecting TLS to the Depot worker; add %q to NO_PROXY or use --depot=false: %w", workerHost, err)
	}

	return c, hostname, err
}

func (w *depotWorker) buildkitClient(ctx context.Context) (*client.Client, error) {
	w.attempts++
	if w.client != nil {
		return w.client, nil
	}
	target := strings.TrimPrefix(w.machine.Addr, "tcp://")
	proxy, err := http.ProxyFromEnvironment(&http.Request{URL: &url.URL{Scheme: "https", Host: target}})
	if err != nil {
		return nil, err
	}
	w.proxy = proxy

	opts := []client.ClientOpt{client.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
		addr = strings.TrimPrefix(addr, "tcp://")
		if proxy != nil {
			return dialDepotProxy(ctx, addr, proxy)
		}

		return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	})}
	// Machine.Client writes the credentials to temporary files. Keep them
	// in memory for both direct and proxied connections.
	if w.machine.Cert != "" {
		cert, err := tls.X509KeyPair([]byte(w.machine.Cert), []byte(w.machine.Key))
		if err != nil {
			return nil, fmt.Errorf("could not read certificate/key: %w", err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM([]byte(w.machine.CACert)) {
			return nil, errors.New("failed to append ca certs for Depot worker")
		}
		cfg := &tls.Config{ServerName: w.machine.ServerName, RootCAs: roots, Certificates: []tls.Certificate{cert}}
		opts = append(opts, client.WithGRPCDialOption(grpc.WithTransportCredentials(credentials.NewTLS(cfg))))
		if w.machine.ServerName != "" {
			opts = append(opts, client.WithGRPCDialOption(grpc.WithAuthority(w.machine.ServerName)))
		}
	}
	c, err := client.New(buildkitTracingContext(ctx), w.machine.Addr, opts...)
	if err == nil {
		w.client = c
	}

	return c, err
}

func (w *depotWorker) release() error {
	w.stopHealth()
	<-w.healthDone
	if w.client != nil {
		return w.client.Close()
	}

	return nil
}

// The SDK's Acquire can return from a canceled pending wait without stopping
// its health reporter. Own that lifecycle while reusing the SDK's RPC client.
func acquireDepotWorker(ctx context.Context, buildID, token string) (*depotWorker, error) {
	rpc := depotapi.NewBuildClient()
	// A successful worker can outlive its provisioning deadline.
	healthCtx, stopHealth := context.WithCancel(context.WithoutCancel(ctx))
	worker := &depotWorker{stopHealth: stopHealth, healthDone: make(chan struct{})}
	go func() {
		defer close(worker.healthDone)
		reportDepotWorkerHealth(healthCtx, rpc, buildID, token)
	}()

	active, err := waitForDepotWorker(ctx, rpc, buildID, token)
	if err != nil {
		_ = worker.release()
		return nil, err
	}
	worker.machine = depotmachine.Machine{
		Addr:       active.GetEndpoint(),
		ServerName: active.GetServerName(),
		CACert:     active.GetCaCert().GetCert(),
		Cert:       active.GetCert().GetCert(),
		Key:        active.GetCert().GetKey(),
	}

	return worker, nil
}

var errDepotWorkerDeadline = errors.New("timed out acquiring Depot worker")

func waitForDepotWorker(ctx context.Context, rpc cliv1connect.BuildServiceClient, buildID, token string) (_ *cliv1.GetBuildKitConnectionResponse_ActiveConnection, retErr error) {
	ctx, span := tracing.GetTracer().Start(ctx, "depot.acquire_worker", trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("depot.build.id", buildID)))
	if deadline, ok := ctx.Deadline(); ok {
		span.SetAttributes(attribute.Int64("depot.acquire.budget_ms", max(0, time.Until(deadline).Milliseconds())))
	}
	phase := "rpc"
	var calls, pendingResponses, lastWaitMs int64
	var rpcDuration, pendingDuration time.Duration
	defer func() {
		if (contextEnded(ctx) && (errors.Is(retErr, context.DeadlineExceeded) || connect.CodeOf(retErr) == connect.CodeDeadlineExceeded)) ||
			(connect.CodeOf(retErr) == connect.CodeDeadlineExceeded &&
				(errors.Is(retErr, context.DeadlineExceeded) || errors.Is(retErr, os.ErrDeadlineExceeded))) {
			retErr = fmt.Errorf("%w: %w", errDepotWorkerDeadline, retErr)
		}
		span.SetAttributes(
			attribute.String("depot.acquire.phase", phase),
			attribute.String("depot.acquire.outcome", depotConnectOutcome(ctx, retErr)),
			attribute.Int64("depot.acquire.rpc_calls", calls),
			attribute.Int64("depot.acquire.pending_responses", pendingResponses),
			attribute.Int64("depot.acquire.last_wait_ms", lastWaitMs),
			attribute.Int64("depot.acquire.rpc_duration_ms", rpcDuration.Milliseconds()),
			attribute.Int64("depot.acquire.pending_duration_ms", pendingDuration.Milliseconds()),
		)
		tracing.RecordError(ctx, span, retErr, "Depot worker acquisition failed")
		span.End()
	}()

	req := &cliv1.GetBuildKitConnectionRequest{
		BuildId:  buildID,
		Platform: depotBuilderPlatform,
		RequiredEngine: &cliv1.GetBuildKitConnectionRequest_RequiredEngine{
			Engine: &cliv1.GetBuildKitConnectionRequest_RequiredEngine_Buildkit{
				Buildkit: &cliv1.GetBuildKitConnectionRequest_RequiredEngine_BuildKitEngine{},
			},
		},
	}
	for {
		phase = "rpc"
		calls++
		started := time.Now()
		resp, err := rpc.GetBuildKitConnection(ctx, depotapi.WithAuthentication(connect.NewRequest(req), token))
		rpcDuration += time.Since(started)
		if err != nil {
			span.SetAttributes(attribute.String("depot.acquire.rpc_code", connect.CodeOf(err).String()))
			return nil, err
		}
		if active := resp.Msg.GetActive(); active != nil {
			phase = "active"
			return active, nil
		}
		pending := resp.Msg.GetPending()
		if pending == nil {
			phase = "response"
			return nil, errors.New("Depot returned no worker connection")
		}
		pendingResponses++
		lastWaitMs = int64(pending.GetWaitMs())
		phase = "pending"
		started = time.Now()
		select {
		case <-ctx.Done():
			pendingDuration += time.Since(started)
			return nil, ctx.Err()
		case <-time.After(time.Duration(pending.GetWaitMs()) * time.Millisecond):
			pendingDuration += time.Since(started)
		}
	}
}

func reportDepotWorkerHealth(ctx context.Context, rpc cliv1connect.BuildServiceClient, buildID, token string) {
	req := &cliv1.ReportBuildHealthRequest{BuildId: buildID, Platform: depotBuilderPlatform}
	for ctx.Err() == nil {
		reportCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, err := rpc.ReportBuildHealth(reportCtx, depotapi.WithAuthentication(connect.NewRequest(req), token))
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Printf("error reporting Depot build health: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}
