package imgsrc

import (
	"context"
	"crypto/tls"
	"os"
	"os/exec"

	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBuilderTLSThroughConnectProxy(t *testing.T) {
	origin := httptest.NewTLSServer(http.NotFoundHandler())
	defer origin.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" || r.Host != "example.com:443" || r.Header.Get("Proxy-Authorization") != "Basic "+basicAuth("user", "pass") {
			http.Error(w, "bad CONNECT", http.StatusForbidden)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if _, err = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			t.Error(err)
			return
		}
		if err = rw.Flush(); err != nil {
			t.Error(err)
			return
		}
		if err = tls.Server(conn, origin.TLS).Handshake(); err != nil {
			t.Error(err)
		}
	}))
	defer proxy.Close()
	u, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	u.User = url.UserPassword("user", "pass")
	pool := x509.NewCertPool()
	pool.AddCert(origin.Certificate())
	conn, err := dialBuilderTLS(t.Context(), "example.com", http.ProxyURL(u), &tls.Config{RootCAs: pool})
	require.NoError(t, err)
	conn.Close()
}

func TestBuilderConnectCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	}))
	defer proxy.Close()
	u, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	start := time.Now()
	_, err = dialBuilderTLS(ctx, "builder.invalid", http.ProxyURL(u), &tls.Config{})
	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, time.Since(start), 5*time.Second)
}

// ProxyFromEnvironment caches its first lookup. Exercise the production dialer
// in a fresh process so the developer's environment cannot affect the test.
func TestWireguardlessBuilderUsesHTTPSProxy(t *testing.T) {
	if os.Getenv("FLYCTL_TEST_BUILDER_PROXY") == "1" {
		c, err := wireguardlessHTTPClient("https://builder.invalid")
		require.NoError(t, err)
		resp, err := c.Get("http://builder.invalid/_ping")
		if resp != nil {
			resp.Body.Close()
		}
		require.ErrorContains(t, err, "proxy CONNECT returned HTTP 407")

		return
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "CONNECT", r.Method)
		require.Equal(t, "builder.invalid:443", r.Host)
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer proxy.Close()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWireguardlessBuilderUsesHTTPSProxy$")
	cmd.Env = append(os.Environ(), "FLYCTL_TEST_BUILDER_PROXY=1", "HTTPS_PROXY="+proxy.URL, "NO_PROXY=", "no_proxy=")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}
