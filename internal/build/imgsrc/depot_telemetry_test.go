package imgsrc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	cliv1 "github.com/depot/depot-go/proto/depot/cli/v1"
	control "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestDepotAcquisitionPrivacy(t *testing.T) {
	for _, name := range []string{"82d1104c0034d8", "", "82D1104C0034D8", "82d1104c0034d8.example", "82d1104c0034d8\n", "user:secret@host", "abcdef0123456", "abcdef012345678", "zzd1104c0034d8"} {
		t.Run(name, func(t *testing.T) {
			meta := &uiex.BuilderMeta{RemoteMachineId: "unchanged-mirror"}
			recordDepotAcquisition(meta, name)
			require.Equal(t, "unchanged-mirror", meta.RemoteMachineId)
			if name == "82d1104c0034d8" {
				require.Equal(t, name, meta.DepotAcquisitionTarget)
			} else {
				require.Empty(t, meta.DepotAcquisitionTarget)
			}
		})
	}
}

// Drive the real SDK against loopback fakes and serialize the resulting metadata
// through the real web FinishBuild client. Except for ensure_error, the build
// budget has already ended when finishBuild runs, so the detached result
// notification is exercised over real HTTP as well.
func TestDepotFailureReporting(t *testing.T) {
	certPEM, keyPEM := depotTestCert(t)
	for _, tc := range []struct {
		name, stage, outcome string
		target               bool // a builder was acquired, so its target is reported
		wantIs               error
		wantText             []string
	}{
		{"ensure_error", "ensure_builder", "error", false, nil, []string{"ensure sentinel"}},
		{"acquire_timeout", "acquire", "deadline_exceeded", false, context.DeadlineExceeded, nil},
		{"tls_eof_timeout", "tls_handshake", "deadline_exceeded", true, context.DeadlineExceeded, []string{"timed out connecting to machine", "authentication handshake failed"}},
		{"stalled_timeout", "connecting", "deadline_exceeded", true, context.DeadlineExceeded, []string{"timed out connecting to machine"}},
		{"cancel_handshake", "connecting", "canceled", true, context.Canceled, nil},
		{"cancel_after_tls_eof", "tls_handshake", "canceled", true, context.Canceled, []string{"authentication handshake failed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := config.NewContext(context.Background(), &config.Config{Tokens: &tokens.Tokens{}})
			var cancel context.CancelFunc
			var cancellationWatchdog *time.Timer
			var cancellationWatchdogFired atomic.Bool
			switch {
			case tc.name == "ensure_error":
				// An ended context would report deadline_exceeded instead of
				// the error, so don't race a slow runner against a deadline.
				ctx, cancel = context.WithCancel(ctx)
			case strings.HasPrefix(tc.name, "cancel_"):
				ctx, cancel = context.WithCancel(ctx)
				cancellationWatchdog = time.AfterFunc(10*time.Second, func() {
					cancellationWatchdogFired.Store(true)
					cancel()
				})
				defer cancellationWatchdog.Stop()
			default:
				ctx, cancel = context.WithTimeout(ctx, 800*time.Millisecond)
			}
			defer cancel()

			// A raw TCP builder that never completes a TLS handshake.
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			done := make(chan struct{})
			// Keep stalled handshakes open until depotBuild has returned.
			// Closing on ctx.Done races gRPC cancellation with a real TLS EOF.
			release := make(chan struct{})
			go func() {
				defer close(done)
				for {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					_ = conn.SetReadDeadline(time.Now().Add(time.Second))
					var hello [4096]byte
					_, _ = conn.Read(hello[:])
					if tc.name == "tls_eof_timeout" || tc.name == "cancel_after_tls_eof" {
						conn.Close()
						if tc.name == "cancel_after_tls_eof" {
							time.AfterFunc(100*time.Millisecond, cancel)
						}
					} else {
						if tc.name == "cancel_handshake" {
							cancel()
						}
						<-release
						conn.Close()
					}
				}
			}()
			defer func() { listener.Close(); close(release); <-done }()

			connection := activeConnection("tcp://"+listener.Addr().String(), "82d1104c0034d8", certPEM, keyPEM)
			if tc.name == "acquire_timeout" {
				connection = &cliv1.GetBuildKitConnectionResponse{Connection: &cliv1.GetBuildKitConnectionResponse_Pending{Pending: &cliv1.GetBuildKitConnectionResponse_PendingConnection{}}}
			}
			fakeDepotAPI(t, connection)
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{EnsureDepotBuilderFunc: func(context.Context, uiex.EnsureDepotBuilderRequest) (*uiex.EnsureDepotBuilderResponse, error) {
				if tc.name == "ensure_error" {
					return nil, errors.New("ensure sentinel")
				}
				id, token := "local-build", "local-token"
				return &uiex.EnsureDepotBuilderResponse{BuildId: &id, BuildToken: &token}, nil
			}})
			ios, _, _, _ := iostreams.Test()
			b := newBuild(42, false)
			_, buildErr := depotBuild(ctx, ios, ImageOptions{AppName: "test"}, "", b, DepotBuilderScopeOrganization, depotProvisionTimeout)
			require.Error(t, buildErr)
			require.False(t, cancellationWatchdogFired.Load(), "cancellation did not reach the Depot connection")
			if tc.wantIs != nil {
				require.ErrorIs(t, buildErr, tc.wantIs)
			}
			for _, text := range tc.wantText {
				require.Contains(t, buildErr.Error(), text)
			}
			if tc.target {
				require.Contains(t, buildErr.Error(), "connecting to Depot builder:")
			}

			// Report through the real REST client to a loopback web.
			received := make(chan []byte, 1)
			web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/v1/builds/finish", r.URL.Path)
				raw, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				received <- raw
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"id":42,"status":"failed"}`))
			}))
			defer web.Close()
			base, _ := url.Parse(web.URL)
			webClient, err := uiex.NewWithOptions(ctx, uiex.NewClientOpts{BaseURL: base})
			require.NoError(t, err)
			ctx = uiexutil.NewContextWithClient(ctx, webClient)
			resolver := &Resolver{appName: "test", dockerFactory: &dockerClientFactory{appName: "test"}}
			_, err = resolver.finishBuild(ctx, b, true, buildErr.Error(), nil)
			require.NoError(t, err)

			body := <-received
			var request uiex.FinishBuildRequest
			require.NoError(t, json.Unmarshal(body, &request))
			require.Equal(t, "failed", request.Status)
			require.Equal(t, buildErr.Error(), request.Logs)
			require.Empty(t, request.BuilderMeta.RemoteMachineId)
			require.Equal(t, tc.stage, request.BuilderMeta.DepotConnectionStage)
			require.Equal(t, tc.outcome, request.BuilderMeta.DepotConnectionOutcome)
			if tc.target {
				require.Equal(t, "82d1104c0034d8", request.BuilderMeta.DepotAcquisitionTarget)
			} else {
				require.NotContains(t, string(body), "depot_acquisition_target")
			}
			for _, secret := range []string{"BEGIN CERTIFICATE", "PRIVATE KEY", "local-token"} {
				require.NotContains(t, string(body), secret)
			}
		})
	}
}

// Cancellation before reporting is covered above; exercise cancellation in flight.
func TestDepotFinishCancellationInFlight(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	received := make(chan uiex.FinishBuildRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/builds/finish", r.URL.Path)
		var body uiex.FinishBuildRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		cancel()
		received <- body
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":42,"status":"failed"}`))
	}))
	defer server.Close()
	base, _ := url.Parse(server.URL)
	ctx = config.NewContext(ctx, &config.Config{Tokens: &tokens.Tokens{}})
	client, err := uiex.NewWithOptions(ctx, uiex.NewClientOpts{BaseURL: base})
	require.NoError(t, err)
	ctx = uiexutil.NewContextWithClient(ctx, client)

	b := newBuild(42, false)
	b.BuilderMeta.BuilderType = string(depotBuilderType)
	b.BuilderMeta.DepotAcquisitionTarget = "82d1104c0034d8"
	r := &Resolver{appName: "test", dockerFactory: &dockerClientFactory{appName: "test"}}
	result, err := r.finishBuild(ctx, b, true, context.Canceled.Error(), nil)
	require.NoError(t, err)
	require.Equal(t, "failed", result.Status)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	body := <-received
	require.Equal(t, "82d1104c0034d8", body.BuilderMeta.DepotAcquisitionTarget)
	require.Empty(t, body.BuilderMeta.RemoteMachineId)
	require.Equal(t, "failed", body.Status)
	require.Equal(t, context.Canceled.Error(), body.Logs)
}

