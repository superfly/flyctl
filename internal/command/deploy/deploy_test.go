package deploy

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Khan/genqlient/graphql"
	control "github.com/moby/buildkit/api/services/control"
	gatewaypb "github.com/moby/buildkit/frontend/gateway/pb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/build/imgsrc"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/inmem"
	"github.com/superfly/flyctl/internal/launchdarkly"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/requestauth/authtest"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/internal/task"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc"
)

//go:embed testdata
var testdata embed.FS

func TestDeployStoredReleaseFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("settings", []byte("unrelated"), 0o600))
	require.NoError(t, os.WriteFile("selected", []byte("ok"), 0o600))
	const release = `{"app":{"currentReleaseUnprocessed":{"configDefinition":{
		"files":[{"guest_path":"/config","local_path":"settings"}]
	}}}}`
	for _, override := range []bool{false, true} {
		cmd := New()
		args := []string{"--image", "example:latest"}
		if override {
			args = append(args, "--file-local", "/config=selected")
		}
		require.NoError(t, cmd.ParseFlags(args))
		ios, _, out, _ := iostreams.Test()
		ctx := appconfig.WithName(iostreams.NewContext(t.Context(), ios), "sample")
		ctx = flagctx.NewContext(ctx, cmd.Flags())
		ctx = state.WithWorkingDirectory(ctx, ".")
		ctx = flyutil.NewContextWithClient(ctx, &mock.Client{GenqClientFunc: func() graphql.Client {
			return mock.GraphQLClient(func(_ context.Context, req *graphql.Request, resp *graphql.Response) error {
				require.Equal(t, "FlyctlConfigCurrentRelease", req.OpName)

				return json.Unmarshal([]byte(release), resp.Data)
			})
		}})
		cfg, err := determineAppConfig(ctx)
		if !override {
			require.Error(t, err)
			require.Contains(t, out.String(), "stored release")

			continue
		}
		require.NoError(t, err, out.String())
		files, err := command.FilesFromCommand(ctx)
		require.NoError(t, err)
		cfg, err = determineAppConfigForMachines(appconfig.WithConfig(ctx, cfg), MachineDeploymentArgs{Files: files})
		require.NoError(t, err)
		md, err := stabMachineDeployment(cfg)
		require.NoError(t, err)
		input, err := md.launchInputForLaunch("app", nil)
		require.NoError(t, err)
		require.Equal(t, []*fly.File{{GuestPath: "/config", RawValue: new("b2s=")}}, input.Config.Files)
	}
}

func TestDeployMissingApp(t *testing.T) {
	ios, _, _, _ := iostreams.Test()
	ctx := appconfig.WithNameSource(iostreams.NewContext(t.Context(), ios), "old-app", "FLY_APP")
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
		GetAppFunc: func(_ context.Context, app string) (*flaps.App, error) {
			require.Equal(t, "old-app", app)
			return nil, flaps.ErrFlapsNotFound
		},
		ListFunc: func(_ context.Context, app, _ string) ([]*fly.Machine, error) {
			require.Equal(t, "old-app", app)
			return nil, flaps.ErrFlapsNotFound
		},
	})
	ctx = flyutil.NewContextWithClient(ctx, &mock.Client{GenqClientFunc: func() graphql.Client {
		return mock.GraphQLClient(func(context.Context, *graphql.Request, *graphql.Response) error {
			return errors.New("Could not find App")
		})
	}})

	// Without a local config, deploy falls back to listing Machines after the release lookup fails.
	_, remoteErr := determineAppConfig(ctx)
	localErr := DeployWithConfig(ctx, &appconfig.Config{AppName: "old-app"}, 0, false)
	for _, err := range []error{remoteErr, localErr} {
		require.ErrorIs(t, err, flaps.ErrFlapsNotFound)
		hint := flyerr.GetErrorSuggestion(err)
		require.Contains(t, hint, `Selected app "old-app" from FLY_APP`)
		require.Contains(t, hint, "fly apps list")
	}
}

type flycastDeployClient struct {
	*inmem.FlapsClient
	reads      int
	checkImage func(fly.LaunchMachineInput)
}

func (c *flycastDeployClient) Launch(ctx context.Context, app string, in fly.LaunchMachineInput) (*fly.Machine, error) {
	if c.checkImage != nil {
		c.checkImage(in)
	}
	return c.FlapsClient.Launch(ctx, app, in)
}

// The app has no Machines yet, but its organization can still create in ord.
func (c *flycastDeployClient) GetRegions(context.Context) (*flaps.RegionData, error) {
	return &flaps.RegionData{Regions: []fly.Region{{Code: "ord", Deprecated: true}}}, nil
}

func (c *flycastDeployClient) GetIPAssignments(context.Context, string) (*flaps.ListIPAssignmentsResponse, error) {
	c.reads++

	return &flaps.ListIPAssignmentsResponse{IPs: []flaps.IPAssignment{{IP: "fdaa:0:1::2"}}}, nil
}

