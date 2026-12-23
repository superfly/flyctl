package imgsrc

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	dockerclient "github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/macaroon"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func TestRefreshingBasicAuthHookUsesCurrentToken(t *testing.T) {
	const appName = "customer-app"

	var expected atomic.Value
	expected.Store("old-token")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		username, password, ok := r.BasicAuth()
		if !ok || username != appName || password != expected.Load().(string) {
			http.Error(w, `{"message":"You are not authorized to use this builder"}`, http.StatusUnauthorized)

			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(server.Close)

	current := tokens.Parse("old-token")
	httpClient := &http.Client{Transport: &http.Transport{}}
	ctx := config.NewContext(t.Context(), &config.Config{Tokens: current})
	docker, err := newWireguardlessDockerClientWithHTTPClient(ctx, server.URL, appName, httpClient)
	require.NoError(t, err)
	t.Cleanup(func() { _ = docker.Close() })

	_, err = docker.ImageInspect(t.Context(), "sha256:built-image")
	require.NoError(t, err)

	current.Replace(tokens.Parse("new-token"))
	expected.Store("new-token")
	staleRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/v1.43/images/sha256:built-image/json", http.NoBody)
	require.NoError(t, err)
	staleRequest.SetBasicAuth(appName, "old-token")
	staleResponse, err := http.DefaultClient.Do(staleRequest)
	require.NoError(t, err)
	staleResponse.Body.Close()
	require.Equal(t, http.StatusUnauthorized, staleResponse.StatusCode)

	_, err = docker.ImageInspect(t.Context(), "sha256:built-image")
	require.NoError(t, err)
}

func TestRefreshingBasicAuthHookDoesNotSendCredentialsToOtherHosts(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			http.Error(w, "credentials leaked", http.StatusBadRequest)

			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, http.NoBody)
	require.NoError(t, err)
	hook := refreshingBasicAuthHook("builder.example", "customer-app", func() string { return "secret" })
	require.NoError(t, hook(request))
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	response.Body.Close()
	require.Equal(t, http.StatusNoContent, response.StatusCode)
}

func TestLongBuildUsesCurrentTokenForPostBuildImageInspect(t *testing.T) {
	const appName = "customer-app"

	current := tokens.Parse("old-token")
	expected := "old-token"
	buildConn := make(chan net.Conn, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		username, password, ok := r.BasicAuth()
		if !ok || username != appName || password != expected {
			http.Error(w, "wrong credentials", http.StatusUnauthorized)

			return
		}

		if r.URL.Path == "/grpc" {
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack build connection: %v", err)

				return
			}
			_, err = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n")
			if err != nil {
				t.Errorf("write upgrade response: %v", err)
				conn.Close()

				return
			}
			if err := rw.Flush(); err != nil {
				t.Errorf("flush upgrade response: %v", err)
				conn.Close()

				return
			}
			buildConn <- conn

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	server.EnableHTTP2 = false
	server.StartTLS()
	t.Cleanup(server.Close)

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	baseTransport := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true}}).DialContext(ctx, network, serverURL.Host) //nolint:gosec // local test server
		},
	}
	httpClient := &http.Client{Transport: baseTransport}
	ctx := config.NewContext(t.Context(), &config.Config{Tokens: current})
	docker, err := newWireguardlessDockerClientWithHTTPClient(ctx, "tcp://builder.example:2375", appName, httpClient)
	require.NoError(t, err)
	t.Cleanup(func() { _ = docker.Close() })

	build, err := dialDockerBuildkit(t.Context(), docker.Client, appName, current.Docker)
	require.NoError(t, err)
	t.Cleanup(func() { build.Close() })
	serverBuildConn := <-buildConn
	t.Cleanup(func() { serverBuildConn.Close() })

	current.Replace(tokens.Parse("new-token"))
	expected = "new-token"
	reconnectedBuild, err := dialDockerBuildkit(t.Context(), docker.Client, appName, current.Docker)
	require.NoError(t, err)
	t.Cleanup(func() { reconnectedBuild.Close() })
	reconnectedServerBuild := <-buildConn
	t.Cleanup(func() { reconnectedServerBuild.Close() })
	_, err = docker.ImageInspect(t.Context(), "sha256:built-image")
	require.NoError(t, err)
}

