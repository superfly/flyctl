package imgsrc

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/azazeal/pause"
	"github.com/docker/go-connections/sockets"
	"github.com/jpillora/backoff"
	"github.com/moby/moby/api/types/registry"
	dockerclient "github.com/moby/moby/client"
	"github.com/morikuni/aec"
	"github.com/oklog/ulid/v2"
	"github.com/pkg/errors"
	"github.com/spf13/viper"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/appsecrets"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/metrics"
	"github.com/superfly/flyctl/internal/requestauth"
	"github.com/superfly/flyctl/internal/sentry"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/terminal"
	"github.com/superfly/macaroon/flyio/machinesapi"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// The heartbeat uses a different port over WireGuard. Keep the configured
// HTTP client alongside Moby, which clones it for daemon requests.
type remoteClient struct {
	*dockerclient.Client
	heartbeat *http.Client
}

type dockerClientFactory struct {
	remoteFn  func(context.Context, *build) (*remoteClient, error)
	mode      DockerDaemonType
	remote    bool
	buildFn   func(ctx context.Context, build *build) (*dockerclient.Client, error)
	apiClient flyutil.Client
	appName   string
	session   *BuilderSession
	// usedWireguard is set once buildFn picks an org builder it reaches over
	// WireGuard. Managed builders never use WireGuard.
	usedWireguard bool
	// usedManagedBuilder records the builder path actually selected after
	// applying the per-user managed-builder override.
	usedManagedBuilder bool
	// trialBuilder records whether the selected builder is subject to the trial runtime limit.
	trialBuilder bool
}

func newDockerClientFactory(daemonType DockerDaemonType, apiClient flyutil.Client, appName string, streams *iostreams.IOStreams, connectOverWireguard bool, session *BuilderSession, fallback *DepotFallback) *dockerClientFactory {
	remoteFactory := func() *dockerClientFactory {
		terminal.Debug("trying remote docker daemon")

		f := &dockerClientFactory{
			mode:      daemonType,
			remote:    true,
			apiClient: apiClient,
			appName:   appName,
			session:   session,
		}
		f.remoteFn = func(ctx context.Context, build *build) (*remoteClient, error) {
			cfg := config.FromContext(ctx)
			var (
				builderMachine *fly.Machine
				builderApp     *flaps.App
				err            error
			)

			flapsClient := flapsutil.ClientFromContext(ctx)
			app, err := flapsClient.GetApp(ctx, appName)
			if err != nil {
				return nil, err
			}

			managed := daemonType.UseManagedBuilder() && !cfg.DisableManagedBuilders
			replacement := session.replacement
			preserve := fallback.usingDocker()
			f.usedManagedBuilder = managed
			if managed {
				orgCtx := requestauth.WithOrganizations(ctx, uint64(app.Organization.InternalNumericID))
				builderMachine, builderApp, err = remoteManagedBuilderMachine(orgCtx, app.Organization.Slug)
				if err != nil {
					return nil, err
				}
			} else {
				f.usedWireguard = connectOverWireguard
				if replacement != nil && !preserve && !replacement.matchesTarget(app) {
					return nil, fmt.Errorf("%w: the app, organization or network changed", ErrBuilderReplacement)
				}
				org, err := uiexutil.AppOrganization(ctx, app)
				if err != nil {
					return nil, err
				}

				provisioner := NewProvisionerUiexOrg(org)
				_, hostOverride := os.LookupEnv("FLY_RCHAB_OVERRIDE_HOST")
				f.trialBuilder = provisioner.orgTrial && !hostOverride
				provisioner.preserveExisting = preserve
				provisioner.session = session
				builderMachine, builderApp, err = provisioner.EnsureBuilder(ctx, os.Getenv("FLY_REMOTE_BUILDER_REGION"), replacement)
				if err != nil {
					return nil, err
				}
				// A settings 404 must not trigger a second replacement.
				preserve = preserve || replacement != nil
			}

			return f.newRemoteDockerClient(ctx, flapsClient, streams, build, connectOverWireguard && !managed, preserve, builderApp, builderMachine)
		}
		f.buildFn = func(ctx context.Context, b *build) (*dockerclient.Client, error) {
			dc, err := f.remoteFn(ctx, b)
			if err != nil {
				return nil, err
			}

			return dc.Client, nil
		}

		return f
	}

	localFactory := func() *dockerClientFactory {
		terminal.Debug("trying local docker daemon")
		c, err := NewLocalDockerClient()
		if c != nil && err == nil {
			return &dockerClientFactory{
				mode:      DockerDaemonTypeLocal,
				apiClient: apiClient,
				buildFn: func(ctx context.Context, build *build) (*dockerclient.Client, error) {
					build.SetBuilderMetaPart1(localBuilderType, "", "")

					return c, nil
				},
				appName: appName,
			}
		} else if err != nil && !dockerclient.IsErrConnectionFailed(err) {
			terminal.Warn("Error connecting to local docker daemon:", err)
		} else {
			terminal.Debug("Local docker daemon unavailable")
		}

		return nil
	}

	if daemonType.AllowRemote() && !daemonType.PrefersLocal() {
		return remoteFactory()
	}
	if daemonType.AllowLocal() {
		if c := localFactory(); c != nil {
			return c
		}
	}
	if daemonType.AllowRemote() {
		return remoteFactory()
	}

	return &dockerClientFactory{
		mode: DockerDaemonTypeNone,
		buildFn: func(ctx context.Context, build *build) (*dockerclient.Client, error) {
			return nil, errors.New("no docker daemon available")
		},
	}
}