// Ensure deploy succeeds and configuration and finalization own their operation spans.
func TestCommand_Execute(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	makeTerminalLoggerQuiet(t)

	const imageTag = "test-registry.fly.io/my-image:deployment-00000000000000000000000000"
	const imageDigest = "sha256:f107dbfaa732063b31ee94aa728c4f5648a672259fd62bfaa245f9b7a53b5479"

	// Set FLY_ACCESS_TOKEN to simulate CI/CD environment
	t.Setenv("FLY_ACCESS_TOKEN", "test-token")

	dir := t.TempDir()
	fsys, _ := fs.Sub(testdata, "testdata/basic")
	if err := copyFS(fsys, dir); err != nil {
		t.Fatal(err)
	}
	chdir(t, dir)

	var stdout, stderr bytes.Buffer
	cmd := New()
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--image", imageTag, "--smoke-checks=false", "--no-public-ips"})

	ctx := context.Background()
	ctx = iostreams.NewContext(ctx, &iostreams.IOStreams{Out: &stdout, ErrOut: &stderr})
	ctx = task.NewWithContext(ctx)
	ctx = logger.NewContext(ctx, logger.New(&stderr, logger.Info, true))

	// Set up config with LastLogin timestamp to satisfy session timeout check
	cfg := &config.Config{
		Tokens:    tokens.Parse("test-token"),
		LastLogin: time.Now(),
	}
	ctx = config.NewContext(ctx, cfg)

	server := inmem.NewServer()
	server.CreateApp(&fly.App{
		Name:         "test-basic",
		Organization: fly.Organization{Slug: "my-org"},
	})
	if err := server.CreateImage(context.Background(), "test-basic", imageTag, &fly.Image{
		ID:             "IMAGE1",
		Ref:            imageTag,
		Digest:         imageDigest,
		CompressedSize: "1000",
	}); err != nil {
		t.Fatal(err)
	}

	ctx = flyutil.NewContextWithClient(ctx, server.Client())
	var checked atomic.Bool
	client := &flycastDeployClient{FlapsClient: server.FlapsClient("test-basic"), checkImage: func(in fly.LaunchMachineInput) {
		checked.Store(true)
		assert.Equal(t, imageTag, in.Config.Image)
		assert.Nil(t, in.ImagePins, "a cached tag lookup cannot select the deploy image")
	}}
	ctx = flapsutil.NewContextWithClient(ctx, client)
	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{})

	provider, err := tracing.InitTraceProvider(ctx, "test-basic")
	require.NoError(t, err)
	provider.RegisterSpanProcessor(recorder)
	t.Cleanup(func() { provider.UnregisterSpanProcessor(recorder) })

	if err := cmd.ExecuteContext(ctx); err != nil {
		t.Fatal(err)
	}
	require.True(t, checked.Load(), "must check the actual launch request")
	machines, err := server.FlapsClient("test-basic").ListActive(ctx, "test-basic")
	require.NoError(t, err)
	require.NotEmpty(t, machines)
	for _, machine := range machines {
		assert.Equal(t, "ord", machine.Region)
		assert.Equal(t, imageTag, machine.Config.Image)
	}
	assert.Contains(t, stderr.String(), "ord is deprecated")
	assert.Equal(t, 1, client.reads)
	assert.Contains(t, stdout.String(), "Flycast hostname: test-basic.flycast")
	assert.NotContains(t, stdout.String(), "does not have a public or private IP address")
	const warning = " may be a potentially sensitive environment variable"
	assert.Contains(t, stderr.String(), "SECRET_KEY"+warning)
	output := stdout.String() + stderr.String()
	assert.Equal(t, 1, strings.Count(output, warning))
	assert.NotContains(t, output, "file:/data/sqlite.db")
	assert.NotContains(t, output, "test-secret-canary")

	spans := map[string][]sdktrace.ReadOnlySpan{}
	for _, span := range recorder.Ended() {
		spans[span.Name()] = append(spans[span.Name()], span)
	}
	require.Len(t, spans["deployment_configuration"], 1)
	require.Len(t, spans["get_app_config"], 1)
	assert.Equal(t, spans["deployment_configuration"][0].SpanContext().SpanID(), spans["get_app_config"][0].Parent().SpanID())
	require.Len(t, spans["finalize_deployment"], 1)
	require.Len(t, spans["update_release_in_backend"], 2)
	assert.Equal(t, spans["finalize_deployment"][0].SpanContext().SpanID(), spans["update_release_in_backend"][1].Parent().SpanID())
}

func TestPrintDeploySuccess(t *testing.T) {
	public := flaps.IPAssignment{IP: "192.0.2.1", Shared: true}
	private := flaps.IPAssignment{IP: "fdaa:0:1::2"}
	egress := flaps.IPAssignment{IP: "2001:db8::1", Egress: true}
	const visit = "Visit your newly deployed app at https://demo.fly.dev/"
	const flycast = "Flycast hostname: demo.flycast"
	const noIngress = "Your app is deployed with no public or Flycast IP address."

	for _, tc := range []struct {
		name        string
		assignments *flaps.ListIPAssignmentsResponse
		want        string
	}{
		{"public", &flaps.ListIPAssignmentsResponse{IPs: []flaps.IPAssignment{public}}, visit},
		{"private", &flaps.ListIPAssignmentsResponse{IPs: []flaps.IPAssignment{private, egress}}, flycast},
		{"both", &flaps.ListIPAssignmentsResponse{IPs: []flaps.IPAssignment{private, public}}, visit + " " + flycast},
		{"none", &flaps.ListIPAssignmentsResponse{}, noIngress},
		{"egress only", &flaps.ListIPAssignmentsResponse{IPs: []flaps.IPAssignment{egress}}, noIngress},
		{"unknown", nil, "Your app is deployed."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ios, _, out, _ := iostreams.Test()
			cfg := &appconfig.Config{AppName: "demo", HTTPService: &appconfig.HTTPService{InternalPort: 8080}}
			printDeploySuccess(iostreams.NewContext(t.Context(), ios), cfg, tc.assignments)
			assert.Equal(t, tc.want, strings.Join(strings.Fields(out.String()), " "))
		})
	}
}

