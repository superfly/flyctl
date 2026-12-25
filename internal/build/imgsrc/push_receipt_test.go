package imgsrc

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	dockerclient "github.com/moby/moby/client"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/iostreams"
)

func TestPushToFlyWithDigestReadsPushReceipt(t *testing.T) {
	manifest := digest.FromString("manifest")
	status := fmt.Sprintf(`{"status":"build: digest: %s size: 523"}`, manifest)
	aux := fmt.Sprintf(`{"aux":{"Tag":"build","Digest":%q,"Size":523}}`, manifest)
	other := strings.Replace(status, manifest.String(), digest.FromString("other").String(), 1)
	for _, tc := range []struct {
		name    string
		stream  string
		want    digest.Digest
		wantErr bool
	}{
		{"structured receipt", aux, manifest, false},
		{"other tag", strings.Replace(aux, "build", "other", 1), "", false},
		{"unrelated aux", fmt.Sprintf(`{"aux":{"manifestPushedInsteadOfIndex":true,"originalIndex":{"digest":%q}}}`, manifest), "", false},
		{"containerd status", status, manifest, false},
		{"both receipts", status + "\n" + aux, manifest, false},
		{"conflicting receipts", other + aux, "", false},
		{"conflicting statuses", status + other + status, "", false},
		{"similar tag", strings.Replace(status, "build", "rebuild", 1), "", false},
		{"layer progress", strings.Replace(status, "{", `{"id":"layer",`, 1), "", false},
		{"legacy progress", strings.Replace(status, "{", `{"progress":"pushing",`, 1), "", false},
		{"progress detail", strings.Replace(status, "{", `{"progressDetail":{"current":1},`, 1), "", false},
		{"malformed receipt size", strings.Replace(aux, "523", `"invalid"`, 1), "", false},
		{"trailing text", strings.Replace(status, "523", "523 extra", 1), "", false},
		{"invalid size", strings.Replace(status, "523", "-1", 1), "", false},
		{"invalid digest", strings.Replace(status, manifest.String(), "sha256:abcd", 1), "", false},
		{"daemon error", status + `{"errorDetail":{"message":"push failed"}}`, "", true},
		{"truncated response", status + `{"status":`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.True(t, strings.HasSuffix(r.URL.Path, "/images/registry.fly.io/app/push"), r.URL.Path)
				fmt.Fprintln(w, tc.stream)
			}))
			defer daemon.Close()

			docker, err := dockerclient.New(dockerclient.WithHost("tcp://"+daemon.Listener.Addr().String()), dockerclient.WithAPIVersion("1.41"))
			require.NoError(t, err)
			defer docker.Close()

			ios, _, _, _ := iostreams.Test()
			ctx := config.NewContext(context.Background(), &config.Config{Tokens: tokens.Parse("")})

			const tag = "registry.fly.io/app:build"
			img, got, err := pushDeploymentImage(ctx, docker, ios, ImageOptions{Tag: tag}, "local-id")
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, got)
			require.Equal(t, tag, img.String())
			if tc.want == "" {
				require.Empty(t, img.ImagePin())
			} else {
				require.Equal(t, tag+"@"+tc.want.String(), img.ImagePin())
			}
		})
	}
}
