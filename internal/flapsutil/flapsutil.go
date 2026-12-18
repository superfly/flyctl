package flapsutil

import (
	"context"
	"errors"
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
	opts.Transport = tracing.NewTransport(startTransport{requestauth.Transport(appLookupTransport{opts.Transport})})

	return flaps.NewWithOptions(ctx, opts)
}

type startEventKey struct{}

// WithSingleStart prevents transport replay, even when the caller has no
// event to send. A lost response can hide a successful start and quick exit.
// Only a caller that observed the guest or its exit can opt into cleanup.
func WithSingleStart(ctx context.Context, event string) context.Context {
	return context.WithValue(fly.WithoutHTTPRetries(ctx), startEventKey{}, event)
}

type startTransport struct{ next http.RoundTripper }

func (t startTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if event, ok := req.Context().Value(startEventKey{}).(string); ok {
		if req.Response != nil {
			if req.Body != nil {
				_ = req.Body.Close()
			}
			return nil, errors.New("refusing to redirect a Machine start")
		}
		if event != "" {
			req = req.Clone(req.Context())
			req.Header.Set("Fly-Machine-Start-From-Event", event)
		}
	}

	return t.next.RoundTrip(req)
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