func TestTriggeredDeployImageFallback(t *testing.T) {
	t.Setenv("DEPLOY_TRIGGER", "github")
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("API-Version", "1.41")
		case strings.HasSuffix(r.URL.Path, "/info"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("{}"))
		default:
			t.Errorf("unexpected Docker request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer daemon.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+daemon.Listener.Addr().String())
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	server := inmem.NewServer()
	server.CreateApp(&fly.App{Name: "app", Organization: fly.Organization{Slug: "org"}})

	for _, tc := range []struct {
		mode      string
		ref       string
		wantCalls int
		wantErr   bool
	}{
		{mode: "--remote-only", ref: "--yes", wantErr: true},
		{mode: "--remote-only", ref: "busybox:RC1", wantCalls: 1},
		{mode: "--local-only", ref: "--yes", wantErr: true},
		// The local parser rejects IPv6 registries even though they are valid remotely.
		{mode: "--local-only", ref: "[::1]:5000/team/app:RC1"},
	} {
		t.Run(tc.mode+"/"+tc.ref, func(t *testing.T) {
			cmd := New()
			require.NoError(t, cmd.ParseFlags([]string{"--build-only", tc.mode, "--image=" + tc.ref}))
			streams, _, _, _ := iostreams.Test()
			ctx := iostreams.NewContext(t.Context(), streams)
			ctx = flagctx.NewContext(ctx, cmd.Flags())
			ctx = state.WithWorkingDirectory(ctx, t.TempDir())
			ctx = launchdarkly.NewContextWithClient(ctx, &launchdarkly.Client{})
			ctx = appconfig.WithName(ctx, "app")
			ctx = flapsutil.NewContextWithClient(ctx, server.FlapsClient("app"))
			calls := 0
			ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
				ResolveImageForAppFunc: func(context.Context, string, string) (*fly.Image, error) {
					calls++
					return nil, errors.New("registry unavailable")
				},
			})
			var report uiex.FinishBuildRequest
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
				FinishBuildFunc: func(_ context.Context, in uiex.FinishBuildRequest) (*uiex.BuildResponse, error) {
					report = in
					return &uiex.BuildResponse{}, nil
				},
			})

			err := DeployWithConfig(ctx, &appconfig.Config{AppName: "app"}, 0, false)
			if tc.wantErr {
				assert.ErrorIs(t, err, imgsrc.ErrInvalidImageReference)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tc.wantCalls, calls)
			assert.Equal(t, "failed", report.Status)
			assert.GreaterOrEqual(t, report.Timings.BuildMs, int64(0))
			if tc.mode == "--local-only" {
				require.Len(t, report.StrategiesAttempted, 1)
				assert.Equal(t, "Local Image Reference", report.StrategiesAttempted[0].Strategy)
				assert.Contains(t, report.Logs, tc.ref)
			}
		})
	}
}

// Hold both acquisition RPCs until flyctl exhausts its real provisioning budgets
// on the synthetic clock. An empty protobuf acknowledges health and finish calls.
type stalledDepotTransport struct{}

func (stalledDepotTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	switch filepath.Base(req.URL.Path) {
	case "settings":
		return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header), Body: http.NoBody}, nil
	case "GetBuildKitConnection":
		<-req.Context().Done()
		return nil, req.Context().Err()
	case "ReportBuildHealth", "FinishBuild":
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/proto"}}, Body: http.NoBody}, nil
	default:
		return nil, errors.New("unexpected Depot request: " + req.URL.Path)
	}
}

func TestDeployWithConfig_DepotFallbackSelection(t *testing.T) {
	wireguardErr := errors.New("builder connection failed")
	runErr := fmt.Errorf("RUN echo Could not find App: %w", &gatewaypb.ExitError{ExitCode: 1})
	for _, tc := range []struct {
		name           string
		depotFlag      string
		firstDockerErr error
		missingApp     bool
		wantStrategies [][]string
	}{
		{name: "automatic Depot includes Docker fallback", depotFlag: "auto", firstDockerErr: errors.New("Could not find App"), wantStrategies: [][]string{{"depot.dev", "Dockerfile"}, {"Dockerfile"}}},
		{name: "Docker transport retry preserves both errors", depotFlag: "auto", firstDockerErr: wireguardErr, wantStrategies: [][]string{{"depot.dev", "Dockerfile"}, {"Dockerfile"}}},
		{name: "customer build failure mentioning missing app", depotFlag: "auto", firstDockerErr: runErr, wantStrategies: [][]string{{"depot.dev", "Dockerfile"}}},
		{name: "explicit Depot retries missing app without repeating the hint", depotFlag: "true", missingApp: true, wantStrategies: [][]string{{"depot.dev"}, {"depot.dev"}}},
		{name: "explicit Depot stays strict", depotFlag: "true", wantStrategies: [][]string{{"depot.dev"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				makeTerminalLoggerQuiet(t)
				previous := http.DefaultTransport
				http.DefaultTransport = stalledDepotTransport{}
				t.Cleanup(func() { http.DefaultTransport = previous })
				t.Setenv("DEPOT_API_URL", "http://depot.test.invalid")

				dir := t.TempDir()
				fsys, _ := fs.Sub(testdata, "testdata/basic")
				require.NoError(t, copyFS(fsys, dir))
				appConfig, err := appconfig.LoadConfig(filepath.Join(dir, "fly.toml"))
				require.NoError(t, err)

				cmd := New()
				require.NoError(t, cmd.ParseFlags([]string{"--depot=" + tc.depotFlag, "--builder-pool=false", "--remote-only", "--wg=true"}))

				streams, _, stdout, stderr := iostreams.Test()
				ctx := iostreams.NewContext(t.Context(), streams)
				ctx = config.NewContext(ctx, &config.Config{Tokens: tokens.Parse("test-token")})
				ctx = launchdarkly.NewContextWithClient(ctx, &launchdarkly.Client{})
				ctx = flagctx.NewContext(ctx, cmd.Flags())
				ctx = appconfig.WithName(ctx, "test-basic")
				ctx = state.WithWorkingDirectory(ctx, dir)

				server := inmem.NewServer()
				server.CreateApp(&fly.App{Name: "test-basic", Organization: fly.Organization{Slug: "my-org"}})
				ctx = flyutil.NewContextWithClient(ctx, server.Client())
				var dockerAttempts int
				ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{GetAppFunc: func(context.Context, string) (*flaps.App, error) {
					return &flaps.App{Name: "test-basic", Organization: flaps.AppOrganizationInfo{Slug: "my-org", InternalNumericID: 7}}, nil
				}, ListAppsFunc: func(context.Context, flaps.ListAppsRequest) ([]flaps.App, error) {
					dockerAttempts++
					if dockerAttempts == 1 {
						return nil, tc.firstDockerErr
					}
					return []flaps.App{{Name: "shared-builder"}}, nil
				}, GetVolumesFunc: func(context.Context, string) ([]fly.Volume, error) { return []fly.Volume{{ID: "vol"}}, nil },
					ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
						return []*fly.Machine{{State: "started"}}, nil
					},
					DeleteAppFunc: func(context.Context, string) error { t.Fatal("Docker fallback deleted the shared builder"); return nil },
				})
				checkOrg := authtest.Organization(t, 7)
				depotAttempts, wantAttempts := 0, 2
				if tc.missingApp {
					wantAttempts = 4
				}
				var strategies [][]string
				ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
					CreateBuildFunc: func(ctx context.Context, in uiex.CreateBuildRequest) (*uiex.BuildResponse, error) {
						checkOrg(ctx)
						strategies = append(strategies, in.StrategiesAvailable)
						return &uiex.BuildResponse{}, nil
					},
					EnsureDepotBuilderFunc: func(context.Context, uiex.EnsureDepotBuilderRequest) (*uiex.EnsureDepotBuilderResponse, error) {
						depotAttempts++
						require.LessOrEqual(t, depotAttempts, wantAttempts)
						if tc.missingApp && depotAttempts <= 2 {
							time.Sleep(31 * time.Second)
							return nil, errors.New("Could not find App")
						}

						return &uiex.EnsureDepotBuilderResponse{BuildId: new("test-build"), BuildToken: new("test-token")}, nil
					},
				})

				err = DeployWithConfig(ctx, appConfig, 0, false)

				if tc.firstDockerErr == runErr {
					require.ErrorIs(t, err, runErr)
					assert.Equal(t, 1, dockerAttempts)
				} else if tc.depotFlag == "auto" {
					require.ErrorContains(t, err, "shared Docker builder shared-builder: builder does not support HTTPS")
					if tc.firstDockerErr == wireguardErr {
						require.ErrorIs(t, err, wireguardErr)
					}
					assert.Equal(t, 2, dockerAttempts)
				} else {
					require.ErrorIs(t, err, context.DeadlineExceeded)
					assert.Zero(t, dockerAttempts)
				}
				assert.Contains(t, stderr.String(), "Waiting for a Depot worker...")
				assert.Equal(t, 1, strings.Count(stderr.String(), "--depot=false"))
				assert.Equal(t, 1, strings.Count(stderr.String(), "--image"))
				assert.NotContains(t, stdout.String(), "Depot")
				assert.Equal(t, wantAttempts, depotAttempts)
				if tc.missingApp {
					assert.Contains(t, stderr.String(), "Requesting a Depot build... (30s elapsed)")
				} else {
					assert.Contains(t, stderr.String(), "Waiting for a Depot worker... (30s elapsed)")
				}
				assert.Equal(t, tc.wantStrategies, strategies)
			})
		})
	}
}