// A failed Depot report gets a bounded grace after the parent ends; other
// builders still hand the client the canceled context.
func TestDepotFinishDeadlineAndOtherBuilders(t *testing.T) {
	for _, tc := range []struct {
		name, builder string
		detached      bool
	}{
		{"other builder stays canceled", "remote", false},
		{"depot notification bounded", string(depotBuilderType), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				b := newBuild(42, false)
				b.BuilderMeta.BuilderType = tc.builder
				called := 0
				ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{FinishBuildFunc: func(callCtx context.Context, in uiex.FinishBuildRequest) (*uiex.BuildResponse, error) {
					called++
					if !tc.detached {
						require.ErrorIs(t, callCtx.Err(), context.Canceled)

						return nil, callCtx.Err()
					}
					require.NoError(t, callCtx.Err())
					select {
					case <-callCtx.Done():
					case <-time.After(10 * time.Second):
						t.Fatal("canceled notification exceeded grace period")
					}

					return nil, callCtx.Err()
				}})
				r := &Resolver{appName: "test", dockerFactory: &dockerClientFactory{appName: "test"}}
				_, err := r.finishBuild(ctx, b, true, "canceled", nil)
				require.ErrorIs(t, err, context.Canceled)
				require.Equal(t, 1, called)
			})
		})
	}
}

