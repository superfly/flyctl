package imgsrc

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/docker/docker/client"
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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type namedImageBuilder struct {
	name string
	run  imageBuilderFunc
}

func (b *namedImageBuilder) Name() string { return b.name }

func (b *namedImageBuilder) Run(ctx context.Context, factory *dockerClientFactory, streams *iostreams.IOStreams, opts ImageOptions, build *build) (*DeploymentImage, string, error) {
	return b.run(ctx, factory, streams, opts, build)
}

func TestDepotTLSHandshakeEOFFallback(t *testing.T) {
	handshakeEOF := status.Error(codes.Unavailable, `connection error: desc = "transport: authentication handshake failed: EOF"`)
	for _, tc := range []struct {
		name     string
		enabled  bool
		stage    string
		depotErr error
		cancel   bool
		wantRuns int
		wantErr  bool
	}{
		{name: "automatic Depot selection falls back", enabled: true, stage: "tls_handshake", depotErr: handshakeEOF, wantRuns: 1},
		{name: "explicit Depot selection stays on Depot", stage: "tls_handshake", depotErr: handshakeEOF, wantErr: true},
		{name: "post-readiness TLS failure does not fall back", enabled: true, stage: "ready", depotErr: handshakeEOF, wantErr: true},
		{name: "canceled deploy does not fall back", enabled: true, stage: "tls_handshake", depotErr: handshakeEOF, cancel: true, wantErr: true},
		{name: "other Depot failure does not fall back", enabled: true, stage: "connecting", depotErr: status.Error(codes.Unavailable, "worker unavailable"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{})
			streams, _, _, stderr := iostreams.Test()
			var fallbackRuns int
			depot := &namedImageBuilder{name: "depot.dev", run: func(_ context.Context, _ *dockerClientFactory, _ *iostreams.IOStreams, _ ImageOptions, b *build) (*DeploymentImage, string, error) {
				b.BuilderMeta.DepotConnectionStage = tc.stage
				if tc.cancel {
					cancel()
				}
				err := tc.depotErr
				if isDepotTLSHandshakeEOF(err) {
					err = &depotTLSHandshakeEOFFallbackError{err: err}
				}

				return nil, "", err
			}}
			fallback := &namedImageBuilder{name: "dockerfile", run: func(context.Context, *dockerClientFactory, *iostreams.IOStreams, ImageOptions, *build) (*DeploymentImage, string, error) {
				fallbackRuns++
				return &DeploymentImage{ID: "sha256:image", Tag: "registry.fly.io/app:deploy"}, "", nil
			}}
			resolver := &Resolver{
				appName:       "app",
				depotFallback: tc.enabled,
				dockerFactory: &dockerClientFactory{mode: DockerDaemonTypeDepot | DockerDaemonTypeRemote, appName: "app"},
			}
			image, err := resolver.buildImageWithStrategies(ctx, streams, ImageOptions{AppName: "app"}, []imageBuilder{depot, fallback}, nil)
			if tc.wantErr {
				require.ErrorIs(t, err, tc.depotErr)
				require.Nil(t, image)
			} else {
				require.NoError(t, err)
				require.Equal(t, "sha256:image", image.ID)
				require.Contains(t, stderr.String(), "retrying with a Docker builder")
			}
			require.Equal(t, tc.wantRuns, fallbackRuns)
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
			resolver := NewResolver(DockerDaemonTypeRemote, nil, "my-app", ios, tc.wireguard, false, WithProvisioner(&Provisioner{}))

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
	assert.Equal(t, "haproxy:latest@"+image.Digest, image.String())

	image.Digest = ""
	assert.Equal(t, image.Tag, image.String())
}

func TestHeartbeat(t *testing.T) {
	dc, err := client.NewClientWithOpts(client.WithHost("tcp://127.0.0.1:2375"))
	assert.NoError(t, err)

	ctx := context.Background()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "", http.NoBody)
	assert.NoError(t, err)

	err = heartbeat(ctx, dc, req)
	assert.Error(t, err)
}

func TestStartHeartbeat(t *testing.T) {
	ctx := context.Background()
	ctx = config.NewContext(ctx, &config.Config{
		Tokens: &tokens.Tokens{},
	})

	dc, err := client.NewClientWithOpts(client.WithHost("tcp://127.0.0.1:2375"))
	assert.NoError(t, err)

	resolver := Resolver{
		dockerFactory: &dockerClientFactory{
			remote: true,
			buildFn: func(ctx context.Context, build *build) (*client.Client, error) {
				return dc, nil
			},
			apiClient: nil,
			appName:   "myapp",
		},
		apiClient: nil,
		heartbeatFn: func(ctx context.Context, client *client.Client, req *http.Request) error {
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
			remote:  true,
			buildFn: func(context.Context, *build) (*client.Client, error) { return dc, nil },
			appName: "myapp",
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
		Tokens: &tokens.Tokens{},
	})

	dc, err := client.NewClientWithOpts(client.WithHost("tcp://127.0.0.1:2375"))
	assert.NoError(t, err)

	numCalls := 0

	resolver := Resolver{
		dockerFactory: &dockerClientFactory{
			remote: true,
			buildFn: func(ctx context.Context, build *build) (*client.Client, error) {
				return dc, nil
			},
			apiClient: nil,
			appName:   "myapp",
		},
		apiClient: nil,
		heartbeatFn: func(ctx context.Context, client *client.Client, req *http.Request) error {
			if numCalls == 0 {
				numCalls += 1

				return errors.New("first error")
			}

			return nil
		},
		provisioner: &Provisioner{},
	}

	_, err = resolver.StartHeartbeat(ctx)
	assert.NoError(t, err)
}

func TestStartHeartbeatNoEndpoint(t *testing.T) {
	ctx := context.Background()
	ctx = config.NewContext(ctx, &config.Config{
		Tokens: &tokens.Tokens{},
	})

	dc, err := client.NewClientWithOpts(client.WithHost("tcp://127.0.0.1:2375"))
	assert.NoError(t, err)

	resolver := Resolver{
		dockerFactory: &dockerClientFactory{
			remote: true,
			buildFn: func(ctx context.Context, build *build) (*client.Client, error) {
				return dc, nil
			},
			apiClient: nil,
			appName:   "myapp",
		},
		apiClient: nil,
		heartbeatFn: func(ctx context.Context, client *client.Client, req *http.Request) error {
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

	dc, err := client.NewClientWithOpts()
	assert.NoError(t, err)

	resolver := Resolver{
		dockerFactory: &dockerClientFactory{
			remote: true,
			buildFn: func(ctx context.Context, build *build) (*client.Client, error) {
				return dc, nil
			},
			apiClient: nil,
			appName:   "myapp",
		},
		apiClient: nil,
		heartbeatFn: func(ctx context.Context, client *client.Client, req *http.Request) error {
			return &httpError{
				StatusCode: http.StatusBadRequest,
			}
		},
		provisioner: &Provisioner{},
	}

	_, err = resolver.StartHeartbeat(ctx)
	assert.Error(t, err)
}