func TestDeployWaitsForSharedBuilder(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprintf("missing on first lookup=%t", missing), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				makeTerminalLoggerQuiet(t)
				dir := t.TempDir()
				fsys, _ := fs.Sub(testdata, "testdata/basic")
				require.NoError(t, copyFS(fsys, dir))
				cfg, err := appconfig.LoadConfig(filepath.Join(dir, "fly.toml"))
				require.NoError(t, err)
				cmd := New()
				require.NoError(t, cmd.ParseFlags([]string{"--depot=false", "--remote-only", "--wg=true", "--builder-pool=false"}))
				streams, _, _, _ := iostreams.Test()
				ctx := iostreams.NewContext(t.Context(), streams)
				ctx = config.NewContext(ctx, &config.Config{Tokens: tokens.Parse("test-token")})
				ctx = launchdarkly.NewContextWithClient(ctx, &launchdarkly.Client{})
				ctx = flagctx.NewContext(ctx, cmd.Flags())
				ctx = appconfig.WithName(ctx, cfg.AppName)
				ctx = state.WithWorkingDirectory(ctx, dir)
				ctx = flyutil.NewContextWithClient(ctx, inmem.NewServer().Client())
				ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{})
				app := &flaps.App{Name: cfg.AppName, Organization: flaps.AppOrganizationInfo{Slug: "org"}}
				lookups := 0
				ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
					GetAppFunc: func(context.Context, string) (*flaps.App, error) { return app, nil },
					ListAppsFunc: func(context.Context, flaps.ListAppsRequest) ([]flaps.App, error) {
						lookups++
						if missing && lookups == 1 {
							return nil, errors.New("Could not find App")
						}
						return []flaps.App{{Name: "shared-builder"}}, nil
					},
					GetVolumesFunc: func(context.Context, string) ([]fly.Volume, error) { return nil, nil },
					DeleteAppFunc:  func(context.Context, string) error { t.Fatal("deleted a provisioning builder"); return nil },
				})

				start := time.Now()
				_, err = prepareDeploymentImage(ctx, app, cfg)
				require.ErrorContains(t, err, "shared-builder")
				require.Contains(t, flyerr.GetErrorSuggestion(err), "--recreate-builder")
				require.Equal(t, time.Minute, time.Since(start), "switching to HTTPS should not repeat the wait")
			})
		})
	}
}

func TestDeployWithConfig_CanceledWireguardBuildDoesNotRetry(t *testing.T) {
	makeTerminalLoggerQuiet(t)

	dir := t.TempDir()
	fsys, _ := fs.Sub(testdata, "testdata/basic")
	require.NoError(t, copyFS(fsys, dir))
	appConfig, err := appconfig.LoadConfig(filepath.Join(dir, "fly.toml"))
	require.NoError(t, err)

	// Cancel after the resolver selects the WireGuard builder.
	cmd := New()
	require.NoError(t, cmd.ParseFlags([]string{"--depot=false", "--remote-only", "--wg=true", "--builder-pool=false"}))

	var buf bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = iostreams.NewContext(ctx, &iostreams.IOStreams{Out: &buf, ErrOut: &buf})
	ctx = config.NewContext(ctx, &config.Config{Tokens: tokens.Parse("test-token")})
	ctx = flagctx.NewContext(ctx, cmd.Flags())
	ctx = appconfig.WithName(ctx, "test-basic")
	ctx = state.WithWorkingDirectory(ctx, dir)

	server := inmem.NewServer()
	server.CreateApp(&fly.App{
		Name:         "test-basic",
		Organization: fly.Organization{Slug: "my-org"},
	})

	orgLookups := 0
	ctx = flyutil.NewContextWithClient(ctx, server.Client())
	ctx = flapsutil.NewContextWithClient(ctx, server.FlapsClient("test-basic"))
	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
		GetOrganizationFunc: func(context.Context, string) (*uiex.Organization, error) {
			orgLookups++
			if orgLookups == 1 {
				return &uiex.Organization{Slug: "my-org"}, nil
			}
			cancel()

			return nil, errors.New("Canceled: context canceled")
		},
	})

	err = DeployWithConfig(ctx, appConfig, 0, false)

	require.ErrorIs(t, err, context.Canceled) // cli.Run maps this to silent exit 127.
	assert.Equal(t, 2, orgLookups)
	assert.Equal(t, 1, strings.Count(buf.String(), "Building image"))
}

