package imgsrc

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	mobyclient "github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/config"
)

func TestRefreshingBasicAuthTransportUsesCurrentToken(t *testing.T) {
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

	_, _, err = docker.ImageInspectWithRaw(t.Context(), "sha256:built-image")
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

	_, _, err = docker.ImageInspectWithRaw(t.Context(), "sha256:built-image")
	require.NoError(t, err)

	heartbeatServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		username, password, ok := r.BasicAuth()
		if !ok || username != appName || password != "new-token" {
			http.Error(w, "wrong credentials", http.StatusUnauthorized)

			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(heartbeatServer.Close)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, heartbeatServer.URL+"/flyio/v1/extendDeadline", http.NoBody)
	require.NoError(t, err)
	request.SetBasicAuth(appName, "old-token")
	require.NoError(t, heartbeat(t.Context(), docker, request))
}

func TestRefreshingBasicAuthTransportDoesNotSendCredentialsToOtherHosts(t *testing.T) {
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
	transport := &refreshingBasicAuthTransport{
		base:     &http.Transport{},
		hostname: "builder.example",
		username: "customer-app",
		password: func() string { return "secret" },
	}
	response, err := transport.RoundTrip(request)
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

	build, err := dialDockerBuildkit(t.Context(), docker, appName, current.Docker)
	require.NoError(t, err)
	t.Cleanup(func() { build.Close() })
	serverBuildConn := <-buildConn
	t.Cleanup(func() { serverBuildConn.Close() })

	current.Replace(tokens.Parse("new-token"))
	expected = "new-token"
	reconnectedBuild, err := dialDockerBuildkit(t.Context(), docker, appName, current.Docker)
	require.NoError(t, err)
	t.Cleanup(func() { reconnectedBuild.Close() })
	reconnectedServerBuild := <-buildConn
	t.Cleanup(func() { reconnectedServerBuild.Close() })
	_, _, err = docker.ImageInspectWithRaw(t.Context(), "sha256:built-image")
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
	opts, err := buildWireguardlessMobyOpts(ctx, "tcp://builder.example:2375", appName)
	require.NoError(t, err)
	opts = append(opts, mobyclient.WithHTTPClient(httpClient))
	moby, err := mobyclient.New(opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = moby.Close() })

	current.Replace(tokens.Parse("new-token"))
	build, err := moby.DialHijack(t.Context(), "/grpc", "h2c", nil)
	require.NoError(t, err)
	t.Cleanup(func() { build.Close() })
	accepted := <-serverConn
	t.Cleanup(func() { accepted.Close() })
}
