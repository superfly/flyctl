package imgsrc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	dockerclient "github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/tracing"
	"go.opentelemetry.io/otel/attribute"
)

// Ensure waiting for a daemon records one summary instead of a span per ping,
// and that other pings from the same client are still traced.
func TestWaitForDaemonPingTrace(t *testing.T) {
	const failures = 2

	for _, tc := range []struct {
		name      string
		interrupt bool
	}{
		{"daemon becomes ready", false},
		{"wait is interrupted", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := recordBuilderSpans(t)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()

			// Moby follows a failed HEAD with a GET. Count the GETs, so that
			// each failed ping counts once.
			var failed atomic.Int32
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/_ping" {
					t.Errorf("unexpected daemon request %s", r.URL.Path)
				}
				if failed.Load() < failures {
					if r.Method == http.MethodGet {
						failed.Add(1)
					}
					http.Error(w, "starting", http.StatusServiceUnavailable)

					return
				}
				if tc.interrupt {
					cancel()
					http.Error(w, "starting", http.StatusServiceUnavailable)

					return
				}
				w.Header().Set("API-Version", "1.47")
			}))
			defer daemon.Close()

			docker, err := newDockerClient(dockerclient.WithHost("tcp://" + daemon.Listener.Addr().String()))
			require.NoError(t, err)
			defer docker.Close()

			ctx, span := tracing.GetTracer().Start(ctx, "build_remote_docker_client")
			up, err := waitForDaemon(ctx, docker)
			require.Equal(t, !tc.interrupt, up)
			require.Empty(t, recorder.Ended())
			if tc.interrupt {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, err)
				_, err = docker.Ping(ctx, dockerclient.PingOptions{})
				require.NoError(t, err)
				require.Len(t, recorder.Ended(), 1)
				require.Equal(t, "HEAD /_ping", recorder.Ended()[0].Name())
			}
			span.End()

			attrs := map[attribute.Key]attribute.Value{}
			for _, a := range builderSpan(t, recorder, "build_remote_docker_client").Attributes() {
				attrs[a.Key] = a.Value
			}
			require.EqualValues(t, failures, attrs["docker.ping.failed_count"].AsInt64())
			require.Greater(t, attrs["docker.ping.count"].AsInt64(), int64(failures))
			require.Equal(t, "other", attrs["docker.ping.last_error_kind"].AsString())
			require.EqualValues(t, http.StatusServiceUnavailable, attrs["docker.ping.last_error_status_code"].AsInt64())
		})
	}
}