// A slow response must retain the existing HTTP-client budget until cancellation.
func TestDepotFinishLiveParent(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx, cleanup := depotFinishContext(parent, 10*time.Millisecond)
	defer cleanup()
	select {
	case <-ctx.Done():
		t.Fatal("live notification acquired a new timeout")
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("notification did not stop after parent cancellation")
	}
}

func TestDepotWorkerTLSWithoutTempFiles(t *testing.T) {
	serverPEM, serverKey := depotTestCert(t)
	serverCert, err := tls.X509KeyPair([]byte(serverPEM), []byte(serverKey))
	require.NoError(t, err)
	clientPEM, clientKey := depotTestCertWithSubject(t, "client")
	clients := x509.NewCertPool()
	require.True(t, clients.AppendCertsFromPEM([]byte(clientPEM)))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    clients,
	})))
	control.RegisterControlServer(server, &namedDepotWorker{})
	go server.Serve(listener)
	defer server.Stop()
	conn := activeConnection("tcp://"+listener.Addr().String(), "builder.test", clientPEM, clientKey)
	conn.GetActive().CaCert.Cert = serverPEM
	fakeDepotAPI(t, conn)

	for _, name := range []string{"missing", "writable"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if name == "missing" {
				setTempDir(t, filepath.Join(dir, "missing"))
			} else {
				setTempDir(t, dir)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			worker, err := acquireDepotWorker(ctx, "local-build", "local-token")
			require.NoError(t, err)
			defer func() { require.NoError(t, worker.release()) }()
			c, err := worker.buildkitClient(ctx)
			require.NoError(t, err)
			_, err = c.ListWorkers(ctx)
			require.NoError(t, err)
			files, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Empty(t, files)
		})
	}
}

// Let the client timeout cancel the stalled RPC through Done. Forwarding the
// deadline to gRPC starts a separate server timer that can fire first and
// trigger another retry before the client context expires.
type depotClientOnlyDeadline struct{ context.Context }

func (depotClientOnlyDeadline) Deadline() (time.Time, bool) {
	return time.Time{}, false
}

// Readiness retries reuse the worker's client. A completed readiness error
// must survive a later deadline.
func TestDepotSDKReadinessRetry(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		require.NoError(t, provider.Shutdown(context.Background()))
	})
	for _, tc := range []struct {
		name  string
		stall bool
	}{
		{"retry_success", false},
		{"deadline_after_error", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			certPEM, keyPEM := depotTestCert(t)
			cert, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
			require.NoError(t, err)
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			server := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})))
			service := &depotRetryControl{stall: tc.stall}
			control.RegisterControlServer(server, service)
			go server.Serve(listener)
			defer server.Stop()
			fakeDepotAPI(t, activeConnection("tcp://"+listener.Addr().String(), "builder.test", certPEM, keyPEM))
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			machine, err := acquireDepotWorker(ctx, "local-build", "local-token")
			require.NoError(t, err)
			defer func() { require.NoError(t, machine.release()) }()
			meta := &uiex.BuilderMeta{}
			recorder.Reset()
			if tc.stall {
				ctx = depotClientOnlyDeadline{ctx}
			}
			c, _, err := machine.connectDepotSDKWithRetry(ctx, machine.buildkitClient, meta, 10*time.Millisecond)
			spans := recorder.Ended()
			require.NotEmpty(t, spans)
			span := spans[len(spans)-1]
			require.Equal(t, "depot.connect_worker", span.Name())
			require.Contains(t, span.Attributes(), attribute.Int("depot.connect.list_workers_calls", 2))
			require.Contains(t, span.Attributes(), attribute.String("depot.connect.stage", meta.DepotConnectionStage))
			require.Contains(t, span.Attributes(), attribute.String("depot.connect.outcome", meta.DepotConnectionOutcome))
			require.Contains(t, span.Attributes(), attribute.Int("depot.connect.tls_errors", 0))
			require.Equal(t, int32(2), service.calls.Load())
			if tc.stall {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Contains(t, err.Error(), "not ready yet")
				require.Nil(t, c)
				require.Equal(t, "connecting", meta.DepotConnectionStage)
				require.Equal(t, "deadline_exceeded", meta.DepotConnectionOutcome)
			} else {
				require.NoError(t, err)
				require.NotNil(t, c)
				require.Equal(t, "ready", meta.DepotConnectionStage)
				require.Equal(t, "success", meta.DepotConnectionOutcome)
			}
		})
	}
}

