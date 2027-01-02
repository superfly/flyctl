package imgsrc

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	cliv1 "github.com/depot/depot-go/proto/depot/cli/v1"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
	otelcodes "go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestAutomaticDepotRPCDeadlinesReachDocker(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"context deadline", context.DeadlineExceeded},
		{"dial deadline", os.ErrDeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := uiexutil.NewContextWithClient(t.Context(), &mock.UiexClient{})
			streams, _, _, stderr := iostreams.Test()
			var rpcCalls, depotAttempts, dockerRuns int
			client := depotAcquisitionClient{get: func(ctx context.Context, _ *connect.Request[cliv1.GetBuildKitConnectionRequest]) (*connect.Response[cliv1.GetBuildKitConnectionResponse], error) {
				rpcCalls++
				require.NoError(t, ctx.Err())
				return nil, connect.NewError(connect.CodeDeadlineExceeded, tc.cause)
			}}
			depot := &namedImageBuilder{name: "depot.dev", run: func(ctx context.Context, _ *dockerClientFactory, streams *iostreams.IOStreams, opts ImageOptions, state *build) (*DeploymentImage, string, error) {
				image, err := depotBuildWithAttempt(ctx, streams, opts, "", state, DepotBuilderScopeOrganization, time.Minute,
					func(ctx context.Context, _ *iostreams.IOStreams, _ ImageOptions, _ string, state *build, _ depotBuilderScope, _ time.Duration) (*DeploymentImage, bool, error) {
						depotAttempts++
						state.BuilderMeta.DepotConnectionStage = "acquire"
						_, err := waitForDepotWorker(ctx, client, "test-build", "test-token")
						return nil, true, err
					})

				return image, "", err
			}}
			docker := &namedImageBuilder{name: "Dockerfile", run: func(context.Context, *dockerClientFactory, *iostreams.IOStreams, ImageOptions, *build) (*DeploymentImage, string, error) {
				dockerRuns++
				return &DeploymentImage{ID: "sha256:image"}, "", nil
			}}
			resolver := &Resolver{appName: "app", dockerFactory: &dockerClientFactory{mode: DockerDaemonTypeDepot | DockerDaemonTypeRemote, appName: "app"}, depotFallback: new(DepotFallback)}
			image, err := resolver.buildImageWithStrategies(ctx, streams, ImageOptions{AppName: "app"}, []imageBuilder{depot, docker}, nil)
			require.NoError(t, err)
			require.Equal(t, "sha256:image", image.ID)
			require.Equal(t, 2, rpcCalls)
			require.Equal(t, 2, depotAttempts)
			require.Equal(t, 1, dockerRuns)
			require.Contains(t, stderr.String(), "retrying with a Docker builder")
		})
	}
}