func NewDockerDaemonType(allowLocal, allowRemote, prefersLocal, useDepot, useNixpacks bool, useManagedBuilder bool) DockerDaemonType {
	daemonType := DockerDaemonTypeNone
	if allowLocal {
		daemonType = daemonType | DockerDaemonTypeLocal
	}
	if allowRemote || useManagedBuilder {
		daemonType = daemonType | DockerDaemonTypeRemote
	}
	if useDepot && !useManagedBuilder {
		daemonType = daemonType | DockerDaemonTypeDepot
	}
	if useNixpacks {
		daemonType = daemonType | DockerDaemonTypeNixpacks
	}
	if prefersLocal && !useDepot {
		daemonType = daemonType | DockerDaemonTypePrefersLocal
	}
	if useManagedBuilder {
		daemonType = daemonType | DockerDaemonTypeManaged
	}

	return daemonType
}

type DockerDaemonType int

const (
	DockerDaemonTypeLocal DockerDaemonType = 1 << iota
	DockerDaemonTypeRemote
	DockerDaemonTypeNone
	DockerDaemonTypePrefersLocal
	DockerDaemonTypeNixpacks
	DockerDaemonTypeDepot
	DockerDaemonTypeManaged
)

func (t DockerDaemonType) String() string {
	strs := []string{}

	if t&DockerDaemonTypeLocal != 0 {
		strs = append(strs, "local")
	}
	if t&DockerDaemonTypeRemote != 0 {
		strs = append(strs, "remote")
	}
	if t&DockerDaemonTypePrefersLocal != 0 {
		strs = append(strs, "prefers-local")
	}
	if t&DockerDaemonTypeNixpacks != 0 {
		strs = append(strs, "nix-packs")
	}
	if t&DockerDaemonTypeDepot != 0 {
		strs = append(strs, "depot")
	}
	if t&DockerDaemonTypeManaged != 0 {
		strs = append(strs, "managed")
	}
	if len(strs) == 0 {
		return "none"
	}

	return strings.Join(strs, ", ")
}

func (t DockerDaemonType) AllowLocal() bool {
	return (t & DockerDaemonTypeLocal) != 0
}

func (t DockerDaemonType) AllowRemote() bool {
	return (t & DockerDaemonTypeRemote) != 0
}

func (t DockerDaemonType) AllowNone() bool {
	return (t & DockerDaemonTypeNone) != 0
}

func (t DockerDaemonType) IsNone() bool {
	return t == DockerDaemonTypeNone
}

func (t DockerDaemonType) IsAvailable() bool {
	return !t.IsNone()
}

func (t DockerDaemonType) UseNixpacks() bool {
	return (t & DockerDaemonTypeNixpacks) != 0
}

func (t DockerDaemonType) UseDepot() bool {
	return (t & DockerDaemonTypeDepot) != 0
}

func (t DockerDaemonType) UseManagedBuilder() bool {
	return (t & DockerDaemonTypeManaged) != 0
}

func (t DockerDaemonType) PrefersLocal() bool {
	return (t & DockerDaemonTypePrefersLocal) != 0
}

func newDockerClient(opts ...dockerclient.Opt) (*dockerclient.Client, error) {
	// Moby v0.6.4 assumes its newest API if a proxy strips API-Version.
	// Recover the missing header once per client and let Moby negotiate as usual.
	var once sync.Once
	var version string
	fillVersion := dockerclient.WithHTTPResponseHook(func(resp *http.Response) {
		if resp.StatusCode != http.StatusOK || resp.Request == nil || !strings.HasSuffix(resp.Request.URL.Path, "/_ping") {
			return
		}
		if resp.Header.Get("API-Version") == "" {
			once.Do(func() { version = dockerVersionForPing(resp.Request, opts) })
			resp.Header.Set("API-Version", version)
		}
	})

	// waitForDaemon summarizes its pings on its caller's span instead.
	skipWaitPings := dockerclient.WithTraceOptions(otelhttp.WithFilter(func(req *http.Request) bool {
		return daemonWaitPingFrom(req.Context()) == nil
	}))
	recordWaitPing := dockerclient.WithHTTPResponseHook(func(resp *http.Response) {
		if resp.Request == nil {
			return
		}
		if ping := daemonWaitPingFrom(resp.Request.Context()); ping != nil {
			ping.status = resp.StatusCode
		}
	})

	return dockerclient.New(append(opts, fillVersion, skipWaitPings, recordWaitPing)...)
}

// daemonWaitPing marks the context of a ping that waitForDaemon repeats until
// the daemon is ready. A span for each one would bury the rest of the trace.
type daemonWaitPing struct {
	status int // of the last response, 0 if there was none
}

type daemonWaitPingKey struct{}

