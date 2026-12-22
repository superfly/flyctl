package imgsrc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	dockerclient "github.com/docker/docker/client"
	"github.com/docker/docker/pkg/jsonmessage"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/oklog/ulid/v2"
	"github.com/opencontainers/go-digest"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/iostreams"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

type recoveryFixture struct {
	ref                         name.Tag
	docker                      *dockerclient.Client
	built, prior                v1.Hash
	layer                       v1.Layer
	imageID                     digest.Digest
	pushes, registryCredentials []string
	failures, streamEOFFailures int
	streamErrors                []string
	inspectedID                 string
	expiredCredentialFailures   int
	cancel                      context.CancelFunc
	onPush                      func()
	wrongPush, oldStore, retag  bool
	staleDescriptor             bool
}

func newRecoveryFixture(t *testing.T, label string) *recoveryFixture {
	t.Helper()
	reg := httptest.NewServer(registry.New())
	t.Cleanup(reg.Close)
	host := strings.TrimPrefix(reg.URL, "http://")
	previous := viper.GetString(flyctl.ConfigRegistryHost)
	viper.Set(flyctl.ConfigRegistryHost, host)
	t.Cleanup(func() { viper.Set(flyctl.ConfigRegistryHost, previous) })
	ref, err := name.NewTag(host + "/demo:" + label)
	if err != nil {
		t.Fatal(err)
	}
	built, err := random.Image(128, 1)
	if err != nil {
		t.Fatal(err)
	}
	prior, err := random.Image(128, 1)
	if err != nil {
		t.Fatal(err)
	}
	layers, err := built.Layers()
	require.NoError(t, err)
	f := &recoveryFixture{ref: ref, layer: layers[0]}
	f.built, err = built.Digest()
	if err != nil {
		t.Fatal(err)
	}
	f.prior, err = prior.Digest()
	if err != nil {
		t.Fatal(err)
	}
	configID, err := built.ConfigName()
	require.NoError(t, err)
	f.imageID = digest.Digest(configID.String())
	if err := remote.Write(ref, prior); err != nil {
		t.Fatal(err)
	}
	var staged string
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, path, _ := strings.Cut(r.URL.Path, "/images/")
		switch {
		case r.Method == "GET" && strings.HasSuffix(path, "/json"):
			var desc *v1.Descriptor
			if !f.oldStore {
				mt, err := built.MediaType()
				if err != nil {
					t.Error(err)
					return
				}
				desc = &v1.Descriptor{Digest: f.built, MediaType: mt}
				if f.staleDescriptor {
					desc.Digest = f.prior
				}
			}
			tags := []string{ref.Name()}
			if staged != "" {
				tags = append(tags, ref.Context().Tag(staged).Name())
			}
			id := f.imageID.String()
			if f.inspectedID != "" {
				id = f.inspectedID
			}
			if err := json.NewEncoder(w).Encode(map[string]any{"Id": id, "RepoTags": tags, "Descriptor": desc}); err != nil {
				t.Error(err)
			}
		case r.Method == "POST" && path == f.imageID.String()+"/tag":
			staged = r.URL.Query().Get("tag")
			w.WriteHeader(http.StatusCreated)
		case r.Method == "POST" && path == ref.Context().Name()+"/push":
			tag := r.URL.Query().Get("tag")
			f.pushes = append(f.pushes, tag)
			encoded := r.Header.Get("X-Registry-Auth")
			decoded, err := base64.URLEncoding.DecodeString(encoded)
			if err != nil {
				t.Error(err)
				return
			}
			var auth struct{ Password string }
			if err := json.Unmarshal(decoded, &auth); err != nil {
				t.Error(err)
				return
			}
			f.registryCredentials = append(f.registryCredentials, auth.Password)
			if f.onPush != nil {
				f.onPush()
			}
			if len(f.pushes) <= f.expiredCredentialFailures {
				message := "unauthorized: token expired"
				fmt.Fprintf(w, `{"errorDetail":{"message":%q},"error":%q}`, message, message)
				return
			}
			if len(f.pushes) <= len(f.streamErrors) {
				message := f.streamErrors[len(f.pushes)-1]
				fmt.Fprintf(w, `{"errorDetail":{"message":%q},"error":%q}`, message, message)
				return
			}
			if len(f.pushes) <= f.streamEOFFailures {
				if err := remote.Write(ref.Context().Tag(tag), built); err != nil {
					t.Error(err)
					return
				}
				if f.retag {
					if err := remote.Write(ref.Context().Tag(tag), prior); err != nil {
						t.Error(err)
						return
					}
				}
				if f.cancel != nil {
					f.cancel()
				}
				w.Header().Set("Content-Length", "100")
				fmt.Fprint(w, `{"status":"Pushed"}`)

				return
			}
			if len(f.pushes) <= f.failures {
				message := fmt.Sprintf("unexpected status from HEAD request to https://%s/v2/demo/blobs/%s: 502 Bad Gateway", host, f.built)
				fmt.Fprintf(w, `{"errorDetail":{"message":%q},"error":%q}`, message, message)
				return
			}
			img := built
			if tag != staged && tag != label {
				http.NotFound(w, r)
				return
			}
			if f.wrongPush || (f.retag && tag == label) {
				img = prior
			}
			if err := remote.Write(ref.Context().Tag(tag), img); err != nil {
				t.Error(err)
				w.WriteHeader(500)
				return
			}
			d, err := img.Digest()
			if err != nil {
				t.Error(err)
				return
			}
			fmt.Fprintf(w, `{"aux":{"Tag":%q,"Digest":%q,"Size":1}}`, tag, d.String())
		default:
			t.Errorf("unexpected Docker request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(daemon.Close)
	f.docker, err = dockerclient.NewClientWithOpts(dockerclient.WithHost("tcp://"+daemon.Listener.Addr().String()), dockerclient.WithVersion("1.51"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.docker.Close() })

	return f
}

func (f *recoveryFixture) checkRegistry(t *testing.T, want v1.Hash) {
	t.Helper()
	desc, err := remote.Head(f.ref)
	if err != nil {
		t.Fatal(err)
	}
	if desc.Digest != want {
		t.Errorf("custom tag points to %s, want %s", desc.Digest, want)
	}
}

func TestPushBuiltManifest(t *testing.T) {
	for _, tc := range []struct {
		name              string
		retag, wrong, old bool
	}{
		{"normal", false, false, false}, {"local tag moved", true, false, false}, {"wrong manifest pushed", false, true, false}, {"older image store", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryFixture(t, "custom")
			f.retag, f.wrongPush, f.oldStore = tc.retag, tc.wrong, tc.old
			ios, _, _, _ := iostreams.Test()
			ctx := config.NewContext(t.Context(), &config.Config{Tokens: tokens.Parse("")})
			got, err := pushBuiltManifest(ctx, f.docker, ios, f.ref.Name(), f.imageID.String())
			if tc.wrong || tc.old {
				if err == nil || got != "" {
					t.Fatalf("unexpected recovery: %s, %v", got, err)
				}
				if tc.old && len(f.pushes) != 0 {
					t.Fatal("pushed without a manifest descriptor")
				}
				f.checkRegistry(t, f.prior)

				return
			}
			if err != nil || got.String() != f.built.String() {
				t.Fatalf("recovery returned %s, %v", got, err)
			}
			f.checkRegistry(t, f.built)
		})
	}
}

func TestPushDeploymentImage(t *testing.T) {
	generated := "deployment-" + ulid.Make().String()
	for _, tc := range []struct {
		name, label, custom string
		failures            int
	}{
		{"generated retries once", generated, "", 1}, {"persistent 502", generated, "", 2}, {"custom pins the release", "custom", "custom", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryFixture(t, tc.label)
			f.failures = tc.failures
			f.retag = tc.custom != ""
			ios, _, _, _ := iostreams.Test()
			ctx := config.NewContext(t.Context(), &config.Config{Tokens: tokens.Parse("")})
			di, pushed, err := pushDeploymentImage(ctx, f.docker, ios, ImageOptions{Tag: f.ref.Name(), ImageLabel: tc.custom}, f.imageID.String())
			if tc.custom == "" && !slices.Equal(f.pushes, []string{tc.label, tc.label}) {
				t.Fatalf("pushes = %v", f.pushes)
			}
			if tc.failures == 2 {
				if err == nil {
					t.Fatal("persistent failure reported success")
				}
				return
			}
			if err != nil || pushed.String() != f.built.String() {
				t.Fatalf("push returned %s, %v", pushed, err)
			}
			wantTag, wantDigest := f.ref.Name(), ""
			if tc.custom != "" {
				require.Empty(t, di.ImagePin())
				if len(f.pushes) != 2 || f.pushes[0] != tc.label || !deploymentLabel(f.ref.Context().Tag(f.pushes[1]).Name()) {
					t.Fatalf("pushes = %v", f.pushes)
				}
				wantDigest = f.built.String()
				wantTag += "@" + wantDigest
			} else {
				require.Equal(t, wantTag+"@"+pushed.String(), di.ImagePin())
			}
			if di.Tag != wantTag || di.Digest != wantDigest {
				t.Fatalf("release tag/digest = %q/%q, want %q/%q", di.Tag, di.Digest, wantTag, wantDigest)
			}
			f.checkRegistry(t, f.built)
		})
	}
}