type testBuildkitControl struct {
	control.UnimplementedControlServer
	infoErr error
}

func (s testBuildkitControl) Info(context.Context, *control.InfoRequest) (*control.InfoResponse, error) {
	return &control.InfoResponse{}, s.infoErr
}

func (testBuildkitControl) Solve(context.Context, *control.SolveRequest) (*control.SolveResponse, error) {
	return nil, errors.New("reached direct BuildKit solve")
}

func (testBuildkitControl) Status(*control.StatusRequest, control.Control_StatusServer) error {
	return nil
}

func (testBuildkitControl) Session(stream control.Control_SessionServer) error {
	<-stream.Context().Done()
	return stream.Context().Err()
}

// Ensure private BuildKit uses WireGuard even on builder recovery, and direct endpoints honor --wg=false.
func TestDeployBuildkitWireguard(t *testing.T) {
	makeTerminalLoggerQuiet(t)
	t.Setenv("BUILDKIT_ADDR", "")
	for _, tc := range []struct {
		name       string
		flags      []string
		wantLookup bool
		missingApp bool
		direct     bool
		infoErr    error
		imageEnv   string
		wantAdvice string
	}{
		{name: "disabled", flags: []string{"--buildkit", "--wg=false"}, wantAdvice: "omit --buildkit to use the HTTPS remote builder with --wg=false"},
		{name: "direct endpoint with recreate", flags: []string{"--wg=false", "--buildkit-addr=tcp://localhost:1234", "--recreate-builder"}, wantAdvice: "omit --recreate-builder to connect directly to the configured BuildKit endpoint"},
		{name: "image environment without buildkit flag", flags: []string{"--wg=false"}, imageEnv: "custom/buildkit", wantAdvice: "omit --buildkit and --buildkit-image and unset BUILDKIT_IMAGE to use the HTTPS remote builder with --wg=false"},
		{name: "image flag", flags: []string{"--wg=false", "--buildkit-image=custom/buildkit"}, wantAdvice: "omit --buildkit and --buildkit-image and unset BUILDKIT_IMAGE to use the HTTPS remote builder with --wg=false"},
		{name: "enabled by default", flags: []string{"--buildkit"}, wantLookup: true},
		{name: "missing builder retry", flags: []string{"--buildkit"}, wantLookup: true, missingApp: true},
		{name: "missing custom builder retry", imageEnv: "custom/buildkit", wantLookup: true, missingApp: true},
		{name: "direct connection", flags: []string{"--buildkit", "--wg=false"}, direct: true},
		{name: "failed direct connection", flags: []string{"--buildkit", "--wg=false"}, direct: true, infoErr: errors.New("direct endpoint unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BUILDKIT_IMAGE", tc.imageEnv)
			if tc.direct {
				lis, err := net.Listen("tcp", "127.0.0.1:0")
				require.NoError(t, err)
				srv := grpc.NewServer()
				control.RegisterControlServer(srv, testBuildkitControl{infoErr: tc.infoErr})
				go srv.Serve(lis)
				t.Cleanup(srv.Stop)
				t.Setenv("BUILDKIT_ADDR", "tcp://"+lis.Addr().String())
			}
			dir := t.TempDir()
			fsys, err := fs.Sub(testdata, "testdata/basic")
			require.NoError(t, err)
			require.NoError(t, copyFS(fsys, dir))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\n"), 0600))
			appConfig, err := appconfig.LoadConfig(filepath.Join(dir, "fly.toml"))
			require.NoError(t, err)
			cmd := New()
			require.NoError(t, cmd.ParseFlags(append([]string{"--depot=false", "--remote-only"}, tc.flags...)))
			var buf bytes.Buffer
			ctx := iostreams.NewContext(t.Context(), &iostreams.IOStreams{Out: &buf, ErrOut: &buf})
			ctx = config.NewContext(ctx, &config.Config{Tokens: tokens.Parse("test-token")})
			ctx = flagctx.NewContext(ctx, cmd.Flags())
			ctx = appconfig.WithName(ctx, "test-basic")
			ctx = state.WithWorkingDirectory(ctx, dir)
			server := inmem.NewServer()
			server.CreateApp(&fly.App{Name: "test-basic", Organization: fly.Organization{Slug: "my-org"}})
			ctx = flyutil.NewContextWithClient(ctx, server.Client())
			lookups := 0
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
				GetAppFunc: func(context.Context, string) (*flaps.App, error) {
					return &flaps.App{Name: "test-basic", Organization: flaps.AppOrganizationInfo{Slug: "my-org", InternalNumericID: 7}}, nil
				},
				ListAppsFunc: func(_ context.Context, req flaps.ListAppsRequest) ([]flaps.App, error) {
					require.True(t, tc.wantLookup, "unexpected private builder lookup")
					require.Equal(t, "remote-docker-builder", req.AppRole)
					lookups++
					if tc.missingApp && lookups == 1 {
						return nil, errors.New("Could not find App")
					}

					return []flaps.App{{Name: "fly-builder-test", Organization: flaps.AppOrganizationInfo{Slug: "builder-org"}}}, nil
				},
			})
			sentinel := errors.New("stopped at WireGuard agent organization lookup")
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
				GetOrganizationFunc: func(_ context.Context, slug string) (*uiex.Organization, error) {
					if slug == "builder-org" {
						return nil, sentinel
					}
					return &uiex.Organization{Slug: slug}, nil
				},
				CreateBuildFunc: func(context.Context, uiex.CreateBuildRequest) (*uiex.BuildResponse, error) {
					return &uiex.BuildResponse{}, nil
				},
			})
			err = DeployWithConfig(ctx, appConfig, 0, false)
			switch {
			case tc.infoErr != nil:
				require.ErrorContains(t, err, tc.infoErr.Error())
			case tc.direct:
				require.ErrorContains(t, err, "reached direct BuildKit solve")
			case tc.wantLookup:
				require.ErrorContains(t, err, "failed wireguard connection: "+sentinel.Error())
			default:
				require.NotEmpty(t, tc.wantAdvice)
				require.ErrorContains(t, err, tc.wantAdvice)
			}
		})
	}
}

