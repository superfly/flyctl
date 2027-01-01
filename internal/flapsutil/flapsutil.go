package flapsutil

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/metrics"
	"github.com/superfly/flyctl/internal/requestauth"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/internal/tracing"
)

func NewClientWithOptions(ctx context.Context, opts flaps.NewClientOpts) (*flaps.Client, error) {
	if opts.UserAgent == "" {
		opts.UserAgent = buildinfo.UserAgent()
	}

	if opts.Tokens == nil {
		opts.Tokens = config.Tokens(ctx)
	}

	if v := logger.MaybeFromContext(ctx); v != nil {
		opts.Logger = v
	}

	if opts.AffinityStore == nil {
		if dir := state.MaybeConfigDirectory(ctx); dir != "" {
			opts.AffinityStore = newFileAffinityStore(dir)
		}
	}

	if opts.Transport == nil {
		opts.Transport = http.DefaultTransport
	}
	opts.Transport = tracing.NewTransport(singleAttemptTransport{requestauth.Transport(appLookupTransport{opts.Transport})})

	return flaps.NewWithOptions(ctx, opts)
}

type freshReadKey struct{}

// WithFreshRead isolates a recovery GET from pooled connections without
// closing any sockets shared with other requests.
func WithFreshRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, freshReadKey{}, true)
}

// IsFreshRead reports whether this GET must bypass the original pool.
func IsFreshRead(ctx context.Context) bool { return ctx.Value(freshReadKey{}) == true }

type startEventKey struct{}

// WithSingleStart prevents transport replay, even when the caller has no
// event to send. A lost response can hide a successful start and quick exit.
// Only a caller that observed the guest or its exit can opt into cleanup.
func WithSingleStart(ctx context.Context, event string) context.Context {
	return context.WithValue(fly.WithoutHTTPRetries(ctx), startEventKey{}, event)
}

type launchRenewalKey struct{}

// WithLaunchRenewal requires a fresh grant. A redirect can turn the POST
// into a GET that returns the old lease with the same nonce and version.
func WithLaunchRenewal(ctx context.Context) context.Context {
	return context.WithValue(ctx, launchRenewalKey{}, true)
}

type singleAttemptTransport struct{ next http.RoundTripper }

func (t singleAttemptTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	event, start := req.Context().Value(startEventKey{}).(string)
	delay, deleting := req.Context().Value(appDeleteKey{}).(*string)
	if req.Response != nil && (start || deleting) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		if deleting {
			return nil, errors.New("refusing to redirect an app deletion")
		}

		return nil, errors.New("refusing to redirect a Machine start")
	}
	if event != "" {
		req = req.Clone(req.Context())
		req.Header.Set("Fly-Machine-Start-From-Event", event)
	}

	resp, err := t.next.RoundTrip(req)
	if err == nil && req.Context().Value(launchRenewalKey{}) == true && resp.StatusCode < http.StatusBadRequest {
		if (req.Method == http.MethodPost && resp.StatusCode == http.StatusCreated) ||
			(req.Method == http.MethodGet && resp.StatusCode == http.StatusOK) {
			return resp, nil
		}
		_ = resp.Body.Close()

		return nil, fmt.Errorf("unexpected status %d renewing a Machine launch lease", resp.StatusCode)
	}
	if deleting && err == nil && resp.StatusCode == http.StatusTooManyRequests {
		if values := resp.Header.Values("Retry-After"); len(values) == 1 {
			*delay = values[0]
		}
	}

	return resp, err
}

func Launch(ctx context.Context, client FlapsClient, appName string, builder fly.LaunchMachineInput) (out *fly.Machine, err error) {
	metrics.Started(ctx, "machine_launch")
	sendUpdateMetrics := metrics.StartTiming(ctx, "machine_launch/duration")
	defer func() {
		metrics.Status(ctx, "machine_launch", err == nil)
		if err == nil {
			sendUpdateMetrics()
		}
	}()

	return client.Launch(ctx, appName, builder)
}

func Update(ctx context.Context, client FlapsClient, appName string, builder fly.LaunchMachineInput, nonce string) (out *fly.Machine, err error) {
	metrics.Started(ctx, "machine_update")
	sendUpdateMetrics := metrics.StartTiming(ctx, "machine_update/duration")
	defer func() {
		metrics.Status(ctx, "machine_update", err == nil)
		if err == nil {
			sendUpdateMetrics()
		}
	}()

	return client.Update(ctx, appName, builder, nonce)
}

func Start(ctx context.Context, client FlapsClient, appName, machineID string, nonce string) (out *fly.MachineStartResponse, err error) {
	metrics.Started(ctx, "machine_start")
	defer func() {
		metrics.Status(ctx, "machine_start", err == nil)
	}()

	return client.Start(ctx, appName, machineID, nonce)
}

func Cordon(ctx context.Context, client FlapsClient, appName, machineID string, nonce string) (err error) {
	metrics.Started(ctx, "machine_cordon")
	sendUpdateMetrics := metrics.StartTiming(ctx, "machine_cordon/duration")
	defer func() {
		metrics.Status(ctx, "machine_cordon", err == nil)
		if err == nil {
			sendUpdateMetrics()
		}
	}()

	return client.Cordon(ctx, appName, machineID, nonce)
}

func Uncordon(ctx context.Context, client FlapsClient, appName, machineID string, nonce string) (err error) {
	metrics.Started(ctx, "machine_uncordon")
	sendUpdateMetrics := metrics.StartTiming(ctx, "machine_uncordon/duration")
	defer func() {
		metrics.Status(ctx, "machine_uncordon", err == nil)
		if err == nil {
			sendUpdateMetrics()
		}
	}()

	return client.Uncordon(ctx, appName, machineID, nonce)
}