func TestPushDeploymentImageRetriesTruncatedResponse(t *testing.T) {
	generated := "deployment-" + ulid.Make().String()
	for _, tc := range []struct {
		name, label, custom string
		failures            int
		retag, wantErr      bool
		wantPushes          int
	}{
		{"generated tag", generated, "", 1, false, false, 2},
		{"persistent EOF", generated, "", 2, false, true, 2},
		{"mutable tag", "latest", "", 1, false, true, 1},
		{"custom label", "custom", "custom", 1, true, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryFixture(t, tc.label)
			f.streamEOFFailures, f.retag = tc.failures, tc.retag
			ios, _, _, _ := iostreams.Test()
			ctx := config.NewContext(t.Context(), &config.Config{Tokens: tokens.Parse("")})

			di, pushed, err := pushDeploymentImage(ctx, f.docker, ios, ImageOptions{Tag: f.ref.Name(), ImageLabel: tc.custom}, f.imageID.String())
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "unexpected EOF") {
					t.Fatalf("error = %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				wantTag := f.ref.Name()
				if tc.custom != "" {
					wantTag += "@" + f.built.String()
				}
				if pushed.String() != f.built.String() || di.Tag != wantTag {
					t.Fatalf("release image = %#v, pushed = %s", di, pushed)
				}
				f.checkRegistry(t, f.built)
			}
			if len(f.pushes) != tc.wantPushes {
				t.Fatalf("pushes = %v", f.pushes)
			}
		})
	}
}