// Ensure a final deadline preserves earlier transport observations without exposing the endpoint.
func TestDepotConnectionTrace(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		require.NoError(t, provider.Shutdown(context.Background()))
	})
	synctest.Test(t, func(t *testing.T) {
		recorder.Reset()
		ctx, parent := provider.Tracer("test").Start(t.Context(), "depot_build")
		defer parent.End()
		ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		calls := 0
		_, _, err := new(depotWorker).connectDepotSDK(ctx, func(ctx context.Context) (*client.Client, error) {
			calls++
			switch calls {
			case 1:
				return nil, status.Error(codes.Unavailable, "transport: Error while dialing: private-worker")
			case 2:
				return nil, status.Error(codes.Unavailable, "transport: authentication handshake failed: private-worker")
			default:
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}, &uiex.BuilderMeta{})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		spans := recorder.Ended()
		require.Len(t, spans, 1)
		span := spans[0]
		require.Equal(t, parent.SpanContext().SpanID(), span.Parent().SpanID())
		require.Equal(t, otelcodes.Error, span.Status().Code)
		require.Empty(t, span.Events())
		require.NotContains(t, fmt.Sprint(span.Attributes(), span.Status()), "private-worker")
		for _, want := range []attribute.KeyValue{
			attribute.Int64("depot.connect.budget_ms", 4000),
			attribute.Int64("depot.connect.client_duration_ms", 2000),
			attribute.Int("depot.connect.attempts", 3),
			attribute.Int("depot.connect.list_workers_calls", 0),
			attribute.Int("depot.connect.dial_errors", 1),
			attribute.Int("depot.connect.tls_errors", 1),
			attribute.String("depot.connect.stage", "tls_handshake"),
			attribute.String("depot.connect.outcome", "deadline_exceeded"),
		} {
			require.Contains(t, span.Attributes(), want)
		}
	})
}

func TestDepotProxyRefusalAfterContextEnds(t *testing.T) {
	refusal := status.Error(codes.Unavailable, `connection error: desc = "transport: Error while dialing: builder proxy CONNECT returned HTTP 403"`)
	for _, tc := range []struct {
		outcome string
		want    error
	}{
		{"canceled", context.Canceled},
		{"deadline_exceeded", context.DeadlineExceeded},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				meta := &uiex.BuilderMeta{}
				_, _, err := new(depotWorker).connectDepotSDK(ctx, func(ctx context.Context) (*client.Client, error) {
					if tc.want == context.Canceled {
						cancel()
					}
					<-ctx.Done()

					return nil, fmt.Errorf("failed to list workers: %w", refusal)
				}, meta)
				require.ErrorIs(t, err, tc.want)
				require.ErrorIs(t, err, errDepotProxyForbidden)
				require.Equal(t, "tcp_connect", meta.DepotConnectionStage)
				require.Equal(t, tc.outcome, meta.DepotConnectionOutcome)
			})
		})
	}
}

func TestDepotUnknownAuthorityHandshake(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "worker CA mismatch", err: errors.New(`transport: authentication handshake failed: tls: failed to verify certificate: x509: certificate signed by unknown authority`), want: true},
		{name: "expired certificate", err: errors.New(`transport: authentication handshake failed: tls: failed to verify certificate: x509: certificate has expired`), want: false},
		{name: "unrelated unknown authority", err: errors.New(`registry request failed: x509: certificate signed by unknown authority`), want: false},
		{name: "nil", err: nil, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isDepotUnknownAuthorityHandshake(tc.err))
		})
	}
}