func TestAutomaticDepotNegativeDNSFallback(t *testing.T) {
	for _, tc := range []struct {
		name           string
		explicit       bool
		noDocker       bool
		cancel         bool
		secondSucceeds bool
		dockerFails    bool
		wantDocker     bool
	}{
		{name: "Docker succeeds", wantDocker: true},
		{name: "Docker fails", wantDocker: true, dockerFails: true},
		{name: "second Depot attempt succeeds", secondSucceeds: true},
		{name: "explicit Depot", explicit: true},
		{name: "no Docker fallback", noDocker: true},
		{name: "caller cancellation", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(uiexutil.NewContextWithClient(t.Context(), &mock.UiexClient{}))
			defer cancel()
			streams, _, _, _ := iostreams.Test()
			var rpcCalls, dockerRuns int
			fallback := new(DepotFallback)
			dnsErr := connect.NewError(connect.CodeUnavailable, &net.DNSError{Name: "api.depot.dev", IsNotFound: true})
			client := depotAcquisitionClient{get: func(context.Context, *connect.Request[cliv1.GetBuildKitConnectionRequest]) (*connect.Response[cliv1.GetBuildKitConnectionResponse], error) {
				rpcCalls++
				if tc.cancel && rpcCalls == 2 {
					cancel()
				}
				if tc.secondSucceeds && rpcCalls == 2 {
					return connect.NewResponse(activeConnection("tcp://worker.test", "worker.test", "cert", "key")), nil
				}

				return nil, dnsErr
			}}
			depot := &namedImageBuilder{name: "depot.dev", run: func(ctx context.Context, _ *dockerClientFactory, streams *iostreams.IOStreams, opts ImageOptions, state *build) (*DeploymentImage, string, error) {
				image, err := depotBuildWithAttempt(ctx, streams, opts, "", state, DepotBuilderScopeOrganization, time.Minute,
					func(ctx context.Context, _ *iostreams.IOStreams, _ ImageOptions, _ string, state *build, _ depotBuilderScope, _ time.Duration) (*DeploymentImage, bool, error) {
						state.BuilderMeta.DepotConnectionStage = "acquire"
						_, err := waitForDepotWorker(ctx, client, "test-build", "test-token")
						if err == nil {
							return &DeploymentImage{ID: "sha256:depot"}, false, nil
						}

						return nil, true, err
					})

				return image, "", err
			}}
			strategies := []imageBuilder{depot}
			if !tc.noDocker {
				strategies = append(strategies, &namedImageBuilder{name: "Dockerfile", run: func(context.Context, *dockerClientFactory, *iostreams.IOStreams, ImageOptions, *build) (*DeploymentImage, string, error) {
					dockerRuns++
					require.True(t, fallback.usingDocker(), "preserve the configured Docker builder during fallback")
					if tc.dockerFails {
						return nil, "", errors.New("Docker build failed")
					}

					return &DeploymentImage{ID: "sha256:docker"}, "", nil
				}})
			}
			resolver := &Resolver{appName: "app", dockerFactory: &dockerClientFactory{mode: DockerDaemonTypeDepot | DockerDaemonTypeRemote, appName: "app"}}
			if !tc.explicit {
				resolver.depotFallback = fallback
			}
			image, err := resolver.buildImageWithStrategies(ctx, streams, ImageOptions{AppName: "app"}, strategies, nil)
			require.Equal(t, 2, rpcCalls)
			if tc.secondSucceeds {
				require.NoError(t, err)
				require.Equal(t, "sha256:depot", image.ID)
			} else if tc.wantDocker && !tc.dockerFails {
				require.NoError(t, err)
				require.Equal(t, "sha256:docker", image.ID)
			} else {
				require.Error(t, err)
			}
			if tc.wantDocker {
				require.Equal(t, 1, dockerRuns)
			} else {
				require.Zero(t, dockerRuns)
			}
		})
	}
}

type namedImageBuilder struct {
	name string
	run  imageBuilderFunc
}

func (b *namedImageBuilder) Name() string { return b.name }

func (b *namedImageBuilder) Run(ctx context.Context, factory *dockerClientFactory, streams *iostreams.IOStreams, opts ImageOptions, build *build) (*DeploymentImage, string, error) {
	return b.run(ctx, factory, streams, opts, build)
}