func TestRegistryPushResponseClosed(t *testing.T) {
	if registryPushResponseClosed(io.EOF) || !registryPushResponseClosed(io.ErrUnexpectedEOF) {
		t.Fatal("typed response closure classification was incorrect")
	}
	if registryPushResponseClosed(errors.New("unexpected EOF")) {
		t.Fatal("matched response closure by error text")
	}
	for _, message := range []string{"EOF", "unexpected EOF"} {
		if !registryPushResponseClosed(&jsonmessage.JSONError{Message: message}) {
			t.Fatalf("Docker-reported %q was not retryable", message)
		}
	}
	if registryPushResponseClosed(&jsonmessage.JSONError{Message: "request failed: EOF"}) {
		t.Fatal("matched a non-exact Docker error message")
	}
}

func TestPushDeploymentImageRetriesExpiredRegistryCredential(t *testing.T) {
	generated := "deployment-" + ulid.Make().String()
	for _, tc := range []struct {
		name, label, custom  string
		failures, wantPushes int
		wantErr              bool
	}{
		{"generated tag", generated, "", 1, 2, false},
		{"persistent expiry", generated, "", 2, 2, true},
		{"custom label", "custom", "custom", 1, 2, false},
		{"mutable tag", "latest", "", 1, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryFixture(t, tc.label)
			f.expiredCredentialFailures = tc.failures
			f.retag = tc.custom != ""
			ios, _, _, _ := iostreams.Test()
			current := tokens.Parse("old")
			ctx := config.NewContext(t.Context(), &config.Config{Tokens: current})
			f.onPush = func() {
				if len(f.pushes) == 1 {
					current.Replace(tokens.Parse("fresh"))
				}
			}

			di, pushed, err := pushDeploymentImage(ctx, f.docker, ios, ImageOptions{Tag: f.ref.Name(), ImageLabel: tc.custom}, f.imageID.String())
			if tc.wantErr && err == nil {
				t.Fatal("persistent or mutable push reported success")
			}
			if !tc.wantErr && err != nil {
				t.Fatal(err)
			}
			if len(f.pushes) != tc.wantPushes {
				t.Fatalf("pushes = %v", f.pushes)
			}
			wantCredentials := []string{"old"}
			if tc.wantPushes == 2 {
				wantCredentials = append(wantCredentials, "fresh")
			}
			if !slices.Equal(f.registryCredentials, wantCredentials) {
				t.Fatalf("registry credentials = %v, want %v", f.registryCredentials, wantCredentials)
			}
			if tc.wantErr {
				return
			}
			wantTag := f.ref.Name()
			if tc.custom != "" {
				wantTag += "@" + f.built.String()
			}
			if pushed.String() != f.built.String() || di.Tag != wantTag {
				t.Fatalf("release image = %#v, pushed = %s", di, pushed)
			}
			f.checkRegistry(t, f.built)
		})
	}
}

