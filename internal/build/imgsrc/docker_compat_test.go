package imgsrc

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/iostreams"
)

func TestDockerDaemonNegotiation(t *testing.T) {
	for _, tc := range []struct{ name, advertised, override, version, want string }{
		{name: "Docker 24", advertised: "1.43", want: "1.43"},
		{name: "explicit older API", advertised: "1.43", override: "1.41", want: "1.41"},
		{name: "proxy strips API version", version: "1.43", want: "1.43"},
		{name: "newer daemon behind proxy", version: "1.51", want: "1.51"},
		{name: "proxy blocks version lookup", version: "blocked", want: "1.40"},
		{name: "explicit API through proxy", override: "1.43", want: "1.43"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const tag = "example.test/app:build"
			manifest := digest.FromString("manifest")
			var lookups atomic.Int32
			daemon := httptest.NewServer(http.StripPrefix("/docker", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/_ping":
					if tc.advertised != "" {
						w.Header().Set("API-Version", tc.advertised)
					}
					w.Header().Set("Builder-Version", "2")
				case "/version":
					lookups.Add(1)
					assert.Equal(t, http.MethodGet, r.Method)
					if tc.version == "blocked" {
						http.Error(w, "not allowed", http.StatusForbidden)

						return
					}
					fmt.Fprintf(w, `{"ApiVersion":%q}`, tc.version)
				case "/v" + tc.want + "/images/json":
					fmt.Fprintf(w, `[{"Id":"sha256:local","RepoTags":[%q]}]`, tag)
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
			})))
			defer daemon.Close()
			t.Setenv("DOCKER_HOST", "tcp://"+daemon.Listener.Addr().String()+"/docker")
			t.Setenv("DOCKER_API_VERSION", tc.override)
			for _, key := range []string{"DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH", "DOCKER_BUILDKIT", "FLY_DEV_PLATFORM", "DOCKER_HUB_USERNAME", "DOCKER_HUB_PASSWORD"} {
				t.Setenv(key, "")
			}
			docker, err := NewLocalDockerClient()
			require.NoError(t, err)
			defer docker.Close()
			img, err := findImageWithDocker(t.Context(), docker, tag)
			require.NoError(t, err)
			require.NotNil(t, img)
			require.Equal(t, "sha256:local", img.ID)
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
			if tc.version != "" {
				require.EqualValues(t, 1, lookups.Load())
			} else {
				require.Zero(t, lookups.Load())
			}
		})
	}
}