func daemonWaitPingFrom(ctx context.Context) *daemonWaitPing {
	ping, _ := ctx.Value(daemonWaitPingKey{}).(*daemonWaitPing)

	return ping
}

func dockerVersionForPing(ping *http.Request, opts []dockerclient.Opt) string {
	// Reuse the daemon's transport settings and auth. Pin only the probe to
	// skip its own ping, then request /version under the same proxy prefix.
	ctx, cancel := context.WithTimeout(ping.Context(), 3*time.Second)
	defer cancel()
	unversioned := dockerclient.WithHTTPRequestHook(func(req *http.Request) error {
		req.URL.Path = strings.TrimSuffix(ping.URL.Path, "_ping") + "version"

		return nil
	})
	probeOpts := append(slices.Clone(opts), dockerclient.WithAPIVersion(dockerclient.MinAPIVersion), unversioned)
	probe, err := dockerclient.New(probeOpts...)
	if err != nil {
		return dockerclient.MinAPIVersion
	}
	defer probe.Close()

	v, err := probe.ServerVersion(ctx, dockerclient.ServerVersionOptions{})
	if err != nil || v.APIVersion == "" {
		// A proxy may also block /version. Keep basic image operations available.
		return dockerclient.MinAPIVersion
	}

	return v.APIVersion
}

func NewLocalDockerClient() (*dockerclient.Client, error) {
	newClient := newDockerClient
	if strings.TrimSpace(os.Getenv(dockerclient.EnvOverrideAPIVersion)) != "" {
		newClient = dockerclient.New
	}
	c, err := newClient(dockerclient.FromEnv)
	if err != nil {
		return nil, err
	}

	if _, err = c.Ping(context.TODO(), dockerclient.PingOptions{NegotiateAPIVersion: true}); err != nil {
		return nil, err
	}

	return c, nil
}

func logClearLinesAbove(streams *iostreams.IOStreams, count int) {
	if streams.IsInteractive() {
		builder := aec.EmptyBuilder
		str := builder.Up(uint(count)).EraseLine(aec.EraseModes.All).ANSI
		fmt.Fprint(streams.Out, str.String())
	}
}

type dockerBuilderID struct {
	name, appID, machineID string
	orgID                  int32
}

func dockerBuilderIdentity(app *flaps.App, machine *fly.Machine) dockerBuilderID {
	id := dockerBuilderID{name: app.Name, appID: app.ID, orgID: app.Organization.InternalNumericID}
	if machine != nil {
		id.machineID = machine.ID
	}

	return id
}

// selectBuilder reports whether id is the first builder selected by this deploy.
func (s *BuilderSession) selectBuilder(id dockerBuilderID) bool {
	return s.firstBuilder.CompareAndSwap(nil, &id) || *s.firstBuilder.Load() == id
}

// A settings probe can take minutes. Before deleting by name, make sure
// the original app and Machine are still there, even on the first probe.
func (s *BuilderSession) canUpgradeBuilder(ctx context.Context, client flapsutil.FlapsClient, id dockerBuilderID) bool {
	first := s.firstBuilder.Load()
	if first == nil || *first != id || s.compatibleBuilder.Load() != nil ||
		id.name == "" || id.appID == "" || id.machineID == "" || id.orgID <= 0 {
		return false
	}

	ctx = requestauth.WithOrganizations(ctx, uint64(id.orgID))
	app, err := client.GetApp(ctx, id.name)
	if err != nil || app == nil || app.Name != id.name || app.ID != id.appID || app.Organization.InternalNumericID != id.orgID {
		return false
	}
	machine, err := validateBuilderMachines(ctx, client, id.name)

	return err == nil && machine != nil && machine.ID == id.machineID && ctx.Err() == nil
}

