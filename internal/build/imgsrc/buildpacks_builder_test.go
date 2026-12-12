package imgsrc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	packclient "github.com/buildpacks/pack/pkg/client"
	dockerclient "github.com/docker/docker/client"
	mobyclient "github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/iostreams"
)

func TestBuildpacksBuilderLifecycleErrors(t *testing.T) {
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.41/info":
			_, _ = io.WriteString(w, "{}")
		case "/v1.41/images/json":
			_, _ = io.WriteString(w, "[]")
		default:
			t.Errorf("unexpected Docker request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer daemon.Close()
	host := "tcp://" + daemon.Listener.Addr().String()
	factory := &dockerClientFactory{
		mode: DockerDaemonTypeLocal,
		buildFn: func(context.Context, *build) (*dockerclient.Client, error) {
			return dockerclient.NewClientWithOpts(dockerclient.WithHost(host), dockerclient.WithVersion("1.41"))
		},
		mobyBuildFn: func(context.Context) (*mobyclient.Client, error) {
			return mobyclient.New(mobyclient.WithHost(host))
		},
	}
	opts := ImageOptions{Builder: "test/builder", WorkingDir: t.TempDir(), Tag: "test/app:deploy"}

	for _, tc := range []struct {
		code     int
		guidance []string
	}{
		{20, []string{"detection", "build context", "builder", "buildpacks", "Dockerfile"}},
		{51, []string{"build phase", "preceding buildpack output"}},
	} {
		cause := fmt.Errorf("failed with status code: %d", tc.code)
		original := fmt.Errorf("executing lifecycle: %w", cause)
		t.Run(original.Error(), func(t *testing.T) {
			builder := &buildpacksBuilder{
				packBuild: func(context.Context, packclient.BuildOptions) error {
					return original
				},
			}
			streams, _, _, _ := iostreams.Test()
			img, _, err := builder.Run(t.Context(), factory, streams, opts, newBuild(0, false))
			require.Nil(t, img)
			require.ErrorIs(t, err, original)
			require.ErrorIs(t, err, cause)
			require.ErrorContains(t, err, original.Error())
			for _, text := range tc.guidance {
				require.ErrorContains(t, err, text)
			}
		})
	}
}

func TestExplainBuildpackErrorPassThrough(t *testing.T) {
	for _, message := range []string{
		"executing lifecycle: failed with status code: 21",
		"executing lifecycle: failed with status code: 200",
		"failed with status code: 51",
		"pulling builder: executing lifecycle: failed with status code: 20",
		"executing lifecycle: container start: connection reset",
	} {
		original := errors.New(message)
		require.Same(t, original, explainBuildpackError(original))
	}
}