// copyFS writes the contents of a file system to a destination path on disk.
func copyFS(fsys fs.FS, dst string) error {
	return fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		target := filepath.Join(dst, filepath.FromSlash(path))
		if err != nil {
			return err
		}

		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}

		b, err := fs.ReadFile(fsys, path)
		if err != nil {
			return err
		}

		return os.WriteFile(target, b, 0o666)
	})
}

func chdir(tb testing.TB, dir string) {
	tb.Helper()

	prev, err := os.Getwd()
	if err != nil {
		tb.Fatalf("cannot read working directory: %s", err)
	}
	if err := os.Chdir(dir); err != nil {
		tb.Fatal(err)
	}

	tb.Cleanup(func() {
		tb.Helper()
		if err := os.Chdir(prev); err != nil {
			tb.Fatalf("cannot revert working directory: %s", err)
		}
	})
}

func TestDeploySizeAndRegionFlagsThroughManifest(t *testing.T) {
	makeTerminalLoggerQuiet(t)
	for _, tc := range []struct {
		name         string
		flags        []string
		cpus, memory int
	}{
		{"explicit", []string{
			"--vm-cpus", "4", "--vm-memory", "1024",
			"--primary-region", " IAD ", "--regions", " IAD, OrD ", "--exclude-regions", " SJc ",
		}, 4, 1024},
		{"omitted", nil, 8, 2048},
		{"empty regions", []string{"--primary-region=", "--regions=", "--exclude-regions="}, 8, 2048},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const appName = "test-basic"
			const image = "registry.fly.io/test-basic:v1"
			server := inmem.NewServer()
			server.CreateApp(&fly.App{Name: appName, Organization: fly.Organization{Slug: "my-org"}})
			client := server.FlapsClient(appName)
			ios, _, _, _ := iostreams.Test()
			ctx := iostreams.NewContext(context.Background(), ios)
			ctx = task.NewWithContext(ctx)
			ctx = config.NewContext(ctx, &config.Config{Tokens: tokens.Parse("test-token")})
			ctx = flyutil.NewContextWithClient(ctx, server.Client())
			ctx = flapsutil.NewContextWithClient(ctx, client)
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{})
			app, err := client.GetApp(ctx, appName)
			require.NoError(t, err)
			cfg := &appconfig.Config{
				AppName:       appName,
				PrimaryRegion: "iad",
				Compute: []*appconfig.Compute{{MachineGuest: &fly.MachineGuest{
					CPUKind: "shared", CPUs: 8, MemoryMB: 2048,
				}}},
			}
			path := filepath.Join(t.TempDir(), "deploy.json")
			cmd := New()
			args := []string{"--export-manifest", path, "--deploy-retries", "0", "--ha=false", "--no-public-ips", "--detach"}
			require.NoError(t, cmd.ParseFlags(append(args, tc.flags...)))
			exportCtx := flagctx.NewContext(ctx, cmd.Flags())
			require.NoError(t, deployToMachines(exportCtx, cfg, app, &imgsrc.DeploymentImage{Tag: image}))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(data, &fields))
			if tc.name == "empty regions" {
				require.NotContains(t, fields, "primary_region_flag")
			} else {
				require.JSONEq(t, `"iad"`, string(fields["primary_region_flag"]))
			}
			if tc.name != "explicit" {
				require.NotContains(t, fields, "override_cpus")
				require.NotContains(t, fields, "override_memory_mb")
			} else {
				require.JSONEq(t, "4", string(fields["override_cpus"]))
				require.JSONEq(t, "1024", string(fields["override_memory_mb"]))
				require.JSONEq(t, `{"iad":true,"ord":true}`, string(fields["only_regions"]))
				require.JSONEq(t, `{"sjc":true}`, string(fields["exclude_regions"]))
			}
			manifest, err := manifestFromFile(path)
			require.NoError(t, err)
			require.NoError(t, deployFromManifest(flagctx.NewContext(ctx, New().Flags()), manifest))
			machines, err := client.ListActive(ctx, appName)
			require.NoError(t, err)
			require.Len(t, machines, 1)
			require.Equal(t, tc.cpus, machines[0].Config.Guest.CPUs)
			require.Equal(t, tc.memory, machines[0].Config.Guest.MemoryMB)
		})
	}
}

