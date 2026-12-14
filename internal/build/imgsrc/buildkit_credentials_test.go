package imgsrc

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/moby/buildkit/session/auth"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/flyctl"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type tokenEndpoint func(*http.Request) *http.Response

func (f tokenEndpoint) RoundTrip(r *http.Request) (*http.Response, error) {
	res := f(r)
	res.Request = r
	return res, nil
}

func ghcrRequest() *auth.FetchTokenRequest {
	return &auth.FetchTokenRequest{
		Host: "ghcr.io", Realm: "https://ghcr.io/token", Service: "ghcr.io",
		Scopes: []string{"repository:org/base:pull"},
	}
}

func TestBuildkitGHCRToken(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", dir)
	t.Setenv("FLY_BUILD_DOCKER_AUTH", "ghcr.io")
	provider := newBuildkitAuthProvider(nil)
	authority, err := provider.GetTokenAuthority(t.Context(), &auth.GetTokenAuthorityRequest{Host: "ghcr.io"})
	require.NoError(t, err)
	require.Len(t, authority.PublicKey, 32)
	creds, err := provider.Credentials(t.Context(), &auth.CredentialsRequest{Host: "ghcr.io"})
	require.Error(t, err)
	require.Nil(t, creds)

	var calls int
	provider.ghcrClient.Transport = tokenEndpoint(func(r *http.Request) *http.Response {
		calls++
		require.Equal(t, "https://ghcr.io/token", r.URL.Scheme+"://"+r.URL.Host+r.URL.Path)
		require.Equal(t, "ghcr.io", r.URL.Query().Get("service"))
		require.Equal(t, ghcrRequest().Scopes, r.URL.Query()["scope"])
		w := httptest.NewRecorder()
		switch calls {
		case 1:
			require.Empty(t, r.Header.Get("Authorization"))
		case 2:
			user, password, ok := r.BasicAuth()
			require.True(t, ok)
			require.Equal(t, "reader", user)
			require.Equal(t, "synthetic-password", password)
		case 3:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.WriteString("synthetic-password")
		case 4:
			http.Redirect(w, r, "https://other.ghcr.io/token", http.StatusTemporaryRedirect)
		default:
			t.Fatal("unexpected retry or redirect")
		}
		_, _ = w.WriteString(`{"token":"synthetic-pull","expires_in":120}`)

		return w.Result()
	})
	fetch := func() (*auth.FetchTokenResponse, error) {
		return provider.FetchToken(t.Context(), ghcrRequest())
	}
	anon, err := fetch()
	require.NoError(t, err)
	require.Equal(t, "synthetic-pull", anon.Token)

	login := base64.StdEncoding.EncodeToString([]byte("reader:synthetic-password"))
	config := `{"credsStore":"unavailable","credHelpers":{"ghcr.io":""},"auths":{"ghcr.io":{"auth":"` + login + `"},"other.example":{"auth":"malformed"}}}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(config), 0600))
	token, err := fetch()
	require.NoError(t, err)
	require.Equal(t, "synthetic-pull", token.Token)
	require.EqualValues(t, 120, token.ExpiresIn)
	_, err = fetch()
	require.ErrorContains(t, err, "401")
	require.NotContains(t, err.Error(), "synthetic")
	_, err = fetch()
	require.Error(t, err)
	require.Equal(t, 4, calls)
}

func TestBuildkitGHCRRejectsDelegatedLogin(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", dir)
	t.Setenv("FLY_BUILD_DOCKER_AUTH", "ghcr.io")

	const password = "synthetic-password"
	login := base64.StdEncoding.EncodeToString([]byte("reader:" + password))
	config := `{"auths":{"ghcr.io":{"auth":"` + login + `"}}}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(config), 0600))

	provider := newBuildkitAuthProvider(nil)
	provider.ghcrClient.Transport = tokenEndpoint(func(r *http.Request) *http.Response {
		user, gotPassword, ok := r.BasicAuth()
		require.True(t, ok)
		require.Equal(t, "reader", user)
		require.Equal(t, password, gotPassword)

		w := httptest.NewRecorder()
		_, _ = w.WriteString(`{"token":"` + base64.StdEncoding.EncodeToString([]byte(password)) + `"}`)

		return w.Result()
	})

	token, err := provider.FetchToken(t.Context(), ghcrRequest())
	require.ErrorContains(t, err, "instead of a scoped pull token")
	require.Nil(t, token)
}

func TestTokenDelegatesSecret(t *testing.T) {
	const secret = "synthetic-secret"
	for name, token := range map[string]string{
		"literal":      secret,
		"standard":     base64.StdEncoding.EncodeToString([]byte(secret)),
		"standard raw": base64.RawStdEncoding.EncodeToString([]byte(secret)),
		"url":          base64.URLEncoding.EncodeToString([]byte(secret)),
		"url raw":      base64.RawURLEncoding.EncodeToString([]byte(secret)),
	} {
		t.Run(name, func(t *testing.T) {
			require.True(t, tokenDelegatesSecret(token, secret))
		})
	}
	require.False(t, tokenDelegatesSecret("synthetic-pull-token", secret))
	require.False(t, tokenDelegatesSecret("", secret))
	require.False(t, tokenDelegatesSecret(base64.StdEncoding.EncodeToString([]byte(secret)), ""))
}