func (d *dockerClientFactory) newRemoteDockerClient(ctx context.Context, flapsClient flapsutil.FlapsClient, streams *iostreams.IOStreams, build *build, connectOverWireguard, preserveExisting bool, builderApp *flaps.App, builderMachine *fly.Machine) (c *remoteClient, err error) {
	ctx, span := tracing.GetTracer().Start(ctx, "build_remote_docker_client", trace.WithAttributes(
		attribute.Bool("connect_over_wireguard", connectOverWireguard),
	))
	defer span.End()

	startedAt := time.Now()

	defer func() {
		if err != nil {
			metrics.SendNoData(ctx, "remote_builder_failure")
		}
	}()

	var host string
	appName := d.appName
	app := builderApp
	machine := builderMachine

	id := dockerBuilderIdentity(app, machine)
	d.session.selectBuilder(id)
	if checked := d.session.compatibleBuilder.Load(); !connectOverWireguard && (checked == nil || *checked != id) {
		client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: dockerclient.CheckRedirect}
		url := fmt.Sprintf("https://%s.fly.dev/flyio/v1/settings", app.Name)

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			tracing.RecordError(ctx, span, err, "failed to create remote builder request")

			return nil, err
		}

		req.SetBasicAuth(appName, config.Tokens(ctx).Docker())

		fmt.Fprintln(streams.Out, streams.ColorScheme().Yellow("👀 checking remote builder compatibility with wireguardless deploys ..."))
		span.AddEvent("checking remote builder compatibility with wireguardless deploys")

		// Retry with backoff to allow DNS propagation time
		var res *http.Response
		b := &backoff.Backoff{
			Min:    2 * time.Second,
			Max:    30 * time.Second,
			Factor: 2,
			Jitter: true,
		}
		maxRetries := 10 // Up to ~5 minutes total with backoff
		for attempt := range maxRetries {
			res, err = client.Do(req)
			if err == nil || ctx.Err() != nil {
				break
			}

			if attempt < maxRetries-1 {
				dur := b.Duration()
				terminal.Debugf("Remote builder compatibility check failed (attempt %d/%d), retrying in %s (err: %v)\n", attempt+1, maxRetries, dur, err)
				pause.For(ctx, dur)
			}
		}
		if err != nil {
			tracing.RecordError(ctx, span, err, "failed to get remote builder settings after retries")

			return nil, err
		}

		defer res.Body.Close()

		if res.StatusCode == http.StatusNotFound {
			if os.Getenv("FLY_REMOTE_BUILDER_HOST") != "" {
				return nil, fmt.Errorf("%w and FLY_REMOTE_BUILDER_HOST prevents automatic replacement", errBuilderHTTPSUnsupported)
			}
			if preserveExisting || !d.session.canUpgradeBuilder(ctx, flapsClient, id) {
				return nil, fmt.Errorf("shared Docker builder %s: %w", app.Name, errBuilderHTTPSUnsupported)
			}
			logClearLinesAbove(streams, 1)
			fmt.Fprintln(streams.Out, streams.ColorScheme().Yellow("🔧 automatically deleting and recreating builder"))
			span.AddEvent("automatically deleting and recreating builder")

			err := flapsutil.DeleteApp(ctx, app.Name)
			if err != nil {
				tracing.RecordError(ctx, span, err, "failed to destroy old incompatible remote builder")

				return nil, err
			}

			_ = appsecrets.DeleteMinvers(ctx, app.Name)

			fmt.Fprintln(streams.Out, streams.ColorScheme().Yellow("🔧 creating fresh remote builder, (this might take a while ...)"))
			machine, app, err = remoteBuilderMachine(ctx, appName, d.session)
			if err != nil {
				tracing.RecordError(ctx, span, err, "failed to init remote builder machine")

				return nil, err
			}
			logClearLinesAbove(streams, 1)
			fmt.Fprintln(streams.Out, streams.ColorScheme().Green("✓ compatible remote builder created"))
		} else {
			logClearLinesAbove(streams, 1)
			fmt.Fprintln(streams.Out, streams.ColorScheme().Green("✓ compatible remote builder found"))
		}

		d.session.compatibleBuilder.Store(new(dockerBuilderIdentity(app, machine)))
	}

	remoteBuilderAppName := app.Name
	remoteBuilderOrg := app.Organization.Slug

	build.SetBuilderMetaPart1(remoteBuilderType, remoteBuilderAppName, machine.ID)

	if msg := fmt.Sprintf("Waiting for remote builder %s...\n", remoteBuilderAppName); streams.IsInteractive() {
		streams.StartProgressIndicatorMsg(msg)
	} else {
		fmt.Fprintln(streams.ErrOut, msg)
	}

	captureError := func(err error) {
		// ignore cancelled errors
		if errors.Is(err, context.Canceled) {
			return
		}

		sentry.CaptureException(err,
			sentry.WithTag("feature", "remote-build"),
			sentry.WithTraceID(ctx),
			sentry.WithContexts(map[string]sentry.Context{
				"app": map[string]any{
					"name": appName,
				},
				"organization": map[string]any{
					"name": remoteBuilderOrg,
				},
				"builder": map[string]any{
					"app_name": remoteBuilderAppName,
					"elapsed":  time.Since(startedAt),
				},
			}),
		)
	}

	host = "tcp://[" + machine.PrivateIP + "]:2375"

	if !connectOverWireguard {
		oldHost := host
		host = "https://" + remoteBuilderAppName + ".fly.dev"
		terminal.Infof("Override builder host with: %s (was %s)\n", host, oldHost)

		span.SetAttributes(
			attribute.String("builder.old_host", oldHost),
			attribute.String("builder.host", host),
		)
	}

	span.SetAttributes(
		attribute.String("builder.name", remoteBuilderAppName),
		attribute.String("builder.id", machine.ID),
		attribute.String("builder.host", host),
	)

	if host == "" {
		err = errors.New("machine did not have a private IP")
		tracing.RecordError(ctx, span, err, "failed to boot remote builder")

		return nil, err
	}

	builderHostOverride, ok := os.LookupEnv("FLY_RCHAB_OVERRIDE_HOST")
	if ok {
		oldHost := host
		host = builderHostOverride

		span.SetAttributes(
			attribute.String("builder.old_host", oldHost),
			attribute.String("builder.host", host),
		)

		span.AddEvent(fmt.Sprintf("Override builder host with: %s (was %s)\n", host, oldHost))
		terminal.Infof("Override builder host with: %s (was %s)\n", host, oldHost)
	}

	if connectOverWireguard {
		wireguardOpts, httpClient, err := d.buildRemoteClientOpts(ctx, host)
		if err != nil {
			streams.StopProgressIndicator()
			err = fmt.Errorf("failed building options: %w", err)
			// The agent reports startup, dialer and probe failures. Keep reporting
			// other setup failures here, such as looking up the app.
			code := tracing.WorkflowErrorCodeFor(err)
			reportedProbe := code == tracing.WorkflowErrorWireGuardTunnelProbe || code == tracing.WorkflowErrorWireGuardTunnelUnavailable
			if !reportedProbe && !agent.IsReportedStartError(err) && !agent.IsReportedTunnelError(err) {
				captureError(err)
			}

			if strings.Contains(err.Error(), "timed out") || strings.Contains(err.Error(), "websocket") {
				return nil, generateBrokenWGError(err)
			}

			return nil, err
		}

		wireguardHttpClient, err := newDockerClient(wireguardOpts...)
		if err != nil {
			streams.StopProgressIndicator()

			err = fmt.Errorf("failed creating docker client: %w", err)
			captureError(err)
			tracing.RecordError(ctx, span, err, "failed to initialize remote client")

			return nil, err
		}

		c = &remoteClient{wireguardHttpClient, httpClient}
	} else {
		wireguardlessHttpsClient, err := newWireguardlessDockerClient(ctx, host, appName)
		if err != nil {
			streams.StopProgressIndicator()

			err = fmt.Errorf("failed creating wgLessHttpClient: %w", err)
			captureError(err)
			tracing.RecordError(ctx, span, err, "failed to initialize wgLessHttpClient")

			return nil, err
		}
		c = wireguardlessHttpsClient
	}

	switch up, err := waitForDaemon(ctx, c.Client); {
	case err != nil:
		streams.StopProgressIndicator()

		err = fmt.Errorf("failed waiting for docker daemon: %w", err)
		captureError(err)
		tracing.RecordError(ctx, span, err, "failed to wait for docker daemon")

		if errors.Is(err, agent.ErrTunnelUnavailable) {
			return nil, generateBrokenWGError(err)
		}

		return nil, err
	case !up:
		streams.StopProgressIndicator()
		err := errors.New("remote builder app unavailable")

		terminal.Warnf("Remote builder did not start in time. Check remote builder logs with `flyctl logs -a %s`\n", remoteBuilderAppName)
		tracing.RecordError(ctx, span, err, "remote builder failed to start")

		return nil, err
	default:
		if msg := fmt.Sprintf("Remote builder %s ready", remoteBuilderAppName); streams.IsInteractive() {
			streams.StopProgressIndicatorMsg(msg)
		} else {
			fmt.Fprintln(streams.ErrOut, msg)
		}
	}

	return c, nil
}

