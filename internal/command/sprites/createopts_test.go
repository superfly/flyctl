package sprites

import (
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/flyerr"
)

func TestCreateWithImageServicesAndAccess(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
		}

		writeJSONResponse(w, map[string]any{"name": "dev"})
	})

	e := newEnv(t, newCreate(), "dev",
		"--image", "ghcr.io/acme/app:1.2.3", "--image-auth", "dXNlcjp0b2tlbg==",
		"--init", "systemd", "--no-start",
		"--service", "web:3000", "--service", "db:5432:tcp",
		"--required-label", "team:web", "--required-label", " team:web ",
		"--external-group-id", "grp-1")
	require.NoError(t, runCreate(e.ctx, testSession(api)))

	assert.Equal(t, []string{"POST /v1/sprites", "GET /v1/sprites/dev"}, api.requests)
	assert.JSONEq(t, `{
		"name": "dev",
		"start": false,
		"config": {"image_url": "ghcr.io/acme/app:1.2.3", "image_auth": "dXNlcjp0b2tlbg==", "init": "systemd"},
		"services": {
			"web": {"endpoint": {"port": 3000, "protocol": "http"}},
			"db": {"endpoint": {"port": 5432, "protocol": "tcp"}}
		},
		"access_policy": {"required_labels": ["team:web"]},
		"external_group_id": "grp-1"
	}`, api.bodies[0])
	assert.Contains(t, e.errOut.String(), "not started. Start it with: fly sprites start dev")
	assert.NotContains(t, e.out.String(), "not started", "the hint goes to stderr, like the skipped-console one")
}