func TestRegistryCredentialExpired(t *testing.T) {
	if !registryCredentialExpired(&jsonmessage.JSONError{Message: "unauthorized: token expired"}) {
		t.Fatal("exact token expiry was not retryable")
	}
	for _, err := range []error{
		errors.New("unauthorized: token expired"),
		&jsonmessage.JSONError{Message: "unauthorized: authentication required"},
		&jsonmessage.JSONError{Message: "token expired"},
	} {
		if registryCredentialExpired(err) {
			t.Fatalf("classified %q as an expired registry credential", err)
		}
	}
}

func TestPushDeploymentImageRetriesDockerReportedEOF(t *testing.T) {
	generated := "deployment-" + ulid.Make().String()
	for _, tc := range []struct {
		name, message, label, custom string
		failures, wantPushes         int
		retag, wantErr               bool
	}{
		{"EOF", "EOF", generated, "", 1, 2, false, false},
		{"unexpected EOF", "unexpected EOF", generated, "", 1, 2, false, false},
		{"persistent", "EOF", generated, "", 2, 2, false, true},
		{"mutable tag", "unexpected EOF", "latest", "", 1, 1, false, true},
		{"custom label", "EOF", "custom", "custom", 1, 2, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryFixture(t, tc.label)
			f.retag = tc.retag
			for range tc.failures {
				f.streamErrors = append(f.streamErrors, tc.message)
			}
			ios, _, _, _ := iostreams.Test()
			ctx := config.NewContext(t.Context(), &config.Config{Tokens: tokens.Parse("")})

			di, pushed, err := pushDeploymentImage(ctx, f.docker, ios, ImageOptions{Tag: f.ref.Name(), ImageLabel: tc.custom}, f.imageID.String())
			if tc.wantErr && err == nil {
				t.Fatal("persistent or mutable push reported success")
			}
			if !tc.wantErr && err != nil {
				t.Fatal(err)
			}
			if len(f.pushes) != tc.wantPushes {
				t.Fatalf("pushes = %v, pushed = %s", f.pushes, pushed)
			}
			if tc.wantErr {
				return
			}
			wantTag := f.ref.Name()
			if tc.custom != "" {
				wantTag += "@" + f.built.String()
			}
			if pushed.String() != f.built.String() || di.Tag != wantTag {
				t.Fatalf("release image = %#v, pushed = %s", di, pushed)
			}
			f.checkRegistry(t, f.built)
		})
	}
}