func TestDepotFallback(t *testing.T) {
	certFailure := &depotFallbackError{err: &depotCertificateError{error: errors.New("x509: certificate signed by unknown authority")}}
	workerDeadline := &depotFallbackError{err: errDepotWorkerDeadline}
	tlsTimeout := &depotFallbackError{err: errors.Join(context.DeadlineExceeded, status.Error(codes.Unavailable, depotHandshakeDeadlineMessage))}
	reset := status.Error(codes.Unavailable, `connection error: desc = "transport: authentication handshake failed: read tcp 127.0.0.1:1234->127.0.0.1:443: read: connection reset by peer"`)
	resetTimeout := &depotFallbackError{err: errors.Join(context.DeadlineExceeded, reset)}
	handshakeEOF := &depotFallbackError{err: status.Error(codes.Unavailable, `connection error: desc = "transport: authentication handshake failed: EOF"`)}
	dockerErr := errors.New("Docker build failed")
	for _, tc := range []struct {
		name       string
		depotErr   error
		explicit   bool
		noDocker   bool
		cancel     bool
		wantDocker bool
		dockerErr  error
	}{
		{name: "repeated certificate failure", depotErr: certFailure, wantDocker: true},
		{name: "Docker fails after certificate failure", depotErr: certFailure, wantDocker: true, dockerErr: dockerErr},
		{name: "TLS handshake deadline", depotErr: tlsTimeout, wantDocker: true},
		{name: "Docker fails after TLS handshake deadline", depotErr: tlsTimeout, wantDocker: true, dockerErr: dockerErr},
		{name: "explicit Depot after TLS handshake deadline", depotErr: tlsTimeout, explicit: true},
		{name: "caller canceled after TLS handshake deadline", depotErr: tlsTimeout, cancel: true},
		{name: "TLS reset timeout", depotErr: resetTimeout, wantDocker: true},
		{name: "explicit Depot after TLS resets", depotErr: resetTimeout, explicit: true},
		{name: "caller canceled after TLS resets", depotErr: resetTimeout, cancel: true},
		{name: "persistent TLS EOF", depotErr: handshakeEOF, wantDocker: true},
		{name: "Docker fails after persistent TLS EOF", depotErr: handshakeEOF, wantDocker: true, dockerErr: dockerErr},
		{name: "unclassified TLS EOF", depotErr: handshakeEOF.err},
		{name: "worker deadline", depotErr: workerDeadline, wantDocker: true},
		{name: "Docker fails after worker deadline", depotErr: workerDeadline, wantDocker: true, dockerErr: dockerErr},
		{name: "explicit Depot", depotErr: workerDeadline, explicit: true},
		{name: "no configured Docker strategy", depotErr: workerDeadline, noDocker: true},
		{name: "caller canceled", depotErr: workerDeadline, cancel: true},
		{name: "unclassified deadline", depotErr: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{})
			streams, _, _, stderr := iostreams.Test()
			depot := &namedImageBuilder{name: "depot.dev", run: func(context.Context, *dockerClientFactory, *iostreams.IOStreams, ImageOptions, *build) (*DeploymentImage, string, error) {
				if tc.cancel {
					cancel()
				}
				return nil, "", tc.depotErr
			}}
			strategies := []imageBuilder{depot}
			var dockerRuns int
			if !tc.noDocker {
				strategies = append(strategies, &namedImageBuilder{name: "Dockerfile", run: func(context.Context, *dockerClientFactory, *iostreams.IOStreams, ImageOptions, *build) (*DeploymentImage, string, error) {
					dockerRuns++
					if tc.dockerErr != nil {
						return nil, "", tc.dockerErr
					}
					return &DeploymentImage{ID: "sha256:image"}, "", nil
				}})
			}
			resolver := &Resolver{
				appName:       "app",
				dockerFactory: &dockerClientFactory{mode: DockerDaemonTypeDepot | DockerDaemonTypeRemote, appName: "app"},
			}
			if !tc.explicit {
				resolver.depotFallback = new(DepotFallback)
			}
			opts := ImageOptions{AppName: "app", Tag: "registry.example/app:deploy", Target: "release"}
			image, err := resolver.buildImageWithStrategies(ctx, streams, opts, strategies, nil)
			if !tc.wantDocker {
				require.Zero(t, dockerRuns)
				require.False(t, resolver.depotFallback.usingDocker())
				require.NotContains(t, stderr.String(), "retrying with a Docker builder")
				require.ErrorIs(t, err, tc.depotErr)
				return
			}
			require.Equal(t, 1, dockerRuns)
			if tc.depotErr == certFailure {
				require.Contains(t, stderr.String(), "certificate signed by unknown authority")
			}
			require.Equal(t, &opts, resolver.depotFallback.dockerOptions, "a transport retry must reuse the Docker build options")
			require.Contains(t, stderr.String(), "retrying with a Docker builder")
			if tc.dockerErr != nil {
				require.ErrorIs(t, err, tc.dockerErr)
				require.Nil(t, image)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "sha256:image", image.ID)
		})
	}
}

// Deploy fails a build over to HTTPS only when it went over WireGuard, so an
// org builder reached over WireGuard must count as such even when provisioning
// fails before any connection is made.
func TestUsedWireguardAfterFailedOrgBuilder(t *testing.T) {
	cases := []struct {
		name      string
		wireguard bool
		want      bool
	}{
		{name: "over wireguard", wireguard: true, want: true},
		{name: "over https", wireguard: false, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := config.NewContext(context.Background(), &config.Config{Tokens: &tokens.Tokens{}})
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				GetAppFunc: func(_ context.Context, name string) (*flaps.App, error) {
					return &flaps.App{Name: name, Organization: flaps.AppOrganizationInfo{Slug: "my-org"}}, nil
				},
			})
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
				GetOrganizationFunc: func(context.Context, string) (*uiex.Organization, error) {
					return nil, errors.New("api unavailable")
				},
			})
			ios, _, _, _ := iostreams.Test()
			resolver := NewResolver(DockerDaemonTypeRemote, nil, "my-app", ios, tc.wireguard, nil, WithProvisioner(&Provisioner{}))

			_, err := resolver.StartHeartbeat(ctx)

			require.ErrorContains(t, err, "api unavailable")
			assert.Equal(t, tc.want, resolver.UsedWireguard())
		})
	}
}

