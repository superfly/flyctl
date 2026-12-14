package tracing

import (
	"context"
	"errors"
	"fmt"
	"net"
	"syscall"
	"testing"

	"github.com/Khan/genqlient/graphql"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Ensure phase and command boundaries retain typed HTTP status without response
// bodies, headers, targets or error text, preserving transport and cancellation.
func TestWorkflowHTTPErrorTelemetry(t *testing.T) {
	private := errors.New("private-response-body token=private-token")
	flapsError := func(status int, cause error) error {
		return &flaps.FlapsError{ResponseStatusCode: status, OriginalError: cause, ResponseBody: []byte(private.Error()), FlyRequestId: "private-request", TraceID: "private-trace"}
	}
	httpAttrs := func(status int) []attribute.KeyValue {
		return []attribute.KeyValue{attribute.String("error.type", "http"), attribute.Int("http.response.status_code", status)}
	}
	for _, tt := range []struct {
		name  string
		err   error
		attrs []attribute.KeyValue
		code  string
	}{
		{"Flaps forbidden", flapsError(403, private), httpAttrs(403), "ssh_app_lookup_failed"},
		{"wrapped Flaps validation", fmt.Errorf("private-app: %w", flapsError(422, private)), httpAttrs(422), "ssh_app_lookup_failed"},
		{"GraphQL API", &graphql.HTTPError{StatusCode: 503, Response: graphql.Response{Errors: gqlerror.List{&gqlerror.Error{Message: private.Error()}}}}, httpAttrs(503), "ssh_app_lookup_failed"},
		{"legacy API", &fly.ApiError{Status: 400, Message: private.Error()}, httpAttrs(400), "ssh_app_lookup_failed"},
		{"lower status bound", flapsError(100, private), httpAttrs(100), "ssh_app_lookup_failed"},
		{"upper status bound", flapsError(599, private), httpAttrs(599), "ssh_app_lookup_failed"},
		{"missing status", flapsError(0, private), nil, "ssh_app_lookup_failed"},
		{"invalid status", flapsError(600, private), nil, "ssh_app_lookup_failed"},
		{"HTTP-like text", errors.New("403 Forbidden private-response-body"), nil, "ssh_app_lookup_failed"},
		{"mixed failures", errors.Join(flapsError(403, private), private), nil, "ssh_app_lookup_failed"},
		{"wrapped mixed failures", fmt.Errorf("private: %w", errors.Join(flapsError(403, private), flapsError(422, private))), nil, "ssh_app_lookup_failed"},
		{"network without HTTP", flapsError(0, &net.OpError{Op: "dial", Addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 443}, Err: syscall.ECONNRESET}), []attribute.KeyValue{attribute.String("error.type", "network"), attribute.String("network.error.code", "connection_reset")}, "ssh_app_lookup_failed"},
		{"HTTP and network", flapsError(502, &net.OpError{Op: "read", Err: syscall.ECONNRESET}), []attribute.KeyValue{attribute.Int("http.response.status_code", 502), attribute.String("error.type", "network"), attribute.String("network.error.code", "connection_reset")}, "ssh_app_lookup_failed"},
		{"canceled", flapsError(403, context.Canceled), nil, "canceled"},
		{"deadline", fmt.Errorf("private: %w", context.DeadlineExceeded), nil, "deadline_exceeded"},
		{"success", nil, nil, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			old, oldTP := otel.GetTracerProvider(), tp
			otel.SetTracerProvider(provider)
			tp = provider
			t.Cleanup(func() {
				otel.SetTracerProvider(old)
				tp = oldTP
				_ = provider.Shutdown(context.Background())
			})
			err := RunWorkflow(context.Background(), "cmd.ssh.console", "private-app", func(ctx context.Context) error {
				return WorkflowPhaseWithCode(ctx, "lookup_app", WorkflowErrorSSHAppLookup, func(context.Context) error { return tt.err })
			})
			require.ErrorIs(t, err, tt.err)
			if tt.err != nil {
				require.Equal(t, tt.err.Error(), err.Error())
			}
			spans := recorder.Ended()
			require.Len(t, spans, 2)
			for _, span := range spans {
				want := append([]attribute.KeyValue{}, tt.attrs...)
				if tt.err != nil {
					want = append(want, attribute.String("workflow.error.code", tt.code))
					require.Equal(t, codes.Error, span.Status().Code)
					require.Equal(t, "workflow operation failed", span.Status().Description)
				} else {
					require.Equal(t, codes.Ok, span.Status().Code)
				}
				// Independent cancellation tracing can supply this bounded field.
				for _, attr := range span.Attributes() {
					if attr.Key == "workflow.cancellation.context_state" {
						state := attr.Value.AsString()
						require.Contains(t, []string{"active", "canceled", "deadline_exceeded"}, state)
						require.Contains(t, []string{"canceled", "deadline_exceeded"}, tt.code)
						want = append(want, attribute.String("workflow.cancellation.context_state", state))
					}
				}
				require.ElementsMatch(t, want, span.Attributes())
				require.Empty(t, span.Events())
			}
		})
	}
}