func generateBrokenWGError(err error) flyerr.GenericErr {
	return flyerr.GenericErr{
		Err:     err.Error(),
		Suggest: "A broken wireguard tunnel is disrupting your deployment. Retry your deployment with `fly deploy --wg=false` to bypass wireguard ",
	}
}

func basicAuth(username, password string) string {
	auth := username + ":" + password

	return base64.StdEncoding.EncodeToString([]byte(auth))
}

// Moby runs request hooks on a clone, including for hijacked connections.
// Retain only non-secret diagnostics for the duration of one push.
type pushAuthKey struct{}
type pushAuthTrace struct {
	lifetime string
	changed  bool
	status   int
}

func (a *pushAuthTrace) record(span trace.Span) {
	if a.lifetime == "" {
		return
	}
	attrs := []attribute.KeyValue{
		attribute.String("builder.auth.mode", "https_basic"),
		attribute.Bool("builder.auth.credential_reread", true),
		attribute.Bool("builder.auth.header_changed", a.changed),
		attribute.String("builder.auth.remaining_lifetime", a.lifetime),
		attribute.Bool("builder.auth.response_received", a.status != 0),
	}
	if a.status != 0 {
		attrs = append(attrs, attribute.Int("builder.auth.status_code", a.status))
	}
	span.AddEvent("builder.push.auth", trace.WithAttributes(attrs...))
}

func recordBuilderResponse(resp *http.Response) {
	if resp.Request != nil {
		if a, ok := resp.Request.Context().Value(pushAuthKey{}).(*pushAuthTrace); ok && a.lifetime != "" {
			a.status = resp.StatusCode
		}
	}
}

func builderCredentialLifetime(credential string) string {
	expiry, ok := config.DockerCredentialExpiration(credential)
	if !ok {
		return "unknown"
	}
	remaining := time.Until(expiry)
	switch {
	case remaining <= 0:
		return "expired"
	case remaining < time.Minute:
		return "under_minute"
	case remaining < 5*time.Minute:
		return "under_five_minutes"
	default:
		return "at_least_five_minutes"
	}
}

func wireguardlessHTTPClient(host string) (*http.Client, error) {
	parsedHostURL, err := dockerclient.ParseHostURL(host)
	if err != nil {
		return nil, fmt.Errorf("failed to parse host: %w", err)
	}

	transport := new(http.Transport)
	transport.MaxIdleConns = 6
	transport.IdleConnTimeout = 30 * time.Second
	if err := sockets.ConfigureTransport(transport, parsedHostURL.Scheme, parsedHostURL.Host); err != nil {
		return nil, fmt.Errorf("failed to configure transport: %w", err)
	}
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialBuilderTLS(ctx, parsedHostURL.Hostname(), http.ProxyFromEnvironment, &tls.Config{})
	}

	return &http.Client{
		Transport:     transport,
		CheckRedirect: dockerclient.CheckRedirect,
	}, nil
}

