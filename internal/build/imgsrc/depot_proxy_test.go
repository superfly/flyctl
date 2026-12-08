package imgsrc

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"testing"
	"time"

	control "github.com/moby/buildkit/api/services/control"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/uiex"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

func TestDepotProxyConnect(t *testing.T) {
	const target = "builder.invalid:443"
	for _, status := range []int{200, 407} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect || r.Host != target || r.Header.Get("Proxy-Authorization") != "Basic dTpw" {
				w.WriteHeader(400)
				return
			}
			w.WriteHeader(status)
		}))
		proxy, err := url.Parse(server.URL)
		require.NoError(t, err)
		proxy.User = url.UserPassword("u", "p")
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		conn, err := dialDepotProxy(ctx, target, proxy)
		if status == 200 {
			require.NoError(t, err)
			conn.Close()
		} else {
			require.ErrorContains(t, err, "407")
		}
		cancel()
		server.Close()
	}
}

func TestDepotWorkerThroughProxy(t *testing.T) {
	const target = "worker.invalid:443"
	if os.Getenv("FLYCTL_TEST_PROXY_CHILD") == "1" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		worker, err := acquireDepotWorker(ctx, "local-build", "local-token")
		require.NoError(t, err)
		defer worker.release()
		_, _, err = connectDepotSDKWithRetry(ctx, worker.buildkitClient, &uiex.BuilderMeta{}, 10*time.Millisecond)
		require.NoError(t, err)

		return
	}
	certPEM, keyPEM := depotTestCert(t)
	cert, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	require.NoError(t, err)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM([]byte(certPEM)))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{cert}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots})))
	control.RegisterControlServer(server, &depotRetryControl{})
	go server.Serve(listener)
	defer server.Stop()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != target {
			http.Error(w, "unexpected target", 400)
			return
		}
		upstream, err := net.Dial("tcp", listener.Addr().String())
		if err != nil {
			http.Error(w, "unavailable", http.StatusBadGateway)
			return
		}
		defer upstream.Close()
		downstream, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer downstream.Close()
		rw.WriteString("HTTP/1.1 200 OK\r\n\r\n")
		rw.Flush()
		go io.Copy(upstream, downstream)
		io.Copy(downstream, upstream)
	}))
	defer proxy.Close()
	fakeDepotAPI(t, activeConnection("tcp://"+target, "builder.test", certPEM, keyPEM))
	// net/http caches proxy environment settings on first use.
	cmd := exec.Command(os.Args[0], "-test.run=^TestDepotWorkerThroughProxy$")
	cmd.Env = append(os.Environ(), "FLYCTL_TEST_PROXY_CHILD=1", "HTTPS_PROXY="+proxy.URL, "NO_PROXY=")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
}

func TestDepotProxyStalledConnect(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	}))
	defer proxy.Close()
	defer close(release)
	addr, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := dialDepotProxy(ctx, "builder.invalid:443", addr); done <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cancel()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("canceled CONNECT is still waiting")
	}
}

func TestDepotSOCKSProxyResolvesWorkerName(t *testing.T) {
	for _, scheme := range []string{"socks5", "socks5h"} {
		t.Run(scheme, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer listener.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			result := make(chan error, 1)
			go func() {
				conn, err := dialDepotProxy(ctx, "worker.invalid:443", &url.URL{Scheme: scheme, Host: listener.Addr().String()})
				if conn != nil {
					conn.Close()
				}
				result <- err
			}()
			deadline, _ := ctx.Deadline()
			require.NoError(t, listener.(*net.TCPListener).SetDeadline(deadline))
			peer, err := listener.Accept()
			require.NoError(t, err)
			defer peer.Close()
			require.NoError(t, peer.SetDeadline(deadline))
			read := func(n int) []byte {
				buf := make([]byte, n)
				_, err := io.ReadFull(peer, buf)
				require.NoError(t, err)
				return buf
			}
			require.Equal(t, []byte{5, 1, 0}, read(3))
			_, err = peer.Write([]byte{5, 0})
			require.NoError(t, err)
			require.Equal(t, []byte{5, 1, 0, 3, 14}, read(5))
			require.Equal(t, "worker.invalid", string(read(14)))
			require.Equal(t, []byte{1, 187}, read(2))
			_, err = peer.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0})
			require.NoError(t, err)
			require.NoError(t, <-result)
		})
	}
}