func TestPushDeploymentImageDoesNotRetryAfterCancellation(t *testing.T) {
	f := newRecoveryFixture(t, "deployment-"+ulid.Make().String())
	f.streamEOFFailures = 1
	ios, _, _, _ := iostreams.Test()
	ctx, cancel := context.WithCancel(config.NewContext(t.Context(), &config.Config{Tokens: tokens.Parse("")}))
	f.cancel = cancel

	_, _, err := pushDeploymentImage(ctx, f.docker, ios, ImageOptions{Tag: f.ref.Name()}, f.imageID.String())
	if err == nil {
		t.Fatal("canceled push reported success")
	}
	if len(f.pushes) != 1 {
		t.Fatalf("pushes = %v", f.pushes)
	}
}

func TestRegistryBlobHeaderTimeout(t *testing.T) {
	previous := viper.GetString(flyctl.ConfigRegistryHost)
	viper.Set(flyctl.ConfigRegistryHost, "registry.fly.io")
	t.Cleanup(func() { viper.Set(flyctl.ConfigRegistryHost, previous) })
	const tag = "registry.fly.io/demo:latest"
	head, put := blobTimeoutMessages("registry.fly.io", strings.Repeat("a", 64))
	require.True(t, registryBlobHeaderTimeout(head, tag))
	require.True(t, registryBlobHeaderTimeout(put, tag))
	require.False(t, registryBlobHeaderTimeout(strings.Replace(put, "registry.fly.io", "example.org", 1), "example.org/demo:latest"))
	for _, message := range []string{head, put} {
		for _, pair := range [][2]string{
			{"https:", "http:"}, {"registry.fly.io", "other.example"}, {"registry.fly.io", "user@registry.fly.io"},
			{"/demo/", "/other/"}, {"/blobs/", "/manifests/"}, {"sha256:", "sha256:0"},
			{"timeout awaiting response headers", "i/o timeout"}, {"failed to do request", "other: failed to do request"},
		} {
			require.False(t, registryBlobHeaderTimeout(strings.Replace(message, pair[0], pair[1], 1), tag), pair[1])
		}
		require.False(t, registryBlobHeaderTimeout(message+" trailing", tag))
	}
	for _, pair := range [][2]string{
		{"layer-", "config-"}, {"Put ", "Post "}, {"session", ""}, {"session", "a/b"}, {"session", "%2F"},
		{"digest=", "digest=bad&digest="}, {"digest=", "other="}, {"%3A", "%xx"}, {"%3A", "%3Ab"},
		{"_state=example", "_state=%zz"}, {"_state=example", "_state=example#fragment"},
		{"sha256:aa", "sha256:bb"}, {"sha256%3Aaa", "sha256%3Abb"},
		{"net/http: timeout awaiting response headers", "write tcp 192.0.2.1:41234->192.0.2.2:443: write: broken pipe"},
	} {
		require.False(t, registryBlobHeaderTimeout(strings.Replace(put, pair[0], pair[1], 1), tag), pair[1])
	}
}

func blobTimeoutMessages(host, hex string) (string, string) {
	base := "https://" + host + "/v2/demo/blobs/"
	const suffix = `": net/http: timeout awaiting response headers`
	return `failed to do request: Head "` + base + "sha256:" + hex + suffix,
		`failed commit on ref "layer-sha256:` + hex + `": failed to do request: Put "` + base + "uploads/session?_state=example&digest=sha256%3A" + hex + suffix
}