func TestDirectUnknownAuthority(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	const message = `connection error: desc = "transport: authentication handshake failed: tls: failed to verify certificate: x509: certificate signed by unknown authority"`
	worker := &depotWorker{client: new(client.Client), attempts: 1}
	worker.machine.Cert = "configured"
	err := status.Error(codes.Unavailable, message)
	require.True(t, worker.directUnknownAuthority(fmt.Errorf("failed to list workers: %w", err)))
	require.False(t, worker.directUnknownAuthority(errors.New(message)))
	require.False(t, worker.directUnknownAuthority(status.Error(codes.PermissionDenied, message)))
	require.False(t, worker.directUnknownAuthority(status.Error(codes.Unavailable, message+" additional detail")))
	worker.attempts++
	require.False(t, worker.directUnknownAuthority(err))
}

func TestDepotCertificateAfterStartup(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	const eof = `connection error: desc = "transport: authentication handshake failed: EOF"`
	startup := status.Error(codes.Unavailable, eof)
	rejected := status.Error(codes.Unavailable, `connection error: desc = "transport: authentication handshake failed: tls: failed to verify certificate: x509: certificate signed by unknown authority"`)
	for _, tc := range []struct {
		name   string
		middle error
		want   bool
	}{
		{"startup EOFs", startup, true},
		{"partial handshake", status.Error(codes.Unavailable, strings.Replace(eof, "EOF", "unexpected EOF", 1)), false},
		{"extra detail", status.Error(codes.Unavailable, eof+" more"), false},
		{"wrong code", status.Error(codes.PermissionDenied, eof), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			replies := []error{startup, tc.middle, startup, rejected}
			worker := &depotWorker{client: newDepotSolveClient(t, ctx, &probedDepotWorker{reply: func() error {
				err := replies[0]
				replies = replies[1:]

				return err
			}})}
			worker.machine.Cert = "configured"
			_, _, err := worker.connectDepotSDKWithRetry(ctx, worker.buildkitClient, &uiex.BuilderMeta{}, 0)
			require.ErrorContains(t, err, "unknown authority")
			require.Equal(t, tc.want, worker.directUnknownAuthority(err))
		})
	}
}

func TestDepotTLSHandshakeEOFLimit(t *testing.T) {
	fakeDepotAPI(t, serveDepotHandshakeEOF(t, "builder.test"))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	machine, err := acquireDepotWorker(ctx, "local-build", "local-token")
	require.NoError(t, err)
	defer func() { require.NoError(t, machine.release()) }()

	var attempts int
	_, _, err = new(depotWorker).connectDepotSDKWithRetry(ctx, func(ctx context.Context) (*client.Client, error) {
		attempts++
		return machine.buildkitClient(ctx)
	}, &uiex.BuilderMeta{}, 10*time.Millisecond)
	require.Error(t, err)
	require.True(t, isDepotTLSHandshakeEOF(err), err)
	require.Equal(t, depotTLSHandshakeEOFLimit, attempts)
	require.NoError(t, ctx.Err())
}

func TestDepotTLSHandshakeEOFLimitRequiresConsecutiveFailures(t *testing.T) {
	handshakeEOF := status.Error(codes.Unavailable, `connection error: desc = "transport: authentication handshake failed: EOF"`)
	other := status.Error(codes.Unavailable, "worker still starting")
	var attempts int
	_, _, err := new(depotWorker).connectDepotSDKWithRetry(t.Context(), func(context.Context) (*client.Client, error) {
		attempts++
		if attempts == depotTLSHandshakeEOFLimit {
			return nil, other
		}

		return nil, handshakeEOF
	}, &uiex.BuilderMeta{}, 0)
	require.ErrorIs(t, err, handshakeEOF)
	require.Equal(t, 2*depotTLSHandshakeEOFLimit, attempts)
}

func TestDepotTLSHandshakeEOF(t *testing.T) {
	handshakeEOF := status.Error(codes.Unavailable, `connection error: desc = "transport: authentication handshake failed: EOF"`)
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "production error", err: handshakeEOF, want: true},
		{name: "wrapped production error", err: fmt.Errorf("connecting to Depot builder: %w", handshakeEOF), want: true},
		{name: "wrong status", err: status.Error(codes.Unknown, `connection error: desc = "transport: authentication handshake failed: EOF"`)},
		{name: "other EOF", err: status.Error(codes.Unavailable, "error reading from server: EOF")},
		{name: "plain text", err: errors.New(`transport: authentication handshake failed: EOF`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isDepotTLSHandshakeEOF(tc.err))
		})
	}
}