func TestDeploymentImage(t *testing.T) {
	image := &DeploymentImage{
		ID:     "img_8rlxp2nzn32np3jq",
		Tag:    "docker-hub-mirror.fly.io/flyio/postgres-flex:16",
		Digest: "sha256:f107dbfaa732063b31ee94aa728c4f5648a672259fd62bfaa245f9b7a53b5479",
		Size:   123,
	}
	assert.Equal(t, "docker-hub-mirror.fly.io/flyio/postgres-flex:16@sha256:f107dbfaa732063b31ee94aa728c4f5648a672259fd62bfaa245f9b7a53b5479", image.String())

	image.Digest = ""
	assert.Equal(t, "docker-hub-mirror.fly.io/flyio/postgres-flex:16", image.String())
}

func TestDeploymentImagePinned(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	image := &DeploymentImage{
		Tag:    "haproxy@" + digest,
		Digest: digest,
	}
	assert.Equal(t, image.Tag, image.String())

	image.Tag = "haproxy:latest@" + digest
	assert.Equal(t, image.Tag, image.String())

	image.Digest = "sha256:" + strings.Repeat("b", 64)
	assert.Empty(t, image.ImagePin(), "a resolved child must not replace an explicit index")
	assert.Equal(t, "haproxy:latest@"+image.Digest, image.String())

	image.Digest = ""
	assert.Equal(t, image.Tag, image.String())
}

func TestHeartbeat(t *testing.T) {
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "", http.NoBody)
	require.NoError(t, err)
	assert.Error(t, heartbeat(t.Context(), &http.Client{}, req))
}

func TestHeartbeatResponseSpan(t *testing.T) {
	recorder := recordBuilderSpans(t)

	for _, tc := range []struct {
		name   string
		status int
		want   sdktrace.Status
	}{
		{"accepted", http.StatusAccepted, sdktrace.Status{}},
		{"unauthorized", http.StatusUnauthorized, sdktrace.Status{Code: otelcodes.Error, Description: "heartbeat refused"}},
		{"no endpoint", http.StatusNotFound, sdktrace.Status{Code: otelcodes.Error, Description: "no heartbeat endpoint"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder.Reset()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte("builder says no"))
			}))
			defer server.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, http.NoBody)
			require.NoError(t, err)

			err = heartbeat(t.Context(), server.Client(), req)

			spans := recorder.Ended()
			require.Len(t, spans, 1)
			require.Equal(t, tc.want, spans[0].Status())
			if tc.want.Code != otelcodes.Error {
				require.NoError(t, err)
				require.Empty(t, spans[0].Events())

				return
			}
			var refused *httpError
			require.ErrorAs(t, err, &refused)
			require.Equal(t, httpError{StatusCode: tc.status, Body: "builder says no"}, *refused)
			require.Len(t, spans[0].Events(), 1)
			require.Equal(t, "exception", spans[0].Events()[0].Name)
		})
	}
}

func TestStartHeartbeat(t *testing.T) {
	ctx := context.Background()
	ctx = config.NewContext(ctx, &config.Config{
		Tokens: &tokens.Tokens{},
	})

	dc, err := client.New(client.WithHost("tcp://127.0.0.1:2375"))
	assert.NoError(t, err)

	resolver := Resolver{
		dockerFactory: &dockerClientFactory{
			remote: true,
			remoteFn: func(ctx context.Context, build *build) (*remoteClient, error) {
				return &remoteClient{dc, &http.Client{}}, nil
			},
			apiClient: nil,
			appName:   "myapp",
		},
		apiClient: nil,
		heartbeatFn: func(ctx context.Context, client *http.Client, req *http.Request) error {
			return nil
		},
		provisioner: &Provisioner{},
	}

	_, err = resolver.StartHeartbeat(ctx)
	assert.NoError(t, err)
}