func TestPushDeploymentImageBlobTimeout(t *testing.T) {
	generated := "deployment-" + ulid.Make().String()
	for _, tc := range []struct {
		name, label, custom string
		wantPushes          int
		wantError           bool
	}{
		{"lookup", generated, "", 2, false},
		{"layer missing", generated, "", 2, false},
		{"layer committed", generated, "", 2, false},
		{"layer committed with retag", "release", "release", 2, false},
		{"retag", "release", "release", 2, false},
		{"explicit deployment label", generated, generated, 2, false},
		{"missing identity", "release", "release", 1, true},
		{"mismatched identity", "release", "release", 1, true},
		{"descriptor for another image", "release", "release", 2, true},
		{"invalid descriptor", "release", "release", 1, true},
		{"repeat", generated, "", 2, true},
		{"then EOF", "release", "release", 2, true},
		{"after EOF", generated, "", 2, true},
		{"then 502", generated, "", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryFixture(t, tc.label)
			f.retag = tc.custom != ""
			blob, err := f.layer.Digest()
			require.NoError(t, err)
			head, put := blobTimeoutMessages(f.ref.RegistryStr(), blob.Hex)
			f.streamErrors = []string{put}
			id := f.imageID.String()
			switch tc.name {
			case "layer committed", "layer committed with retag":
				f.onPush = func() {
					if len(f.pushes) == 1 {
						// Commit just the layer before Docker reports the lost response.
						assert.NoError(t, remote.WriteLayer(f.ref.Context(), f.layer))

						return
					}
					// Check the partial push before the retry can change the registry.
					layer, err := remote.Layer(f.ref.Context().Digest(blob.String()))
					if assert.NoError(t, err) {
						_, err = layer.Size() // HEAD the blob.
						assert.NoError(t, err)
					}
					desc, err := remote.Head(f.ref)
					if assert.NoError(t, err) {
						assert.Equal(t, f.prior, desc.Digest)
					}
				}
			case "lookup":
				f.streamErrors = []string{head}
			case "missing identity":
				id = ""
			case "invalid descriptor":
				f.built = v1.Hash{Algorithm: "sha256", Hex: "abcdef"}
			case "descriptor for another image":
				f.staleDescriptor = true
			case "mismatched identity":
				f.inspectedID = digest.FromString("different").String()
			case "repeat":
				f.streamErrors = []string{put, put}
			case "then EOF":
				f.streamErrors = []string{put, "EOF"}
			case "then 502":
				f.streamErrors = []string{put, "unexpected status from PUT request to https://" + f.ref.RegistryStr() + "/v2/demo/blobs/uploads/session?_state=example: 502"}
			case "after EOF":
				f.streamErrors = []string{"EOF", put}
			}
			ios, _, _, stderr := iostreams.Test()
			ctx := config.NewContext(t.Context(), &config.Config{Tokens: tokens.Parse("")})
			di, pushed, err := pushDeploymentImage(ctx, f.docker, ios, ImageOptions{Tag: f.ref.Name(), ImageLabel: tc.custom}, id)
			require.Len(t, f.pushes, tc.wantPushes)
			require.Equal(t, tc.label, f.pushes[0])
			for _, secret := range []string{"https://", "_state", "digest="} {
				require.NotContains(t, fmt.Sprint(err)+stderr.String(), secret)
			}
			if tc.wantError {
				require.ErrorIs(t, err, ErrRegistryBlobTimeout)
				require.Empty(t, pushed)
				f.checkRegistry(t, f.prior)

				return
			}
			require.NoError(t, err)
			require.Equal(t, f.built.String(), pushed.String())
			if tc.custom == "" {
				require.Equal(t, tc.label, f.pushes[1])
				require.Equal(t, f.ref.Name(), di.String())
			} else {
				require.NotEqual(t, tc.label, f.pushes[1])
				require.Equal(t, f.ref.Name()+"@"+f.built.String(), di.String())
			}
			f.checkRegistry(t, f.built)
		})
	}
}

func TestRejectedBlobTimeoutRedactsUpload(t *testing.T) {
	f := newRecoveryFixture(t, "deployment-"+ulid.Make().String())
	_, put := blobTimeoutMessages(f.ref.RegistryStr(), strings.Repeat("a", 64))
	f.streamErrors = []string{strings.Replace(put, "layer-sha256:aa", "layer-sha256:bb", 1)}
	ios, _, _, stderr := iostreams.Test()
	ctx := config.NewContext(t.Context(), &config.Config{Tokens: tokens.Parse("")})
	_, _, err := pushDeploymentImage(ctx, f.docker, ios, ImageOptions{Tag: f.ref.Name()}, f.imageID.String())
	require.ErrorContains(t, err, "timeout awaiting response headers")
	require.NotErrorIs(t, err, ErrRegistryBlobTimeout)
	require.Len(t, f.pushes, 1)
	require.NotContains(t, err.Error()+stderr.String(), "https://")
	require.NotContains(t, err.Error()+stderr.String(), "_state")
}

