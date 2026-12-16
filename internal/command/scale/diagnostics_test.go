package scale

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func scaleDiagnosticContext(t *testing.T, args []string, machines []*fly.Machine) (context.Context, *tracetest.SpanRecorder, func(), func() string) {
	t.Helper()
	ios, _, out, _ := iostreams.Test()
	ctx := appconfig.WithName(iostreams.NewContext(t.Context(), ios), "private-app")
	ctx = config.NewContext(ctx, &config.Config{})
	fs := newScaleCount().Flags()
	require.NoError(t, fs.Parse(args))
	ctx = flag.NewContext(ctx, fs)
	ctx = flapsutil.NewContextWithClient(ctx, &scaleCountReadClient{machines: machines})
	ctx = uiexutil.NewContextWithClient(ctx, &scaleCountReleaseClient{})
	transport := releaseTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"data":{"app":{"currentReleaseUnprocessed":{"configDefinition":{"processes":{"private-group":"run"}}}}}}`)), Request: r}, nil
	})
	ctx = flyutil.NewContextWithClient(ctx, flyutil.NewClientFromOptions(ctx, fly.ClientOptions{BaseURL: "https://example.invalid", Transport: &fly.Transport{UnderlyingTransport: transport}}))
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	ctx, span := provider.Tracer("test").Start(ctx, "cmd.scale.count")

	return ctx, recorder, func() { span.End() }, out.String
}

// Ensure the real Scale entry records an unknown-group guard and input failure
// without exposing requested/valid names, and stops before applying changes.
func TestScaleCountRootGuardDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		arg, reason string
		attrs       []attribute.KeyValue
	}{
		{"private-unknown=2", "unknown_process_group", []attribute.KeyValue{attribute.Int("scale.requested_group_count", 1), attribute.Int("scale.valid_group_count", 1), attribute.Int("scale.unknown_group_count", 1)}},
		{"private-invalid-count", "invalid_count_input", nil},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			ctx, recorder, finish, _ := scaleDiagnosticContext(t, []string{tc.arg}, nil)
			err := runScaleCount(ctx)
			require.Error(t, err)
			require.Equal(t, "scale_input_invalid", tracing.WorkflowErrorCodeFor(err).String())
			finish()
			spans := recorder.Ended()
			require.Len(t, spans, 1)
			want := append([]attribute.KeyValue{attribute.String("scale.failure.reason", tc.reason), attribute.String("scale.failure.phase", "planning")}, tc.attrs...)
			require.ElementsMatch(t, want, spans[0].Attributes())
			require.Empty(t, spans[0].Events())
			require.NotContains(t, fmt.Sprint(spans[0].Attributes()), "private-")
		})
	}
}

// Ensure production planning reports the actual first refusal and evaluated
// numbers, preserving caps, overflow protection, configuration and prompt policy.
func TestScalePlanningDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, reason, code             string
		args                           []string
		attrs                          []attribute.KeyValue
		newGroup, badCache, badSecrets bool
	}{
		{"cap", "max_per_region_exceeded", "scale_input_invalid", []string{"private-group=4", "--max-per-region", "3"}, []attribute.KeyValue{attribute.Int("scale.current_count", 2), attribute.Int("scale.target_count", 4), attribute.Int("scale.max_per_region", 3), attribute.Int("scale.relative_count", 0)}, false, false, false},
		{"overflow", "relative_count_overflow", "scale_input_invalid", []string{"private-group=+" + strconv.Itoa(math.MaxInt)}, []attribute.KeyValue{attribute.Int("scale.current_count", 2), attribute.Int("scale.relative_count", math.MaxInt), attribute.Int("scale.max_per_region", -1)}, false, false, false},
		{"empty region", "empty_region", "scale_input_invalid", []string{"private-group=3", "--region", "private-region,"}, nil, false, false, false},
		{"guest", "guest_configuration", "scale_configuration_failed", []string{"private-group=3", "--vm-size", "private-size"}, nil, false, false, false},
		{"env", "environment_syntax", "scale_input_invalid", []string{"private-group=3", "--env", "private-secret"}, nil, false, false, false},
		{"confirmation", "confirmation_required", "prompt_noninteractive", []string{"private-group=3"}, nil, false, false, false},
		{"machine configuration", "machine_configuration", "scale_configuration_failed", []string{"private-group=3"}, nil, true, true, false},
		{"secrets state", "secrets_state_unavailable", "scale_configuration_failed", []string{"private-group=3"}, nil, false, false, true},
		{"new group cap", "max_per_region_exceeded", "scale_input_invalid", []string{"private-group=4", "--max-per-region", "3"}, []attribute.KeyValue{attribute.Int("scale.current_count", 0), attribute.Int("scale.target_count", 4), attribute.Int("scale.max_per_region", 3), attribute.Int("scale.relative_count", 0)}, true, false, false},
		{"no change", "", "unknown", []string{"private-group=2"}, nil, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			machines := countTestMachines(map[string]map[string]int{"private-group": {"private-region": 2}})
			if tc.newGroup {
				machines = nil
			}
			ctx, recorder, finish, out := scaleDiagnosticContext(t, tc.args, machines)
			appConfig := &appconfig.Config{PrimaryRegion: "private-region", Processes: map[string]string{"private-group": "run"}}
			if tc.badCache {
				appConfig.CacheDisks = []appconfig.CacheDisk{{Size: "private-size", Path: "/private-path"}}
			}
			if tc.badSecrets {
				old := viper.Get(flyctl.ConfigAppSecretsMinvers)
				viper.Set(flyctl.ConfigAppSecretsMinvers, map[string]string{"private-app": "private-invalid-version"})
				t.Cleanup(func() { viper.Set(flyctl.ConfigAppSecretsMinvers, old) })
			}
			groups, err := parseGroupCounts(flag.Args(ctx), "private-group")
			require.NoError(t, err)
			err = runMachinesScaleCount(ctx, "private-app", appConfig, groups, flag.GetInt(ctx, "max-per-region"))
			if tc.reason == "" {
				require.NoError(t, err)
				require.Contains(t, out(), "already scaled")
			} else {
				require.Error(t, err)
				require.Equal(t, tc.code, tracing.WorkflowErrorCodeFor(err).String())
			}
			if tc.reason == "max_per_region_exceeded" {
				require.ErrorIs(t, err, ErrMaxPerRegion)
			}
			finish()
			spans := recorder.Ended()
			require.Len(t, spans, 1)
			var want []attribute.KeyValue
			if tc.reason != "" {
				want = append([]attribute.KeyValue{attribute.String("scale.failure.reason", tc.reason), attribute.String("scale.failure.phase", "planning")}, tc.attrs...)
			}
			if tc.reason == "environment_syntax" || tc.reason == "confirmation_required" || tc.reason == "" {
				actions := 1
				if tc.reason == "" {
					actions = 0
				}
				want = append(want, attribute.Int("scale.plan.action_count", actions), attribute.Int("scale.requested_group_count", 1))
			}
			require.ElementsMatch(t, want, spans[0].Attributes())
			require.Empty(t, spans[0].Events())
			require.NotContains(t, fmt.Sprint(spans[0].Attributes()), "private-")
		})
	}
}

// Ensure a real scale plan reaches volume creation, retains a typed refusal
// through the action pool, distinguishes API work and preserves cancellation.
func TestScaleVolumeAPIDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		count    int
		canceled bool
	}{{1, false}, {1, true}, {2, false}} {
		ctx, recorder, finish, _ := scaleDiagnosticContext(t, []string{"private-group=" + strconv.Itoa(tc.count), "--yes"}, nil)
		iostreams.FromContext(ctx).Out = io.Discard // Actions write concurrently; this case does not inspect output.
		cause := errors.New("private-response-body")
		if tc.canceled {
			cause = context.Canceled
		}
		apiErr := &flaps.FlapsError{ResponseStatusCode: 400, OriginalError: cause, ResponseBody: []byte("private-response-body")}
		var calls atomic.Int32
		ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
			ListFlyAppsMachinesFunc: func(context.Context, string) ([]*fly.Machine, *fly.Machine, error) { return nil, nil, nil },
			GetVolumesFunc:          func(context.Context, string) ([]fly.Volume, error) { return nil, nil },
			CreateVolumeFunc: func(_ context.Context, app string, req fly.CreateVolumeRequest) (*fly.Volume, error) {
				calls.Add(1)
				require.Equal(t, "private-app", app)
				require.Equal(t, "private-volume", req.Name)
				return nil, apiErr
			},
		})
		err := runMachinesScaleCount(ctx, "private-app", &appconfig.Config{PrimaryRegion: "private-region", Processes: map[string]string{"private-group": "run"}, Mounts: []appconfig.Mount{{Source: "private-volume", Destination: "/private-path"}}}, groupCounts{"private-group": {absolute: tc.count}}, -1)
		require.Equal(t, int32(tc.count), calls.Load())
		require.ErrorIs(t, err, apiErr)
		var typed *flaps.FlapsError
		require.ErrorAs(t, err, &typed)
		require.Same(t, apiErr, typed)
		finish()
		spans := recorder.Ended()
		require.Len(t, spans, 1)
		want := []attribute.KeyValue{attribute.Int("scale.plan.action_count", 1), attribute.Int("scale.requested_group_count", 1)}
		if tc.canceled {
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, "canceled", tracing.WorkflowErrorCodeFor(err).String())
		} else {
			require.Equal(t, "scale_apply_failed", tracing.WorkflowErrorCodeFor(err).String())
			if tc.count == 1 {
				want = append(want, attribute.String("scale.failure.reason", "volume_create_failed"), attribute.String("scale.failure.phase", "api"))
			}
		}
		require.ElementsMatch(t, want, spans[0].Attributes())
		require.Empty(t, spans[0].Events())
	}
}