func TestDeployImageInStoredConfig(t *testing.T) {
	makeTerminalLoggerQuiet(t)
	const (
		oldImage = "docker.io/example/web:1"
		newImage = "docker.io/example/web:2@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		resolved = "docker-hub-mirror.fly.io/example/web:2"
		pushed   = "custom.example/sample:deployment-1"
	)
	compose := &appconfig.BuildCompose{File: "compose.yml"}
	for _, tc := range []struct {
		name        string
		build       *appconfig.Build
		flags       []string
		image, want string
	}{
		{"image", &appconfig.Build{Image: oldImage}, []string{"--image", newImage}, resolved, newImage},
		{"compose", &appconfig.Build{Image: oldImage, Compose: compose}, []string{"--image", newImage}, resolved, newImage},
		{"local Docker image", &appconfig.Build{Image: oldImage}, []string{"--image", "web:dev"}, pushed, pushed},
		{"same local Docker image", &appconfig.Build{Image: "web:dev"}, []string{"--image", "web:dev"}, pushed, "web:dev"},
		{"no flag", &appconfig.Build{Image: oldImage}, nil, resolved, oldImage},
		{"no build", nil, []string{"--image", newImage}, resolved, ""},
		{"dockerfile", &appconfig.Build{Dockerfile: "Dockerfile"}, []string{"--image", newImage}, resolved, ""},
		{"process group", &appconfig.Build{Image: oldImage}, []string{"--image", newImage, "--process-groups", "app"}, resolved, oldImage},
		{"region", &appconfig.Build{Image: oldImage}, []string{"--image", newImage, "--regions", "iad"}, resolved, oldImage},
		{"other regions", &appconfig.Build{Image: oldImage}, []string{"--image", newImage, "--exclude-regions", "iad"}, resolved, oldImage},
		{"machine", &appconfig.Build{Image: oldImage}, []string{"--image", newImage, "--only-machines", "m1"}, resolved, oldImage},
		{"other machines", &appconfig.Build{Image: oldImage}, []string{"--image", newImage, "--exclude-machines", "m1"}, resolved, oldImage},
	} {
		for _, manifest := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/manifest=%t", tc.name, manifest), func(t *testing.T) {
				t.Chdir(t.TempDir())
				require.NoError(t, os.WriteFile("compose.yml", []byte("services:\n  app: {image: '"+oldImage+"'}\n"), 0o600))
				server := inmem.NewServer()
				server.CreateApp(&fly.App{Name: "sample", Organization: fly.Organization{Slug: "my-org"}})
				client := server.FlapsClient("sample")
				ios, _, _, _ := iostreams.Test()
				ctx := iostreams.NewContext(t.Context(), ios)
				ctx = config.NewContext(ctx, &config.Config{Tokens: tokens.Parse("test-token"), RegistryHost: "registry.fly.io"})
				ctx = flapsutil.NewContextWithClient(ctx, client)
				errStop := errors.New("release recorded")
				var release uiex.CreateReleaseRequest
				ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
					CreateReleaseFunc: func(_ context.Context, req uiex.CreateReleaseRequest) (*uiex.Release, error) {
						release = req

						return nil, errStop
					},
				})
				ctx = flyutil.NewContextWithClient(ctx, &mock.Client{GenqClientFunc: func() graphql.Client {
					return mock.GraphQLClient(func(_ context.Context, _ *graphql.Request, resp *graphql.Response) error {
						definition, err := json.Marshal(release.Definition)
						require.NoError(t, err)

						return json.Unmarshal(fmt.Appendf(nil, `{"app":{"currentReleaseUnprocessed":{"configDefinition":%s}}}`, definition), resp.Data)
					})
				}})
				app, err := client.GetApp(ctx, "sample")
				require.NoError(t, err)
				cfg := &appconfig.Config{AppName: "sample", Build: tc.build}
				before, err := json.Marshal(cfg)
				require.NoError(t, err)

				flags := append([]string{"--deploy-retries", "0", "--no-public-ips"}, tc.flags...)
				if manifest {
					flags = append(flags, "--export-manifest", "deploy.json")
				}
				cmd := New()
				require.NoError(t, cmd.ParseFlags(flags))
				img := &imgsrc.DeploymentImage{Tag: tc.image, PushedLocalImage: tc.image == pushed}
				err = deployToMachines(flagctx.NewContext(ctx, cmd.Flags()), cfg, app, img)
				if manifest {
					require.NoError(t, err)
					saved, manifestErr := manifestFromFile("deploy.json")
					require.NoError(t, manifestErr)
					err = deployFromManifest(flagctx.NewContext(ctx, New().Flags()), saved)
				}
				require.ErrorIs(t, err, errStop)
				require.Equal(t, tc.image, release.Image)
				after, err := json.Marshal(cfg)
				require.NoError(t, err)
				require.JSONEq(t, string(before), string(after))

				stored, err := appconfig.FromRemoteApp(ctx, "sample")
				require.NoError(t, err)
				want := tc.build
				if want != nil {
					build := *want
					build.Image = tc.want
					want = &build
				}
				require.Equal(t, want, stored.Build)
			})
		}
	}
}

func TestDeployTaggedDigest(t *testing.T) {
	const tag = "docker.io/gitea/gitea:28.5.0"
	pin := "sha256:" + strings.Repeat("a", 64)
	config := "sha256:" + strings.Repeat("c", 64)
	child := "sha256:" + strings.Repeat("b", 64)
	for _, tc := range []struct {
		name, input, resolved, digest, tagConfig string
		different                                bool
	}{
		{"cached pin after tag edit", tag + "@" + pin, tag, pin, "sha256:" + strings.Repeat("d", 64), true},
		{"same image", tag + "@" + pin, tag, pin, config, false},
		{"index and platform manifest", tag + "@" + pin, tag, child, config, false},
		{"lookup unavailable", tag + "@" + pin, tag, child, "", false},
		{"malformed result", tag + "@" + pin, tag, child, "unknown", false},
		{"tag only", tag, tag, child, "", false},
		{"digest only", "localhost:5000/app@" + pin, "localhost:5000/app@" + pin, pin, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := New()
			require.NoError(t, cmd.ParseFlags([]string{"--remote-only"}))
			streams, _, _, stderr := iostreams.Test()
			ctx := flagctx.NewContext(iostreams.NewContext(t.Context(), streams), cmd.Flags())
			ctx = state.WithWorkingDirectory(ctx, t.TempDir())
			ctx = launchdarkly.NewContextWithClient(ctx, &launchdarkly.Client{})
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{})
			compared := false
			ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
				GenqClientFunc: func() graphql.Client {
					return mock.GraphQLClient(func(ctx context.Context, req *graphql.Request, resp *graphql.Response) error {
						compared = true
						_, bounded := ctx.Deadline()
						require.True(t, bounded)
						vars, err := json.Marshal(req.Variables)
						require.NoError(t, err)
						require.JSONEq(t, `{"appName":"app","tag":"docker.io/gitea/gitea:28.5.0","pin":"docker.io/gitea/gitea@`+pin+`"}`, string(vars))
						if tc.tagConfig == "" {
							return errors.New("unavailable")
						}

						return json.Unmarshal(fmt.Appendf(nil, `{"app":{"tag":{"configDigest":%q},"pin":{"configDigest":%q}}}`, tc.tagConfig, config), resp.Data)
					})
				},
				ResolveImageForAppFunc: func(_ context.Context, _, ref string) (*fly.Image, error) {
					require.Equal(t, tc.input, ref)
					return &fly.Image{ID: "id", Ref: tc.resolved, Digest: tc.digest, CompressedSize: "100"}, nil
				},
			})
			cfg := &appconfig.Config{AppName: "app", Build: &appconfig.Build{Image: tc.input}}
			img, err := prepareDeploymentImage(ctx, &flaps.App{Name: "app"}, cfg)
			require.NoError(t, err)
			paired := tc.input == tag+"@"+pin
			require.Equal(t, paired, compared)
			require.Equal(t, strings.Contains(tc.input, "@"), img.ExplicitPin)
			if !paired {
				require.NotContains(t, stderr.String(), "Warning:")
				return
			}
			require.Equal(t, tc.input, img.ImagePin())
			require.Contains(t, stderr.String(), pin)
			if tc.different {
				require.Contains(t, stderr.String(), "different images")
				require.Contains(t, stderr.String(), "may be cached")
			} else {
				require.NotContains(t, stderr.String(), "different images")
				require.Contains(t, stderr.String(), "Changing the tag alone")
			}
		})
	}
}