// Docker and Moby use the transport dialer directly for BuildKit upgrades.
func dialBuilderTLS(ctx context.Context, hostname string, proxyFor func(*http.Request) (*url.URL, error), config *tls.Config) (net.Conn, error) {
	target := net.JoinHostPort(hostname, "443")
	proxyURL, err := proxyFor(&http.Request{URL: &url.URL{Scheme: "https", Host: hostname}})
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	if proxyURL == nil {
		return (&tls.Dialer{NetDialer: dialer, Config: config}).DialContext(ctx, "tcp", target)
	}
	port := proxyURL.Port()
	if port == "" {
		port = proxyURL.Scheme
	}
	var conn net.Conn
	addr := net.JoinHostPort(proxyURL.Hostname(), port)
	switch proxyURL.Scheme {
	case "http":
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	case "https":
		conn, err = (&tls.Dialer{NetDialer: dialer}).DialContext(ctx, "tcp", addr)
	default:
		return nil, fmt.Errorf("unsupported builder proxy scheme %q", proxyURL.Scheme)
	}
	if err != nil {
		return nil, err
	}
	setupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	stop := context.AfterFunc(setupCtx, func() { conn.Close() })
	defer stop()
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: target}, Host: target, Header: make(http.Header)}
	if proxyURL.User != nil {
		password, _ := proxyURL.User.Password()
		req.Header.Set("Proxy-Authorization", "Basic "+basicAuth(proxyURL.User.Username(), password))
	}
	if err = req.Write(conn); err == nil {
		var resp *http.Response
		resp, err = http.ReadResponse(bufio.NewReader(conn), req) //nolint:bodyclose // A successful CONNECT switches to the tunnel. Draining its body would consume tunnel bytes.
		if err == nil && resp.StatusCode != http.StatusOK {
			conn.Close()
			resp.Body.Close()
			err = fmt.Errorf("builder proxy CONNECT returned HTTP %d", resp.StatusCode)
		}
	}
	if err != nil {
		conn.Close()
		if setupCtx.Err() != nil {
			return nil, setupCtx.Err()
		}
		return nil, err
	}
	tlsConfig := config.Clone()
	tlsConfig.ServerName = hostname
	secured := tls.Client(conn, tlsConfig)
	if err := secured.HandshakeContext(setupCtx); err != nil {
		conn.Close()

		return nil, err
	}

	return secured, nil
}

func refreshingBasicAuthHook(hostname, appName string, password func() string) dockerclient.RequestHook {
	return func(req *http.Request) error {
		if req.URL.Hostname() == hostname || req.URL.Hostname() == "" {
			previous := req.Header.Get("Authorization")
			token := password()
			req.SetBasicAuth(appName, token)
			if a, ok := req.Context().Value(pushAuthKey{}).(*pushAuthTrace); ok && req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/push") {
				a.changed = previous != req.Header.Get("Authorization")
				a.lifetime = builderCredentialLifetime(token)
			}
		}

		return nil
	}
}

func newWireguardlessDockerClient(ctx context.Context, host, appName string) (*remoteClient, error) {
	ctx, span := tracing.GetTracer().Start(ctx, "build_wgless_client_ops")
	defer span.End()

	httpClient, err := wireguardlessHTTPClient(host)
	if err != nil {
		return nil, err
	}

	return newWireguardlessDockerClientWithHTTPClient(ctx, host, appName, httpClient)
}

func newWireguardlessDockerClientWithHTTPClient(ctx context.Context, host, appName string, httpClient *http.Client) (*remoteClient, error) {
	tokens := config.Tokens(ctx)
	parsedHostURL, err := dockerclient.ParseHostURL(host)
	if err != nil {
		return nil, fmt.Errorf("failed to parse host: %w", err)
	}

	client, err := newDockerClient(
		dockerclient.WithHost(host),
		// The builder dialer has already established TLS.
		dockerclient.WithScheme("http"),
		dockerclient.WithHTTPHeaders(map[string]string{
			"Authorization": "Basic " + basicAuth(appName, tokens.Docker()),
		}),
		dockerclient.WithHTTPClient(httpClient),
		dockerclient.WithHTTPRequestHook(refreshingBasicAuthHook(parsedHostURL.Hostname(), appName, tokens.Docker)),
		dockerclient.WithHTTPResponseHook(recordBuilderResponse),
	)
	if err != nil {
		return nil, err
	}

	return &remoteClient{client, httpClient}, nil
}