func TestMobyHijackUsesCurrentTokenAndConfiguredDialer(t *testing.T) {
	const appName = "customer-app"

	current := tokens.Parse("old-token")
	serverConn := make(chan net.Conn, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		username, password, ok := r.BasicAuth()
		if !ok || username != appName || password != "new-token" {
			http.Error(w, "wrong credentials", http.StatusUnauthorized)

			return
		}

		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack build connection: %v", err)

			return
		}
		_, err = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n")
		if err != nil {
			t.Errorf("write upgrade response: %v", err)
			conn.Close()

			return
		}
		if err := rw.Flush(); err != nil {
			t.Errorf("flush upgrade response: %v", err)
			conn.Close()

			return
		}
		serverConn <- conn
	}))
	server.EnableHTTP2 = false
	server.StartTLS()
	t.Cleanup(server.Close)

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	httpClient := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true}}).DialContext(ctx, network, serverURL.Host) //nolint:gosec // local test server
		},
	}}
	ctx := config.NewContext(t.Context(), &config.Config{Tokens: current})
	moby, err := newWireguardlessDockerClientWithHTTPClient(ctx, "tcp://builder.example:2375", appName, httpClient)
	require.NoError(t, err)
	t.Cleanup(func() { _ = moby.Close() })

	current.Replace(tokens.Parse("new-token"))
	build, err := moby.DialHijack(t.Context(), "/grpc", "h2c", nil)
	require.NoError(t, err)
	t.Cleanup(func() { build.Close() })
	accepted := <-serverConn
	t.Cleanup(func() { accepted.Close() })
}

// Ensure a builder refusal records the credential selected for this push,
// even when the client's original header contained an older credential.
func TestBuilderPushAuthTrace(t *testing.T) {
	token, err := macaroon.New([]byte("private-secret"), "private-name", macaroon.NewSigningKey())
	require.NoError(t, err)
	now := time.Now()
	require.NoError(t, token.Add(&macaroon.ValidityWindow{NotBefore: now.Add(-time.Hour).Unix(), NotAfter: now.Add(3 * time.Minute).Unix()}))
	encoded, err := token.String()
	require.NoError(t, err)
	ctx, span := sdktrace.NewTracerProvider().Tracer("test").Start(t.Context(), "push")
	defer span.End()
	current := tokens.Parse("stale")
	ctx = config.NewContext(ctx, &config.Config{Tokens: current})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_ping" {
			w.Header().Set("API-Version", "1.43")

			return
		}
		user, password, ok := r.BasicAuth()
		if !ok || user != "private-app" || password != encoded || r.URL.Path != "/v1.43/images/example.test/private-image/push" {
			t.Error("expected an authenticated push using the current credential and negotiated API")
		}
		http.Error(w, "denied", http.StatusUnauthorized)
	}))
	defer server.Close()
	docker, err := newWireguardlessDockerClientWithHTTPClient(ctx, server.URL, "private-app", server.Client())
	require.NoError(t, err)
	defer docker.Close()
	current.Replace(tokens.Parse(encoded))
	a := new(pushAuthTrace)
	_, err = docker.ImagePush(context.WithValue(ctx, pushAuthKey{}, a), "example.test/private-image:build", dockerclient.ImagePushOptions{RegistryAuth: "test"})
	require.Error(t, err)
	a.record(span)
	events := span.(sdktrace.ReadOnlySpan).Events()
	require.Len(t, events, 1)
	ev := events[0]
	require.Equal(t, "builder.push.auth", ev.Name)
	require.Contains(t, ev.Attributes, attribute.Int("builder.auth.status_code", 401))
	require.Contains(t, ev.Attributes, attribute.Bool("builder.auth.header_changed", true))
	require.Contains(t, ev.Attributes, attribute.String("builder.auth.remaining_lifetime", "under_five_minutes"))
	for _, secret := range []string{encoded, "stale", "private-", "builder.test", basicAuth("private-app", encoded)} {
		require.NotContains(t, fmt.Sprint(ev.Attributes), secret)
	}
}
