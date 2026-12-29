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
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
	control "github.com/moby/buildkit/api/services/control"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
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
	const hostname = "worker.invalid"
	if os.Getenv("FLYCTL_TEST_PROXY_CHILD") == "1" {
		// Allow for DNS resolution and the worker's initial readiness retry
		// on busy runners. The proxy request count verifies the route.
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		// Only this subprocess uses the test DNS server.
		net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, os.Getenv("FLYCTL_TEST_DNS"))
		}}
		if os.Getenv("FLYCTL_TEST_PROXY_FORBIDDEN") == "true" {
			var builds int
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{EnsureDepotBuilderFunc: func(context.Context, uiex.EnsureDepotBuilderRequest) (*uiex.EnsureDepotBuilderResponse, error) {
				builds++
				return &uiex.EnsureDepotBuilderResponse{BuildId: new("local-build"), BuildToken: new("local-token")}, nil
			}})
			streams, _, _, stderr := iostreams.Test()
			state := newBuild(42, false)
			_, err := depotBuild(ctx, streams, ImageOptions{}, "", state, DepotBuilderScopeOrganization, 3*time.Second)
			require.Equal(t, 1, builds)
			require.ErrorContains(t, err, "HTTP 403")
			require.ErrorContains(t, err, "Check that the proxy allows CONNECT")
			require.NotContains(t, err.Error()+stderr.String(), "private-")
			require.False(t, isDepotFallbackError(err))
			require.Equal(t, "tcp_connect", state.BuilderMeta.DepotConnectionStage)
			require.Equal(t, "error", state.BuilderMeta.DepotConnectionOutcome)

			return
		}
		worker, err := acquireDepotWorker(ctx, "local-build", "local-token")
		require.NoError(t, err)
		defer worker.release()
		_, _, err = worker.connect(ctx, &uiex.BuilderMeta{})
		if want := os.Getenv("FLYCTL_TEST_TLS_ERROR"); want != "" {
			require.ErrorContains(t, err, want)
		} else {
			require.NoError(t, err)
		}

		return
	}
	certPEM, keyPEM := depotTestCert(t)
	cert, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	require.NoError(t, err)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM([]byte(certPEM)))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	target := net.JoinHostPort(hostname, strconv.Itoa(listener.Addr().(*net.TCPAddr).Port))
	packet, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	ready := make(chan struct{})
	resolver := &dns.Server{PacketConn: packet, NotifyStartedFunc: func() { close(ready) }, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		reply := new(dns.Msg)
		reply.SetReply(r)
		for _, q := range r.Question {
			if q.Name == hostname+"." && q.Qtype == dns.TypeA {
				reply.Answer = append(reply.Answer, &dns.A{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET}, A: net.IPv4(127, 0, 0, 1)})
			}
		}
		_ = w.WriteMsg(reply)
	})}
	go resolver.ActivateAndServe()
	<-ready
	defer resolver.Shutdown()
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{cert}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots})))
	control.RegisterControlServer(server, &depotRetryControl{})
	go server.Serve(listener)
	defer server.Stop()
	proxyCertPEM, proxyKeyPEM := depotTestCert(t)
	proxyCert, err := tls.X509KeyPair([]byte(proxyCertPEM), []byte(proxyKeyPEM))
	require.NoError(t, err)
	var intercept atomic.Bool
	var proxyRequests, proxyStatus atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyRequests.Add(1)
		if r.Method != http.MethodConnect || r.Host != target {
			http.Error(w, "unexpected target", 400)
			return
		}
		if code := proxyStatus.Load(); code != 0 {
			if code == http.StatusBadGateway {
				proxyStatus.Store(0)
			}
			http.Error(w, "private-response", int(code))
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
		if intercept.Load() {
			_ = tls.Server(downstream, &tls.Config{Certificates: []tls.Certificate{proxyCert}}).Handshake()
			return
		}
		go io.Copy(upstream, downstream)
		io.Copy(downstream, upstream)
	}))
	defer proxy.Close()
	for _, tc := range []struct {
		name, noProxy, wantError string
		intercept                bool
		status                   int32
	}{
		{name: "proxied"},
		{name: "forbidden", status: http.StatusForbidden},
		{name: "transient bad gateway", status: http.StatusBadGateway},
		{name: "bypassed", noProxy: hostname},
		{name: "TLS inspection", intercept: true, wantError: `add "worker.invalid" to NO_PROXY`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			intercept.Store(tc.intercept)
			proxyStatus.Store(tc.status)
			forbidden := tc.status == http.StatusForbidden
			proxyURL := strings.Replace(proxy.URL, "http://", "http://private-user:private-password@", 1)
			fakeDepotAPI(t, activeConnection("tcp://"+target, "builder.test", certPEM, keyPEM))
			before := proxyRequests.Load()
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDepotWorkerThroughProxy$")
			cmd.Env = append(os.Environ(),
				"SSL_CERT_FILE=/does/not/exist", "FLYCTL_TEST_TLS_ERROR="+tc.wantError,
				"FLYCTL_TEST_PROXY_CHILD=1", "FLYCTL_TEST_DNS="+packet.LocalAddr().String(),
				"FLYCTL_TEST_PROXY_FORBIDDEN="+strconv.FormatBool(forbidden),
				"HTTPS_PROXY="+proxyURL, "NO_PROXY="+tc.noProxy, "no_proxy="+tc.noProxy,
			)
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, string(output))
			if forbidden {
				require.Equal(t, before+1, proxyRequests.Load())
			} else if tc.status == http.StatusBadGateway {
				require.GreaterOrEqual(t, proxyRequests.Load(), before+2)
			} else if tc.noProxy != "" {
				require.Equal(t, before, proxyRequests.Load())
			} else {
				require.Greater(t, proxyRequests.Load(), before)
			}
		})
	}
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
