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
	"strings"
	"time"

	"connectrpc.com/connect"
	depotapi "github.com/depot/depot-go/api"
	depotmachine "github.com/depot/depot-go/machine"
	cliv1 "github.com/depot/depot-go/proto/depot/cli/v1"
	"github.com/depot/depot-go/proto/depot/cli/v1/cliv1connect"
	"github.com/moby/buildkit/client"
	"github.com/superfly/flyctl/internal/uiex"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

const depotBuilderPlatform = cliv1.BuilderPlatform_BUILDER_PLATFORM_AMD64

type depotWorker struct {
	machine    depotmachine.Machine
	client     *client.Client
	stopHealth context.CancelFunc
	healthDone chan struct{}
	proxy      *url.URL
}

func (w *depotWorker) connect(ctx context.Context, meta *uiex.BuilderMeta) (*client.Client, string, error) {
	c, hostname, err := connectDepotSDK(ctx, w.buildkitClient, meta)
	if err != nil && w.proxy != nil && isDepotUnknownAuthorityHandshake(err) {
		workerHost := (&url.URL{Host: strings.TrimPrefix(w.machine.Addr, "tcp://")}).Hostname()
		err = fmt.Errorf("the HTTPS proxy may be inspecting TLS to the Depot worker; add %q to NO_PROXY or use --depot=false: %w", workerHost, err)
	}

	return c, hostname, err
}

func (w *depotWorker) buildkitClient(ctx context.Context) (*client.Client, error) {
	if w.client != nil {
		return w.client, nil
	}
	target := strings.TrimPrefix(w.machine.Addr, "tcp://")
	proxy, err := http.ProxyFromEnvironment(&http.Request{URL: &url.URL{Scheme: "https", Host: target}})
	if err != nil {
		return nil, err
	}
	w.proxy = proxy
	ctx = buildkitTracingContext(ctx)
	var c *client.Client
	if proxy == nil {
		c, err = w.machine.Client(ctx)
	} else {
		opts := []client.ClientOpt{client.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			return dialDepotProxy(ctx, strings.TrimPrefix(addr, "tcp://"), proxy)
		})}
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
		c, err = client.New(ctx, w.machine.Addr, opts...)
	}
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
// its health reporter. Own that lifecycle while reusing the SDK's RPC and
// BuildKit clients.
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

func waitForDepotWorker(ctx context.Context, rpc cliv1connect.BuildServiceClient, buildID, token string) (*cliv1.GetBuildKitConnectionResponse_ActiveConnection, error) {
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
		resp, err := rpc.GetBuildKitConnection(ctx, depotapi.WithAuthentication(connect.NewRequest(req), token))
		if err != nil {
			return nil, err
		}
		if active := resp.Msg.GetActive(); active != nil {
			return active, nil
		}
		pending := resp.Msg.GetPending()
		if pending == nil {
			return nil, errors.New("Depot returned no worker connection")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(pending.GetWaitMs()) * time.Millisecond):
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
