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
	dockerclient "github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flyerr"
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
			return dockerclient.New(dockerclient.WithHost(host), dockerclient.WithAPIVersion("1.41"))
		},
	}
	opts := ImageOptions{Builder: "test/builder", WorkingDir: t.TempDir(), Tag: "test/app:deploy"}

	eof := fmt.Errorf("executing lifecycle: %w", io.ErrUnexpectedEOF)
	for _, tc := range []struct {
		name    string
		mode    DockerDaemonType
		trial   bool
		managed bool
		cancel  bool
		want    string
	}{
		{name: "trial builder", mode: DockerDaemonTypeRemote, trial: true, want: "--local-only"},
		{name: "pool disabled by config", mode: DockerDaemonTypeRemote | DockerDaemonTypeManaged, trial: true, want: "--local-only --builder-pool=false"},
		{name: "no active trial", mode: DockerDaemonTypeRemote},
		{name: "local", mode: DockerDaemonTypeLocal, trial: true},
		{name: "managed", mode: DockerDaemonTypeRemote | DockerDaemonTypeManaged, trial: true, managed: true},
		{name: "canceled", mode: DockerDaemonTypeRemote, trial: true, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(config.NewContext(t.Context(), &config.Config{}))
			defer cancel()
			f := *factory
			f.mode, f.remote = tc.mode, tc.mode.AllowRemote()
			f.trialBuilder, f.usedManagedBuilder = tc.trial, tc.managed
			b := newBuild(0, false)
			b.SetBuilderMetaPart1(remoteBuilderType, "fly-builder-test", "machine")
			builder := &buildpacksBuilder{packBuild: func(context.Context, packclient.BuildOptions) error {
				if tc.cancel {
					cancel()
				}

				return eof
			}}
			streams, _, _, _ := iostreams.Test()
			_, _, err := builder.Run(ctx, &f, streams, opts, b)
			require.ErrorIs(t, err, eof)
			require.EqualError(t, err, eof.Error())
			hint := flyerr.GetErrorSuggestion(err)
			if tc.want == "" {
				require.Empty(t, hint)

				return
			}
			require.IsType(t, eof, err, "keep Pack's wrapper type on the deploy trace")
			for _, text := range []string{"may have", "5 minutes", "fly logs -a fly-builder-test --no-tail", "Trial machine stopping", "Docker", "Linux containers", tc.want, "--remote-only"} {
				require.Contains(t, hint, text)
			}
		})
	}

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
	eof := fmt.Errorf("executing lifecycle: %w", io.ErrUnexpectedEOF)
	for _, err := range []error{
		errors.New(eof.Error()),
		fmt.Errorf("pulling builder: %w", io.ErrUnexpectedEOF),
		fmt.Errorf("executing lifecycle: %w", io.ErrClosedPipe),
		flyerr.WithSuggestion(eof, "existing advice"),
	} {
		require.Equal(t, err, explainBuildpackError(err, "fly-builder-test", DockerDaemonTypeRemote))
	}
	for _, message := range []string{
		"executing lifecycle: failed with status code: 21",
		"executing lifecycle: failed with status code: 200",
		"failed with status code: 51",
		"pulling builder: executing lifecycle: failed with status code: 20",
		"executing lifecycle: container start: connection reset",
	} {
		original := errors.New(message)
		require.Same(t, original, explainBuildpackError(original, "fly-builder-test", DockerDaemonTypeRemote))
	}
}