func TestStartHeartbeatOverWireGuardlessTransport(t *testing.T) {
	ctx := config.NewContext(t.Context(), &config.Config{Tokens: &tokens.Tokens{}})
	type receivedRequest struct {
		host     string
		path     string
		username string
		password string
		overTLS  bool
	}
	requests := make(chan receivedRequest, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Host != "fly-builder-example.fly.dev" {
			http.Error(w, "Host header port does not match the connection destination port", http.StatusForbidden)
			return
		}
		username, password, _ := req.BasicAuth()
		requests <- receivedRequest{
			host:     req.Host,
			path:     req.URL.Path,
			username: username,
			password: password,
			overTLS:  req.TLS != nil,
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)

	tlsConfig := &tls.Config{
		RootCAs:    server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs,
		ServerName: "example.com",
		MinVersion: tls.VersionTLS12,
	}
	httpClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&tls.Dialer{Config: tlsConfig}).DialContext(ctx, network, server.Listener.Addr().String())
			},
		},
		CheckRedirect: client.CheckRedirect,
	}
	dc, err := newWireguardlessDockerClientWithHTTPClient(ctx, "https://fly-builder-example.fly.dev", "myapp", httpClient)
	require.NoError(t, err)

	resolver := Resolver{
		dockerFactory: &dockerClientFactory{
			remote:   true,
			remoteFn: func(context.Context, *build) (*remoteClient, error) { return dc, nil },
			appName:  "myapp",
		},
		heartbeatFn: heartbeat,
		provisioner: &Provisioner{},
	}

	stop, err := resolver.StartHeartbeat(ctx)
	require.NoError(t, err)
	stop.Stop()
	require.Equal(t, receivedRequest{
		host:     "fly-builder-example.fly.dev",
		path:     "/flyio/v1/extendDeadline",
		username: "myapp",
		overTLS:  true,
	}, <-requests)
	require.Empty(t, requests)
}

func TestStartHeartbeatFirstRetry(t *testing.T) {
	ctx := context.Background()
	ctx = config.NewContext(ctx, &config.Config{
		Tokens: tokens.Parse("first"),
	})

	dc, err := client.New(client.WithHost("tcp://127.0.0.1:2375"))
	assert.NoError(t, err)

	numCalls := 0

	resolver := Resolver{
		dockerFactory: &dockerClientFactory{
			remote: true,
			remoteFn: func(ctx context.Context, build *build) (*remoteClient, error) {
				return &remoteClient{dc, &http.Client{}}, nil
			},
			apiClient: nil,
			appName:   "myapp",
		},
		apiClient: nil,
		heartbeatFn: func(ctx context.Context, client *http.Client, req *http.Request) error {
			if numCalls == 0 {
				_, password, _ := req.BasicAuth()
				assert.Equal(t, "first", password)
				config.Tokens(ctx).Replace(tokens.Parse("second"))
				numCalls += 1

				return errors.New("first error")
			}

			_, password, _ := req.BasicAuth()
			assert.Equal(t, "second", password)

			return nil
		},
		provisioner: &Provisioner{},
	}

	stop, err := resolver.StartHeartbeat(ctx)
	defer stop.Stop()
	assert.NoError(t, err)
}

func TestStartHeartbeatNoEndpoint(t *testing.T) {
	ctx := context.Background()
	ctx = config.NewContext(ctx, &config.Config{
		Tokens: &tokens.Tokens{},
	})

	dc, err := client.New(client.WithHost("tcp://127.0.0.1:2375"))
	assert.NoError(t, err)

	resolver := Resolver{
		dockerFactory: &dockerClientFactory{
			remote: true,
			remoteFn: func(ctx context.Context, build *build) (*remoteClient, error) {
				return &remoteClient{dc, &http.Client{}}, nil
			},
			apiClient: nil,
			appName:   "myapp",
		},
		apiClient: nil,
		heartbeatFn: func(ctx context.Context, client *http.Client, req *http.Request) error {
			return &httpError{
				StatusCode: http.StatusNotFound,
			}
		},
		provisioner: &Provisioner{},
	}

	_, err = resolver.StartHeartbeat(ctx)
	assert.NoError(t, err)
}

func TestStartHeartbeatWError(t *testing.T) {
	ctx := context.Background()
	ctx = config.NewContext(ctx, &config.Config{
		Tokens: &tokens.Tokens{},
	})

	dc, err := client.New()
	assert.NoError(t, err)

	resolver := Resolver{
		dockerFactory: &dockerClientFactory{
			remote: true,
			remoteFn: func(ctx context.Context, build *build) (*remoteClient, error) {
				return &remoteClient{dc, &http.Client{}}, nil
			},
			apiClient: nil,
			appName:   "myapp",
		},
		apiClient: nil,
		heartbeatFn: func(ctx context.Context, client *http.Client, req *http.Request) error {
			return &httpError{
				StatusCode: http.StatusBadRequest,
			}
		},
		provisioner: &Provisioner{},
	}

	_, err = resolver.StartHeartbeat(ctx)
	assert.Error(t, err)
}