type depotRetryControl struct {
	control.UnimplementedControlServer
	calls atomic.Int32
	stall bool
}

func (s *depotRetryControl) ListWorkers(ctx context.Context, _ *control.ListWorkersRequest) (*control.ListWorkersResponse, error) {
	if s.calls.Add(1) == 1 {
		return nil, status.Error(codes.Unavailable, "not ready yet")
	}
	if s.stall {
		<-ctx.Done()
		return nil, ctx.Err()
	}

	return &control.ListWorkersResponse{}, nil
}

func activeConnection(endpoint, serverName, certPEM, keyPEM string) *cliv1.GetBuildKitConnectionResponse {
	return &cliv1.GetBuildKitConnectionResponse{Connection: &cliv1.GetBuildKitConnectionResponse_Active{Active: &cliv1.GetBuildKitConnectionResponse_ActiveConnection{
		Endpoint: endpoint, ServerName: serverName, Cert: &cliv1.Cert{Cert: certPEM, Key: keyPEM}, CaCert: &cliv1.Cert{Cert: certPEM},
	}}}
}

// fakeDepotAPI answers the SDK's acquisition and reporting RPCs from loopback and
// points the SDK at it.
func fakeDepotAPI(t *testing.T, connection *cliv1.GetBuildKitConnectionResponse) {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	response, err := proto.Marshal(connection)
	require.NoError(t, err)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/proto")
		switch {
		case strings.HasSuffix(r.URL.Path, "/GetBuildKitConnection"):
			w.Write(response)
		case strings.HasSuffix(r.URL.Path, "/ReportBuildHealth"), strings.HasSuffix(r.URL.Path, "/FinishBuild"):
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected SDK path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(api.Close)
	t.Setenv("DEPOT_API_URL", api.URL)
}

func depotTestCert(t *testing.T, serverNames ...string) (string, string) {
	t.Helper()
	return depotTestCertWithSubject(t, "depot test", serverNames...)
}

func depotTestCertWithSubject(t *testing.T, subject string, serverNames ...string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: subject}, DNSNames: append([]string{"builder.test"}, serverNames...), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	return string(certPEM), string(keyPEM)
}

// Model the interval where the clock deadline has passed but the context timer
// has not delivered cancellation yet. This must not depend on scheduler timing.
func TestDepotContextEndedBeforeTimer(t *testing.T) {
	for _, delta := range []time.Duration{-time.Hour, time.Hour} {
		ctx := depotClockDeadlineContext{Context: context.Background(), deadline: time.Now().Add(delta)}
		require.NoError(t, ctx.Err())
		require.Nil(t, ctx.Done())
		require.Equal(t, delta < 0, contextEnded(ctx))
	}
	require.False(t, contextEnded(context.Background()))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.True(t, contextEnded(ctx))
}

type depotClockDeadlineContext struct {
	context.Context
	deadline time.Time
}

func (c depotClockDeadlineContext) Deadline() (time.Time, bool) {
	return c.deadline, true
}

func TestDepotConnectOutcomeWrappedErrors(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cleanup := context.WithDeadline(context.Background(), time.Now().Add(-time.Hour))
	defer cleanup()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		want string
	}{
		{"wrapped cancellation", context.Background(), fmt.Errorf("wrapped: %w", context.Canceled), "canceled"},
		{"wrapped deadline", context.Background(), fmt.Errorf("wrapped: %w", context.DeadlineExceeded), "deadline_exceeded"},
		{"canceled parent wins", canceled, fmt.Errorf("wrapped: %w", context.DeadlineExceeded), "canceled"},
		{"expired parent wins", expired, fmt.Errorf("wrapped: %w", context.Canceled), "deadline_exceeded"},
		{"success wins", canceled, nil, "success"},
		{"ordinary error", context.Background(), errors.New("failure"), "error"},
		{"remote status", context.Background(), status.Error(codes.DeadlineExceeded, "remote deadline"), "error"},
	} {
		t.Run(tc.name, func(t *testing.T) { require.Equal(t, tc.want, depotConnectOutcome(tc.ctx, tc.err)) })
	}
}