func TestPushDeploymentImageLayerWrite(t *testing.T) {
	generated := "deployment-" + ulid.Make().String()
	for _, tc := range []struct {
		name, label, cause, second string
		missingID                  bool
	}{
		{name: "broken pipe", cause: "write: broken pipe"},
		{name: "reset", label: "custom", cause: "write: connection reset by peer"},
		{name: "closed explicit deployment label", label: generated, cause: "use of closed network connection"},
		{name: "no identity", label: "custom", cause: "write: broken pipe", missingID: true},
		{name: "shared budget", cause: "write: broken pipe", second: "EOF"},
		{name: "then timeout", cause: "write: broken pipe", second: "timeout"},
		{name: "second write fails", label: "custom", cause: "write: broken pipe", second: "repeat"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			label := tc.label
			if label == "" {
				label = generated
			}
			f := newRecoveryFixture(t, label)
			f.retag = tc.label != ""
			blob, err := f.layer.Digest()
			require.NoError(t, err)
			message := fmt.Sprintf(`failed to copy: failed to do request: Put "https://%s/v2/demo/blobs/uploads/session?_state=private&digest=sha256%%3A%s": write tcp 192.0.2.1:41234->192.0.2.2:443: %s`, f.ref.RegistryStr(), blob.Hex, tc.cause)
			f.streamErrors = []string{message}
			switch tc.second {
			case "timeout":
				_, put := blobTimeoutMessages(f.ref.RegistryStr(), blob.Hex)
				f.streamErrors = append(f.streamErrors, put)
			case "repeat":
				f.streamErrors = append(f.streamErrors, message)
			case "EOF":
				f.streamErrors = append(f.streamErrors, "EOF")
			}
			id := f.imageID.String()
			wantPushes := 2
			if tc.missingID {
				id = ""
				wantPushes = 1
			}
			ios, _, _, stderr := iostreams.Test()
			ctx := config.NewContext(t.Context(), &config.Config{Tokens: tokens.Parse("")})
			ctx, span := sdktrace.NewTracerProvider().Tracer("test").Start(ctx, "deployment")
			defer span.End()
			di, pushed, err := pushDeploymentImage(ctx, f.docker, ios, ImageOptions{Tag: f.ref.Name(), ImageLabel: tc.label}, id)
			// Ensure each recovery reports the chosen strategy and final result without the upload URL.
			recovery := "retry_tag"
			if tc.missingID {
				recovery = "no_image_identity"
			} else if tc.label != "" {
				recovery = "digest_pinned"
			}
			events := span.(sdktrace.ReadOnlySpan).Events()
			require.NotEmpty(t, events)
			ev := events[len(events)-1]
			require.Equal(t, "registry.push.recovery", ev.Name)
			require.Contains(t, ev.Attributes, attribute.String("registry.push.failure", "layer_write"))
			require.Contains(t, ev.Attributes, attribute.String("registry.push.recovery", recovery))
			require.Contains(t, ev.Attributes, attribute.Bool("registry.push.recovered", tc.second == "" && !tc.missingID))
			diagnostics := fmt.Sprint(ev.Attributes) + stderr.String() + fmt.Sprint(err)
			if strings.Contains(diagnostics, "/blobs/uploads/") || strings.Contains(diagnostics, "private") {
				t.Fatal("leaked upload state")
			}
			if len(f.pushes) != wantPushes || f.pushes[0] != label {
				t.Fatalf("pushes = %v", f.pushes)
			}
			if tc.second != "" || tc.missingID {
				if !errors.Is(err, ErrRegistryLayerWrite) || pushed != "" {
					t.Fatalf("unexpected recovery: %s, %v", pushed, err)
				}
				f.checkRegistry(t, f.prior)
				return
			}
			wantTag := f.ref.Name()
			if tc.label != "" {
				wantTag += "@" + f.built.String()
			} else if f.pushes[1] != label {
				t.Fatalf("changed generated tag: %v", f.pushes)
			}
			if err != nil || pushed.String() != f.built.String() || di.Tag != wantTag {
				t.Fatalf("release = %s, digest = %s, err = %v", di.Tag, pushed, err)
			}
			f.checkRegistry(t, f.built)
		})
	}
}

