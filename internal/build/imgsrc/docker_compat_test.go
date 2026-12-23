package imgsrc

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/iostreams"
)

func TestDockerDaemonNegotiation(t *testing.T) {
	for _, tc := range []struct{ name, override, want string }{
		{"Docker 24", "", "1.43"},
		{"explicit older API", "1.41", "1.41"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const tag = "example.test/app:build"
			manifest := digest.FromString("manifest")
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/_ping":
					w.Header().Set("API-Version", "1.43")
					w.Header().Set("Builder-Version", "2")
				case "/v" + tc.want + "/build":
					assert.Equal(t, "linux/amd64", r.URL.Query().Get("platform"))
					assert.Equal(t, tag, r.URL.Query().Get("t"))
					auth, err := base64.URLEncoding.DecodeString(r.Header.Get("X-Registry-Config"))
					assert.NoError(t, err)
					assert.Contains(t, string(auth), "test-token")
					body, err := io.ReadAll(r.Body)
					assert.NoError(t, err)
					assert.Equal(t, "context", string(body))
					fmt.Fprintln(w, `{"stream":"building\n"}`)
					fmt.Fprintln(w, `{"aux":{"ID":"sha256:built"}}`)
				case "/v" + tc.want + "/images/example.test/app/push":
					assert.Equal(t, "build", r.URL.Query().Get("tag"))
					assert.Equal(t, flyRegistryAuth("test-token"), r.Header.Get("X-Registry-Auth"))
					fmt.Fprintln(w, `{"status":"Pushed"}`)
					fmt.Fprintf(w, `{"aux":{"Tag":"build","Digest":%q}}`, manifest)
				default:
					t.Errorf("unexpected daemon request %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer daemon.Close()
			t.Setenv("DOCKER_HOST", "tcp://"+daemon.Listener.Addr().String())
			t.Setenv("DOCKER_API_VERSION", tc.override)
			for _, key := range []string{"DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH", "DOCKER_BUILDKIT", "FLY_DEV_PLATFORM", "DOCKER_HUB_USERNAME", "DOCKER_HUB_PASSWORD"} {
				t.Setenv(key, "")
			}
			docker, err := NewLocalDockerClient()
			require.NoError(t, err)
			defer docker.Close()
			enabled, err := buildkitEnabled(docker)
			require.NoError(t, err)
			require.True(t, enabled)
			ctx := config.NewContext(t.Context(), &config.Config{Tokens: tokens.Parse("test-token")})
			streams, _, _, progress := iostreams.Test()
			id, err := runClassicBuild(ctx, streams, docker, io.NopCloser(strings.NewReader("context")), ImageOptions{Tag: tag}, "Dockerfile", nil)
			require.NoError(t, err)
			require.Equal(t, "sha256:built", id)
			require.Contains(t, progress.String(), "building")
			got, err := pushToFlyWithDigest(ctx, docker, streams, tag)
			require.NoError(t, err)
			require.Equal(t, manifest, got)
			require.Contains(t, progress.String(), "Pushed")
		})
	}
}