func TestBuildkitGHCRRequiresOptInAndPullChallenge(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", dir)
	t.Setenv("FLY_BUILD_DOCKER_AUTH", "")
	disabled := newBuildkitAuthProvider(nil)
	_, err := disabled.GetTokenAuthority(t.Context(), &auth.GetTokenAuthorityRequest{Host: "ghcr.io"})
	require.Equal(t, codes.Unavailable, status.Code(err))
	_, err = disabled.FetchToken(t.Context(), ghcrRequest())
	require.Equal(t, codes.Unavailable, status.Code(err))

	t.Setenv("FLY_BUILD_DOCKER_AUTH", "ghcr.io")
	provider := newBuildkitAuthProvider(func() string {
		t.Fatal("unexpected Fly credential lookup")
		return ""
	})
	provider.ghcrClient.Transport = tokenEndpoint(func(*http.Request) *http.Response {
		t.Fatal("unexpected token request")
		return nil
	})
	for _, host := range []string{"other.example", "ghcr.io.example", "ghcr.io:444", "https://ghcr.io"} {
		creds, err := provider.Credentials(t.Context(), &auth.CredentialsRequest{Host: host})
		require.NoError(t, err)
		require.Empty(t, creds.Secret)
		_, err = provider.GetTokenAuthority(t.Context(), &auth.GetTokenAuthorityRequest{Host: host})
		require.Equal(t, codes.Unavailable, status.Code(err))
		req := ghcrRequest()
		req.Host = host
		_, err = provider.FetchToken(t.Context(), req)
		require.Equal(t, codes.Unavailable, status.Code(err))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte("invalid"), 0600))
	for _, change := range []func(*auth.FetchTokenRequest){
		func(r *auth.FetchTokenRequest) { r.Realm = "https://other.example/token" },
		func(r *auth.FetchTokenRequest) { r.Realm = "http://ghcr.io/token" },
		func(r *auth.FetchTokenRequest) { r.Service = "other.example" },
		func(r *auth.FetchTokenRequest) { r.Scopes = nil },
		func(r *auth.FetchTokenRequest) { r.Scopes = append(r.Scopes, "repository:org/base:pull,push") },
		func(r *auth.FetchTokenRequest) {
			r.Scopes = []string{"repository:org/base:push repository:org/other:pull"}
		},
	} {
		req := ghcrRequest()
		change(req)
		_, err := provider.FetchToken(t.Context(), req)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "Docker config")
	}
}

func TestGHCRHelper(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell credential helper")
	}
	dir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", dir)
	t.Setenv("PATH", dir)
	config := `{"credHelpers":{"ghcr.io":"test6016","other.example":"unavailable"},"credsStore":"unavailable","auths":{"ghcr.io":{"auth":"stale"}}}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(config), 0600))
	helper := filepath.Join(dir, "docker-credential-test6016")
	require.NoError(t, os.WriteFile(helper, []byte(`#!/bin/sh
read -r host
[ "$1" = get ] && [ "$host" = ghcr.io ] || exit 2
echo "synthetic-sensitive-stderr" >&2
echo "$RESPONSE"
exit "$RESULT"
`), 0700))
	t.Setenv("RESULT", "0")
	t.Setenv("RESPONSE", `{"Username":"reader","Secret":"synthetic-pull"}`)
	login, err := ghcrLogin(t.Context())
	require.NoError(t, err)
	require.Equal(t, "reader", login.Username)
	require.Equal(t, "synthetic-pull", login.Password)
	for _, response := range []string{
		`{"ServerURL":"other.example","Username":"reader","Secret":"synthetic-other"}`,
		`{"Username":"<token>","Secret":"synthetic-token"}`,
		`{"Username":"reader"}`,
		"synthetic-malformed",
	} {
		t.Setenv("RESPONSE", response)
		_, err = ghcrLogin(t.Context())
		require.Error(t, err)
		require.NotContains(t, err.Error(), "synthetic")
	}
	t.Setenv("RESPONSE", "credentials not found in native keychain")
	t.Setenv("RESULT", "1")
	login, err = ghcrLogin(t.Context())
	require.NoError(t, err)
	require.Empty(t, login)
	t.Setenv("RESPONSE", "synthetic-sensitive-output")
	_, err = ghcrLogin(t.Context())
	require.Error(t, err)
	require.NotContains(t, err.Error(), "synthetic")
}

func TestBuildkitBuiltInRegistryCredentials(t *testing.T) {
	const host = "fly-registry.test"
	previous := viper.GetString(flyctl.ConfigRegistryHost)
	viper.Set(flyctl.ConfigRegistryHost, host)
	t.Cleanup(func() { viper.Set(flyctl.ConfigRegistryHost, previous) })
	t.Setenv("DOCKER_HUB_USERNAME", "hub-user")
	t.Setenv("DOCKER_HUB_PASSWORD", "synthetic-hub")
	t.Setenv("FLY_BUILD_DOCKER_AUTH", "ghcr.io")
	token := "synthetic-first"
	provider := newBuildkitAuthProvider(func() string { return token })
	check := func(host, user, secret string) {
		t.Helper()
		got, err := provider.Credentials(t.Context(), &auth.CredentialsRequest{Host: host})
		require.NoError(t, err)
		require.Equal(t, user, got.Username)
		require.Equal(t, secret, got.Secret)
	}
	check(host, "x", token)
	token = "synthetic-refreshed"
	check(host, "x", token)
	check(flyMirrorRegistry(), "x", token)
	check("https://index.docker.io/v1/", "hub-user", "synthetic-hub")
}
