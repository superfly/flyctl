package imgsrc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/moby/buildkit/session/auth"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/flyctl"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Ensure callbacks are scoped to Fly and the current Solve, and only
// rejections of the exported image contribute bounded status fields.
func TestBuildkitPushAuthTrace(t *testing.T) {
	const host = "registry.test"
	const tag = host + "/private-app:deploy"
	previous := viper.GetString(flyctl.ConfigRegistryHost)
	viper.Set(flyctl.ConfigRegistryHost, host)
	t.Cleanup(func() { viper.Set(flyctl.ConfigRegistryHost, previous) })
	prefix := "failed to solve: failed to push " + tag + ": unexpected status from HEAD request to "
	mirror := prefix + "http://" + flyMirrorRegistry() + "/v2/private-app/manifests/private-tag?ns=registry.test: 401 Unauthorized"
	origin := prefix + "https://" + host + "/v2/private-app/blobs/sha256:private-digest: 403 Forbidden"
	for _, tc := range []struct {
		name, message      string
		hosts              []string
		requests           int64
		code               int
		endpoint, resource string
	}{
		{"challenge", mirror, []string{flyMirrorRegistry(), host, "other.test"}, 2, 401, "mirror", "manifests"},
		{"denied", origin, nil, 0, 403, "registry", "blobs"},
		{"success", "", []string{host}, 1, 0, "", ""},
		{"build output", "failed to solve: process printed " + mirror, nil, 0, 0, "", ""},
		{"different repository", strings.Replace(mirror, "/v2/private-app/", "/v2/other/", 1), nil, 0, 0, "", ""},
		{"different server", strings.Replace(origin, "https://registry.test", "https://registry.test.invalid", 1), nil, 0, 0, "", ""},
		{"different status", strings.Replace(origin, "403 Forbidden", "502 Bad Gateway", 1), nil, 0, 0, "", ""},
		{"empty resource", strings.Replace(origin, "sha256:private-digest", "", 1), nil, 0, 0, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			defer provider.Shutdown(context.Background())
			ctx, span := provider.Tracer("test").Start(t.Context(), "depot_build_image")
			ap := newBuildkitAuthProvider(func() string { return "private-credential" })
			for _, h := range tc.hosts {
				_, err := ap.Credentials(ctx, &auth.CredentialsRequest{Host: h})
				require.NoError(t, err)
			}
			var err error
			if tc.message != "" {
				err = errors.New(tc.message)
			}
			recordBuildkitPushAuth(span, tag, ap.flyCredentialRequests.Load(), err)
			span.End()
			events := recorder.Ended()[0].Events()
			require.Len(t, events, 1)
			require.Equal(t, "buildkit.push.auth", events[0].Name)
			require.NotContains(t, fmt.Sprint(events), "private-")
			expected := []attribute.KeyValue{
				attribute.Int64("buildkit.solve.fly_credential_requests", tc.requests),
				attribute.Bool("buildkit.solve.success", err == nil),
			}
			if tc.code != 0 {
				expected = append(expected,
					attribute.Int("buildkit.push.http_status", tc.code),
					attribute.String("buildkit.push.method", "HEAD"),
					attribute.String("buildkit.push.endpoint", tc.endpoint),
					attribute.String("buildkit.push.resource", tc.resource))
			}
			require.ElementsMatch(t, expected, events[0].Attributes)
		})
	}
}