func TestCreateWithImageAndResources(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		writeJSONResponse(w, map[string]any{"name": "dev"})
	})

	e := newEnv(t, newCreate(), "dev", "--image", "ubuntu@sha256:abc", "--max-cpus", "2")
	require.NoError(t, runCreate(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"name":"dev","config":{"image_url":"ubuntu@sha256:abc","max_cpus":2}}`, api.bodies[0])
}

func TestCreateOptionValidation(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--image", "ubuntu"}, `invalid --image "ubuntu": the image needs an explicit tag other than "latest", or a digest`},
		{[]string{"--image", "ubuntu:latest"}, `invalid --image "ubuntu:latest"`},
		{[]string{"--image", "localhost:5000/app"}, `invalid --image "localhost:5000/app"`},
		{[]string{"--image-auth", "abc"}, "need --image"},
		{[]string{"--image", "ubuntu:24.04", "--image-auth", "abc", "--image-auth-from-docker"}, "cannot be combined"},
		{[]string{"--init", "openrc"}, `invalid --init "openrc"`},
		{[]string{"--service", "web"}, "must be NAME:PORT"},
		{[]string{"--service", "web:http"}, "the port must be a number"},
		{[]string{"--service", "web:70000"}, "the port must be a number"},
		{[]string{"--service", "web:80:udp"}, `the protocol must be "http" or "tcp"`},
		{[]string{"--service", ":80"}, "the name is empty"},
		{[]string{"--service", "web:80", "--service", "web:81"}, "declared twice"},
		{[]string{"--external-group-id", " "}, "must not be empty"},
	} {
		e := newEnv(t, newCreate(), append([]string{"dev"}, tc.args...)...)
		require.ErrorContains(t, runCreate(e.ctx, &session{}), tc.want, tc.args)
	}

	for _, ok := range []string{"ubuntu:24.04", "ghcr.io/a/b:1", "localhost:5000/app:v1", "app@sha256:abc"} {
		assert.NoError(t, validateImageRef(ok), ok)
	}
}

func TestImageRegistry(t *testing.T) {
	for ref, want := range map[string]string{
		"ubuntu:24.04":            "registry-1.docker.io",
		"acme/app:1":              "registry-1.docker.io",
		"ghcr.io/acme/app:1":      "ghcr.io",
		"Registry.Example:5000/a": "registry.example:5000",
		"localhost/app:1":         "localhost",
		"docker.io/acme/app:1":    "registry-1.docker.io",
		"index.docker.io/a/b:1":   "registry-1.docker.io",
		"Docker.IO/library/u:1":   "registry-1.docker.io",
	} {
		assert.Equal(t, want, imageRegistry(ref), ref)
	}
}

func TestDockerImageAuth(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", dir)

	write := func(config string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(config), 0o600))
	}

	var asked []string
	helperReply := `{"Username":"bob","Secret":"s3cret"}`
	prev := runCredentialHelper
	runCredentialHelper = func(helper, server string) ([]byte, error) {
		asked = append(asked, helper+" "+server)
		if helperReply == "" {
			return nil, errors.New("credentials not found")
		}

		return []byte(helperReply), nil
	}
	t.Cleanup(func() { runCredentialHelper = prev })

	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

	// An auths entry, under the scheme-prefixed key.
	write(`{"auths":{"https://ghcr.io":{"auth":"Z2g6dG9r"}}}`)
	auth, err := dockerImageAuth("ghcr.io/acme/app:1")
	require.NoError(t, err)
	assert.Equal(t, "Z2g6dG9r", auth)

	// Docker Hub's entry is under its v1 URL.
	write(`{"auths":{"https://index.docker.io/v1/":{"username":"u","password":"p"}}}`)
	auth, err = dockerImageAuth("acme/app:1")
	require.NoError(t, err)
	assert.Equal(t, b64("u:p"), auth)

	// The same entry serves an image that names docker.io outright.
	auth, err = dockerImageAuth("docker.io/acme/app:1")
	require.NoError(t, err)
	assert.Equal(t, b64("u:p"), auth)

	// The credential store, asked with the Hub's key.
	write(`{"auths":{},"credsStore":"desktop"}`)
	auth, err = dockerImageAuth("ubuntu:24.04")
	require.NoError(t, err)
	assert.Equal(t, b64("bob:s3cret"), auth)
	assert.Equal(t, []string{"desktop https://index.docker.io/v1/"}, asked)

	// A registry's own helper wins over an entry and the store.
	asked = nil
	write(`{"auths":{"ghcr.io":{"auth":"stale"}},"credsStore":"desktop","credHelpers":{"ghcr.io":"gh"}}`)
	auth, err = dockerImageAuth("ghcr.io/acme/app:1")
	require.NoError(t, err)
	assert.Equal(t, b64("bob:s3cret"), auth)
	assert.Equal(t, []string{"gh ghcr.io"}, asked)

	// Nothing for the registry.
	write(`{"auths":{"ghcr.io":{"auth":"x"}}}`)
	_, err = dockerImageAuth("quay.io/a/b:1")
	require.ErrorContains(t, err, "has no credentials for quay.io; run 'docker login quay.io' or pass --image-auth")

	helperReply = ""
	write(`{"credsStore":"desktop"}`)
	_, err = dockerImageAuth("quay.io/a/b:1")
	require.ErrorContains(t, err, "failed to get credentials for quay.io from docker-credential-desktop: credentials not found")

	helperReply = `{"Username":"<token>","Secret":"refresh"}`
	_, err = dockerImageAuth("quay.io/a/b:1")
	require.ErrorContains(t, err, "only an identity token")
}

func TestCreateImageAuthFromDocker(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		writeJSONResponse(w, map[string]any{"name": "dev"})
	})

	e := newEnv(t, newCreate(), "dev", "--image", "ghcr.io/acme/app:1", "--image-auth-from-docker")

	dir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"auths":{"ghcr.io":{"auth":"Z2g6dG9r"}}}`), 0o600))

	require.NoError(t, runCreate(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"name":"dev","config":{"image_url":"ghcr.io/acme/app:1","image_auth":"Z2g6dG9r"}}`, api.bodies[0])
}

func TestConfigUpdateAccessAndServiceURLs(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		ndjsonReply(w, `{"type":"sprite","name":"dev","config":{"max_cpus":2}}`)
	}))

	e := newEnv(t, newConfigUpdate(), "dev",
		"--required-label", "team:web", "--external-group-id", "grp-1",
		"--public-service", "docs", "--private-service", "admin", "--url-auth", "sprite")
	require.NoError(t, runConfigUpdate(e.ctx, testSession(api)))

	// The access policy goes with the Sprites 2 fields, the URLs with the
	// other settings.
	assert.Equal(t, []string{"GET /v1/sprites/dev", "PUT /v1/sprites/dev", "PUT /v1/sprites/dev"}, api.requests)
	assert.JSONEq(t, `{"access_policy":{"required_labels":["team:web"]},"external_group_id":"grp-1"}`, api.bodies[1])
	assert.JSONEq(t, `{"url_settings":{"auth":"sprite","services":{"docs":{"auth":"public"},"admin":{"auth":"sprite"}}}}`, api.bodies[2])
	assert.Equal(t, "Updated dev\n", e.out.String())
}

func TestConfigUpdateClearRequiredLabels(t *testing.T) {
	api := newFakeAPI(t, withBackend("sprites_2", func(w http.ResponseWriter, r *http.Request) {
		ndjsonReply(w, `{"type":"sprite","name":"dev","config":{}}`)
	}))

	e := newEnv(t, newConfigUpdate(), "dev", "--clear-required-labels")
	require.NoError(t, runConfigUpdate(e.ctx, testSession(api)))
	assert.JSONEq(t, `{"access_policy":{"required_labels":[]}}`, api.bodies[1])
}

func TestConfigUpdateAccessValidation(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--required-label", "a", "--clear-required-labels"}, "cannot be combined"},
		{[]string{"--public-service", "http"}, `the "http" service's URL is the sprite's: set it with --url-auth`},
		{[]string{"--public-service", "docs", "--private-service", "docs"}, "service docs cannot be both public and private"},
		{[]string{"--private-service", " "}, "the service name is empty"},
	} {
		e := newEnv(t, newConfigUpdate(), append([]string{"dev"}, tc.args...)...)
		require.ErrorContains(t, runConfigUpdate(e.ctx, &session{}), tc.want, tc.args)
	}
}

func TestConfigShowResourcesAndAccess(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, map[string]any{
			"name":              "dev",
			"labels":            []string{"env:dev"},
			"external_group_id": "grp-1",
			"access_policy":     map[string]any{"required_labels": []string{"team:web"}},
			"url_settings": map[string]any{
				"auth": "public", "private_access": "admins",
				"services": map[string]any{"web": map[string]any{"auth": "public"}, "admin": map[string]any{"auth": "sprite"}},
			},
			"config": map[string]any{
				"max_cpus": 4, "max_ram_gb": 8.0, "max_disk_gb": 50.5, "ephemeral_disk": false,
				"idle_timeout_ms": 90000, "init": "systemd", "image_url": "ubuntu:24.04",
			},
		})
	})

	e := newEnv(t, newConfig(), "dev")
	require.NoError(t, runConfigShow(e.ctx, testSession(api)))
	assert.Equal(t, `url-auth:          public
private-access:    admins
service-url-auth:  admin=sprite, web=public
labels:            env:dev
required-labels:   team:web
external-group-id: grp-1
max-cpus:          4
max-ram-gb:        8
max-disk-gb:       50.5
ephemeral-disk:    false
auto-idle:         (default)
idle-timeout:      1m30s
init:              systemd
image:             ubuntu:24.04
`, e.out.String())

	e = newEnv(t, newConfig(), "dev", "--json")
	require.NoError(t, runConfigShow(e.ctx, testSession(api)))
	assert.JSONEq(t, `{
		"sprite": "dev", "url_auth": "public", "private_access": "admins",
		"service_url_auth": {"web": "public", "admin": "sprite"},
		"labels": ["env:dev"], "required_labels": ["team:web"], "external_group_id": "grp-1",
		"resources": {"max_cpus": 4, "max_ram_gb": 8, "max_disk_gb": 50.5, "ephemeral_disk": false,
			"idle_timeout_ms": 90000, "init": "systemd", "image_url": "ubuntu:24.04"}
	}`, e.out.String())
}

func TestConfigShowWarmWhenIdle(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, map[string]any{"name": "dev", "config": map[string]any{"auto_idle": "warm"}})
	})

	e := newEnv(t, newConfig(), "dev")
	require.NoError(t, runConfigShow(e.ctx, testSession(api)))
	assert.Contains(t, e.out.String(), "auto-idle:         warm\n")

	e = newEnv(t, newConfig(), "dev", "--json")
	require.NoError(t, runConfigShow(e.ctx, testSession(api)))
	assert.Contains(t, e.out.String(), `"auto_idle": "warm"`)
}

// A create the API never answers fails after createTimeout, saying the
// sprite may exist, rather than hanging.
func TestCreateTimesOut(t *testing.T) {
	original := createTimeout
	createTimeout = 50 * time.Millisecond
	t.Cleanup(func() { createTimeout = original })

	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})

	e := newEnv(t, newCreate(), "dev", "--no-start")
	err := runCreate(e.ctx, testSession(api))

	require.ErrorContains(t, err, "the Sprites API did not reply within 50ms")
	assert.Contains(t, flyerr.GetErrorSuggestion(err), "fly sprites list --prefix dev --org acme")
}