func TestRegistryLayerWriteFailed(t *testing.T) {
	const host = "registry.fly.io"
	previous := viper.GetString(flyctl.ConfigRegistryHost)
	viper.Set(flyctl.ConfigRegistryHost, host)
	t.Cleanup(func() { viper.Set(flyctl.ConfigRegistryHost, previous) })
	hex := strings.Repeat("a", 64)
	message := fmt.Sprintf(`failed to copy: failed to do request: Put "https://%s/v2/demo/blobs/uploads/session?_state=example&digest=sha256%%3A%s": write tcp [2001:db8::1]:41234->[2001:db8::2]:443: write: broken pipe`, host, hex)
	tag := host + "/demo:custom"
	if !registryLayerWriteFailed(message, tag) {
		t.Fatal("rejected IPv6 write")
	}
	for _, change := range [][2]string{
		{"failed to copy: ", "unauthorized: "}, {"Put ", "Post "}, {"https:", "http:"},
		{host, "other.example"}, {"demo/", "other/"}, {"blobs/uploads", "manifests"},
		{"session?", "?"}, {"session?", "a/b?"}, {"session?", "%2e%2e?"},
		{"digest=", "other="}, {"digest=", "digest=bad&digest="}, {hex, "bad"},
		{hex, hex + "#fragment"}, {"write tcp", "read tcp"}, {"->", " "},
		{":443:", ":65536:"}, {"write: broken pipe", "i/o timeout"}, {"broken pipe", "broken pipe: EOF"},
		{`write tcp [2001:db8::1]:41234->[2001:db8::2]:443: write: broken pipe`, "net/http: timeout awaiting response headers"},
	} {
		if registryLayerWriteFailed(strings.Replace(message, change[0], change[1], 1), tag) {
			t.Errorf("accepted %q instead of %q", change[1], change[0])
		}
	}
	if registryLayerWriteFailed(strings.Replace(message, host, "other.example", 1), "other.example/demo:custom") {
		t.Fatal("matched a non-Fly registry")
	}
}

// Ensure a non-deployment tag blocks a retry despite a known image ID and
// records exactly which registry operation lost its response headers.
func TestRegistryPushTraceIneligibleTag(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	defer otel.SetTracerProvider(previous)
	defer provider.Shutdown(context.Background())
	for _, phase := range []string{"blob_lookup_headers", "layer_commit_headers"} {
		t.Run(phase, func(t *testing.T) {
			recorder.Reset()
			f := newRecoveryFixture(t, "other")
			blob, err := f.layer.Digest()
			require.NoError(t, err)
			head, put := blobTimeoutMessages(f.ref.RegistryStr(), blob.Hex)
			f.streamErrors = []string{put}
			if phase == "blob_lookup_headers" {
				f.streamErrors = []string{head}
			}
			ios, _, _, _ := iostreams.Test()
			ctx := config.NewContext(t.Context(), &config.Config{Tokens: tokens.Parse("")})
			ctx, span := provider.Tracer("test").Start(ctx, "deployment")
			_, _, err = pushDeploymentImage(ctx, f.docker, ios, ImageOptions{Tag: f.ref.Name()}, f.imageID.String())
			span.End()
			require.ErrorIs(t, err, ErrRegistryBlobTimeout)
			require.Len(t, f.pushes, 1)
			events := span.(sdktrace.ReadOnlySpan).Events()
			require.NotEmpty(t, events)
			require.Contains(t, events[len(events)-1].Attributes, attribute.String("registry.push.recovery", "tag_ineligible"))
			for _, child := range recorder.Ended() {
				if child.Name() == "push_image_to_registry" {
					require.Contains(t, child.Attributes(), attribute.String("registry.push.failure_phase", phase))
					return
				}
			}
			t.Fatal("missing push span")
		})
	}
}