func TestRecreateBuilderOnHTTPSFailover(t *testing.T) {
	makeTerminalLoggerQuiet(t)
	t.Setenv("BUILDKIT_ADDR", "")
	t.Setenv("BUILDKIT_IMAGE", "")
	t.Setenv("FLY_RCHAB_OVERRIDE_HOST", "tcp://[fd00::1]:2375")
	dir := t.TempDir()
	files, err := fs.Sub(testdata, "testdata/basic")
	require.NoError(t, err)
	require.NoError(t, copyFS(files, dir))
	cfg, err := appconfig.LoadConfig(filepath.Join(dir, "fly.toml"))
	require.NoError(t, err)
	cmd := New()
	require.NoError(t, cmd.ParseFlags([]string{"--depot=false", "--builder-pool=false", "--remote-only", "--wg=true", "--build-only", "--recreate-builder"}))
	ios, _, _, _ := iostreams.Test()
	ctx := iostreams.NewContext(t.Context(), ios)
	ctx = config.NewContext(ctx, &config.Config{Tokens: tokens.Parse("fixture")})
	ctx = launchdarkly.NewContextWithClient(ctx, &launchdarkly.Client{})
	ctx = flagctx.NewContext(ctx, cmd.Flags())
	ctx = appconfig.WithName(ctx, cfg.AppName)
	ctx = state.WithWorkingDirectory(ctx, dir)
	ctx = state.WithConfigDirectory(ctx, dir)
	ctx = flyutil.NewContextWithClient(ctx, &mock.Client{})
	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
		GetOrganizationFunc: func(context.Context, string) (*uiex.Organization, error) {
			return &uiex.Organization{Slug: "org", InternalNumericID: 7}, nil
		},
	})

	// Fail WireGuard after provisioning. HTTPS settings then return a
	// 404, which would normally trigger a separate automatic recreation.
	t.Setenv("FLY_REMOTE_BUILDER_HOST_WG", "")
	previous := http.DefaultTransport
	http.DefaultTransport = stalledDepotTransport{}
	t.Cleanup(func() { http.DefaultTransport = previous })
	org := flaps.AppOrganizationInfo{Slug: "org", InternalNumericID: 7}
	target := &flaps.App{Name: cfg.AppName, ID: "target", Organization: org}
	builder := flaps.App{Name: "old-builder", ID: "old", Organization: org}
	var machine *fly.Machine
	var deleted []string
	var lookups, creates int
	wgErr := errors.New("WireGuard lookup failed")
	client := &mock.FlapsClient{
		GetAppFunc: func(context.Context, string) (*flaps.App, error) {
			lookups++
			if lookups == 2 {
				return nil, wgErr
			}
			return target, nil
		},
		ListAppsFunc: func(context.Context, flaps.ListAppsRequest) ([]flaps.App, error) {
			return []flaps.App{builder}, nil
		},
		DeleteAppFunc: func(_ context.Context, name string) error {
			deleted = append(deleted, name)
			return nil
		},
		CreateAppFunc: func(_ context.Context, req flaps.CreateAppRequest) (*flaps.App, error) {
			creates++
			if creates > 1 {
				return nil, errors.New("no capacity for another builder")
			}
			builder = flaps.App{ID: "new", Name: req.Name, Organization: org}

			return &builder, nil
		},
		AssignIPFunc: func(context.Context, string, flaps.AssignIPRequest) (*flaps.AssignIPResponse, error) {
			return &flaps.AssignIPResponse{}, nil
		},
		WaitForAppFunc: func(context.Context, string) error { return nil },
		CreateVolumeFunc: func(context.Context, string, fly.CreateVolumeRequest) (*fly.Volume, error) {
			return &fly.Volume{ID: "vol"}, nil
		},
		LaunchFunc: func(_ context.Context, _ string, in fly.LaunchMachineInput) (*fly.Machine, error) {
			machine = &fly.Machine{ID: "machine", PrivateIP: "fd00::1", Config: in.Config, State: "started"}
			return machine, nil
		},
		WaitFunc: func(context.Context, string, string, ...flaps.WaitOption) error { return nil },
		GetVolumesFunc: func(context.Context, string) ([]fly.Volume, error) {
			return []fly.Volume{{ID: "vol"}}, nil
		},
		ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
			return []*fly.Machine{machine}, nil
		},
	}
	ctx = flapsutil.NewContextWithClient(ctx, client)
	_, err = prepareDeploymentImage(ctx, target, cfg)
	require.Equal(t, []string{"old-builder"}, deleted)
	require.Equal(t, 1, creates)
	require.ErrorIs(t, err, wgErr)
	require.ErrorContains(t, err, "builder does not support HTTPS")

	// A separate deploy can replace the builder again. If that delete
	// loses its response, a transport retry could hide the original error.
	lookups = 0
	lost := errors.New("lost delete response")
	client.DeleteAppFunc = func(_ context.Context, name string) error {
		require.Equal(t, builder.Name, name)
		return lost
	}
	_, err = prepareDeploymentImage(ctx, target, cfg)
	require.ErrorIs(t, err, lost)
	require.Equal(t, 1, lookups)
	require.Equal(t, 1, creates)
}
