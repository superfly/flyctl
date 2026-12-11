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
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/iostreams"
)

type recoveryFixture struct {
	ref                         name.Tag
	docker                      *dockerclient.Client
	built, prior                v1.Hash
	imageID                     digest.Digest
	pushes, registryCredentials []string
	failures, streamEOFFailures int
	reportedEOFFailures         int
	reportedEOFMessage          string
	expiredCredentialFailures   int
	cancel                      context.CancelFunc
	onPush                      func()
	wrongPush, oldStore, retag  bool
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
	f := &recoveryFixture{ref: ref}
	f.built, err = built.Digest()
	if err != nil {
		t.Fatal(err)
	}
	f.prior, err = prior.Digest()
	if err != nil {
		t.Fatal(err)
	}
	f.imageID = digest.FromString("local image config")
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
			}
			tags := []string{ref.Name()}
			if staged != "" {
				tags = append(tags, ref.Context().Tag(staged).Name())
			}
			if err := json.NewEncoder(w).Encode(map[string]any{"Id": f.imageID.String(), "RepoTags": tags, "Descriptor": desc}); err != nil {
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
			if len(f.pushes) <= f.reportedEOFFailures {
				fmt.Fprintf(w, `{"errorDetail":{"message":%q},"error":%q}`, f.reportedEOFMessage, f.reportedEOFMessage)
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
				if len(f.pushes) != 2 || f.pushes[0] != tc.label || !deploymentLabel(f.ref.Context().Tag(f.pushes[1]).Name()) {
					t.Fatalf("pushes = %v", f.pushes)
				}
				wantDigest = f.built.String()
				wantTag += "@" + wantDigest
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
			f.reportedEOFFailures, f.reportedEOFMessage, f.retag = tc.failures, tc.message, tc.retag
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