func (d *dockerClientFactory) buildRemoteClientOpts(ctx context.Context, host string) (opts []dockerclient.Opt, httpClient *http.Client, err error) {
	ctx, span := tracing.GetTracer().Start(ctx, "build_remote_client_ops")
	defer span.End()

	httpClient = &http.Client{CheckRedirect: dockerclient.CheckRedirect}
	opts = []dockerclient.Opt{dockerclient.WithHost(host)}

	if os.Getenv("FLY_REMOTE_BUILDER_HOST_WG") != "" {
		terminal.Debug("connecting to remote docker daemon over host wireguard tunnel")

		return
	}

	url, err := dockerclient.ParseHostURL(host)
	if err != nil {
		tracing.RecordError(ctx, span, err, "failed to parse remote builder host")

		return nil, nil, fmt.Errorf("failed to parse remote builder host: %w", err)
	}
	transport := new(http.Transport)
	sockets.ConfigureTransport(transport, url.Scheme, url.Host)
	// Do not try to run tunneled connections through proxy
	transport.Proxy = nil

	flapClient := flapsutil.ClientFromContext(ctx)
	app, err := flapClient.GetApp(ctx, d.appName)
	if err != nil {
		tracing.RecordError(ctx, span, err, "failed to get app")

		return nil, nil, fmt.Errorf("failed to get app: %w", err)
	}

	if r := d.session.replacement; r != nil && !r.matchesTarget(app) {
		return nil, nil, fmt.Errorf("%w: the app, organization or network changed", ErrBuilderReplacement)
	}

	_, dialer, err := agent.BringUpAgentOrgSlug(ctx, d.apiClient, app.Organization.Slug, app.Network, true)
	if err != nil {
		tracing.RecordError(ctx, span, err, "failed to bring up agent")

		return nil, nil, err
	}

	transport.DialContext = dialer.DialContext
	httpClient.Transport = transport
	opts = append(opts, dockerclient.WithHTTPClient(httpClient))

	return opts, httpClient, nil
}

func waitForDaemon(parent context.Context, client *dockerclient.Client) (up bool, err error) {
	ctx, cancel := context.WithTimeoutCause(parent, 5*time.Minute, fmt.Errorf("waiting for Docker daemon: %w", context.DeadlineExceeded)) // 5 minutes for daemon to become responsive (includes DNS propagation time)
	defer cancel()

	var (
		pings, failedPings int
		lastPingErr        error
		lastPingStatus     int
	)
	defer func() {
		span := trace.SpanFromContext(ctx)
		tracing.RecordCancellation(ctx, span)
		span.SetAttributes(
			attribute.Int("docker.ping.count", pings),
			attribute.Int("docker.ping.failed_count", failedPings),
		)
		if lastPingErr != nil {
			// The error text can contain a proxy's whole response body.
			span.SetAttributes(attribute.String("docker.ping.last_error_kind", builderRequestResult(lastPingErr)))
			if lastPingStatus != 0 {
				span.SetAttributes(attribute.Int("docker.ping.last_error_status_code", lastPingStatus))
			}
		}
	}()

	b := &backoff.Backoff{
		Min:    50 * time.Millisecond,
		Max:    200 * time.Millisecond,
		Factor: 1.2,
		Jitter: true,
	}

	var (
		consecutiveSuccesses int
		brokenTunnelErrors   int
		healthyStart         time.Time
	)

	for ctx.Err() == nil {
		pings++
		ping := &daemonWaitPing{}
		switch _, err := clientPing(context.WithValue(parent, daemonWaitPingKey{}, ping), client); err {
		default:
			// Interrupting the wait also fails the ping in flight.
			if parent.Err() == nil {
				failedPings++
				lastPingErr = err
				lastPingStatus = ping.status
			}

			if errors.Is(err, agent.ErrTunnelUnavailable) {
				brokenTunnelErrors++
			}

			if brokenTunnelErrors >= 7 {
				return false, err
			}

			consecutiveSuccesses = 0

			dur := b.Duration()
			terminal.Debugf("Remote builder unavailable, retrying in %s (err: %v)\n", dur, err)
			pause.For(ctx, dur)
		case nil:
			if consecutiveSuccesses++; consecutiveSuccesses == 1 {
				healthyStart = time.Now()
			}

			if time.Since(healthyStart) > time.Second {
				terminal.Debug("Remote builder is ready to build!")

				return true, nil
			}

			b.Reset()
			dur := b.Duration()
			terminal.Debugf("Remote builder available, but pinging again in %s to be sure\n", dur)
			pause.For(ctx, dur)
		}
	}

	switch {
	case parent.Err() != nil:
		return false, parent.Err()
	default:
		return false, nil
	}
}

func clientPing(parent context.Context, client *dockerclient.Client) (dockerclient.PingResult, error) {
	ctx, cancel := context.WithTimeoutCause(parent, 3*time.Second, fmt.Errorf("pinging Docker daemon: %w", context.DeadlineExceeded))
	defer cancel()
	defer func() { tracing.RecordCancellation(ctx, trace.SpanFromContext(ctx)) }()

	return client.Ping(ctx, dockerclient.PingOptions{NegotiateAPIVersion: true})
}

func clearDeploymentTags(ctx context.Context, docker *dockerclient.Client, tag string) error {
	filters := dockerclient.Filters{}.Add("reference", tag)

	images, err := docker.ImageList(ctx, dockerclient.ImageListOptions{Filters: filters})
	if err != nil {
		return err
	}

	for _, i := range images.Items {
		for _, tag := range i.RepoTags {
			_, err := docker.ImageRemove(ctx, tag, dockerclient.ImageRemoveOptions{PruneChildren: true})
			if err != nil {
				terminal.Debug("Error deleting image", err)
			}
		}
	}

	return nil
}

func registryAuth(token string) registry.AuthConfig {
	targetRegistry := viper.GetString(flyctl.ConfigRegistryHost)

	return registry.AuthConfig{
		Username:      "x",
		Password:      token,
		ServerAddress: targetRegistry,
	}
}

const dockerHubConfigKey = "https://index.docker.io/v1/"

func flyMirrorRegistry() string {
	return net.JoinHostPort(machinesapi.InternalURL.Hostname(), "5000")
}

func dockerHubAuth() (registry.AuthConfig, bool) {
	user, password := os.Getenv("DOCKER_HUB_USERNAME"), os.Getenv("DOCKER_HUB_PASSWORD")
	return registry.AuthConfig{Username: user, Password: password, ServerAddress: "index.docker.io"}, user != "" && password != ""
}

func authConfigs(token string) map[string]registry.AuthConfig {
	fly := registryAuth(token)
	auths := map[string]registry.AuthConfig{fly.ServerAddress: fly, flyMirrorRegistry(): fly}
	if hub, ok := dockerHubAuth(); ok {
		auths[dockerHubConfigKey] = hub
	}

	return auths
}

func flyRegistryAuth(token string) string {
	authConfig := registryAuth(token)
	encodedJSON, err := json.Marshal(authConfig)
	if err != nil {
		terminal.Warn("Error encoding fly registry credentials", err)

		return ""
	}

	return base64.URLEncoding.EncodeToString(encodedJSON)
}

// NewDeploymentTag generates a Docker image reference including the current registry,
// the app name, and a timestamp: registry.fly.io/appname:deployment-$timestamp
func NewDeploymentTag(appName string, label string) string {
	// MD: this was used by remote builders long ago to set a precomputed ref for deployment.
	// flyd now sets this to the current image in machine env.
	// stop using it in flyctl and if nobody has a problem remove it by 2022-11-01
	// if tag := os.Getenv("FLY_IMAGE_REF"); tag != "" {
	// 	return tag
	// }

	if label == "" {
		label = fmt.Sprintf("deployment-%s", ulid.Make())
	}

	registry := viper.GetString(flyctl.ConfigRegistryHost)

	return fmt.Sprintf("%s/%s:%s", registry, appName, label)
}

func newCacheTag(appName string) string {
	registry := viper.GetString(flyctl.ConfigRegistryHost)

	return fmt.Sprintf("%s/%s:%s", registry, appName, "cache")
}

// ResolveDockerfile - Resolve the location of the dockerfile, allowing for upper and lowercase naming
func ResolveDockerfile(cwd string) string {
	dockerfilePath := filepath.Join(cwd, "Dockerfile")
	if helpers.FileExists(dockerfilePath) {
		return dockerfilePath
	}
	dockerfilePath = filepath.Join(cwd, "dockerfile")
	if helpers.FileExists(dockerfilePath) {
		return dockerfilePath
	}

	return ""
}

func EagerlyEnsureRemoteBuilder(ctx context.Context, org *uiex.Organization) {
	// skip if local docker is available
	if _, err := NewLocalDockerClient(); err == nil {
		return
	}

	provisioner := NewProvisionerUiexOrg(org)
	_, app, err := provisioner.EnsureBuilder(ctx, os.Getenv("FLY_REMOTE_BUILDER_REGION"), nil)
	if err != nil {
		terminal.Debugf("error ensuring remote builder for organization: %s", err)

		return
	}

	terminal.Debugf("remote builder %s is being prepared", app.Name)
}

func remoteBuilderMachine(ctx context.Context, appName string, session *BuilderSession) (*fly.Machine, *flaps.App, error) {
	flapsClient := flapsutil.ClientFromContext(ctx)
	app, err := flapsClient.GetApp(ctx, appName)
	if err != nil {
		return nil, nil, err
	}
	org, err := uiexutil.AppOrganization(ctx, app)
	if err != nil {
		return nil, nil, err
	}

	provisioner := NewProvisionerUiexOrg(org)
	provisioner.session = session
	builderMachine, builderApp, err := provisioner.EnsureBuilder(ctx, os.Getenv("FLY_REMOTE_BUILDER_REGION"), nil)

	return builderMachine, builderApp, err
}

func remoteManagedBuilderMachine(ctx context.Context, orgSlug string) (*fly.Machine, *flaps.App, error) {
	if os.Getenv("FLY_REMOTE_BUILDER_HOST") != "" {
		return nil, nil, errors.New("FLY_REMOTE_BUILDER_HOST cannot be used with a managed builder")
	}

	region := os.Getenv("FLY_REMOTE_BUILDER_REGION")
	builderMachine, builderApp, err := EnsureFlyManagedBuilder(ctx, orgSlug, region)

	return builderMachine, builderApp, err
}

func (d *dockerClientFactory) IsRemote() bool {
	return d.remote
}

func (d *dockerClientFactory) IsLocal() bool {
	return !d.remote
}

func (d *dockerClientFactory) usesRecreatableBuilder() bool {
	return d.remote && !d.usedManagedBuilder
}
