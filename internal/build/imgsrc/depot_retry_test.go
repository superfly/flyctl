package imgsrc

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	cliv1 "github.com/depot/depot-go/proto/depot/cli/v1"
	control "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/session/filesync"
	"github.com/moby/buildkit/session/grpchijack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
	fstypes "github.com/tonistiigi/fsutil/types"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const gracefulStopMessage = `closing transport due to: connection error: desc = "error reading from server: EOF", received prior goaway: code: NO_ERROR, debug data: "graceful_stop"`

func TestDepotStatusAfterSolve(t *testing.T) {
	shutdown := status.Error(codes.Unavailable, gracefulStopMessage)
	statusErr := fmt.Errorf("failed to receive status: %w", shutdown)
	var solve depotSolve
	require.False(t, solve.retryable(statusErr, false), "successful or unobserved Solve")
	solve.rpcErr = status.Error(codes.Canceled, "context canceled")
	require.False(t, solve.retryable(statusErr, false))
	solve.rpcErr = shutdown
	require.True(t, solve.retryable(statusErr, false))
	require.False(t, solve.retryable(statusErr, true))
	solve.inputRequested.Store(true)
	require.False(t, solve.retryable(statusErr, false))
	require.False(t, solve.retryable(status.Error(codes.Unavailable, "error reading from server: EOF"), false))
}

// Ensure Depot setup failures and build connection losses get one fresh attempt
// while the deploy is active. Each attempt records its own IDs and finishes its
// build before retrying.
func TestDepotBuildRetry(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previousProvider := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previousProvider)
		assert.NoError(t, provider.Shutdown(context.Background()))
	})

	drained := status.Error(codes.Unavailable, gracefulStopMessage)
	eof := status.Error(codes.Unavailable, "error reading from server: EOF")
	timedOut := status.Error(codes.Unavailable, "error reading from server: read tcp 192.168.1.5:64108->149.248.212.172:443: read: operation timed out")
	connectionTimedOut := status.Error(codes.Unavailable, "error reading from server: read tcp 10.0.0.2:54123->147.75.40.42:443: read: connection timed out")
	reset := status.Error(codes.Unavailable, "error reading from server: read tcp 10.0.0.2:54123->147.75.40.42:443: read: connection reset by peer")
	windowsReset := status.Error(codes.Unavailable, "error reading from server: read tcp 192.168.1.5:64108->149.248.212.172:443: wsarecv: An existing connection was forcibly closed by the remote host.")
	windowsTimeout := status.Error(codes.Unavailable, "error reading from server: read tcp 192.168.1.5:64108->149.248.212.172:443: wsarecv: A connection attempt failed because the connected party did not properly respond after a period of time, or established connection failed because connected host has failed to respond.")
	closing := status.Error(codes.Canceled, "failed to push registry.example/app:deploy: Canceled: grpc: the client connection is closing")
	rawClosing := status.Error(codes.Canceled, "grpc: the client connection is closing")
	nestedRPCClosing := status.Error(codes.Canceled, "rpc error: code = Canceled desc = grpc: the client connection is closing")
	secondBuildFailure := status.Error(codes.Unknown, "second Depot build failed")
	for _, tc := range []struct {
		name             string
		firstEnsureErr   error
		secondEnsureErr  error
		firstAcquireErr  bool
		firstNotReady    bool
		firstErr         error
		secondErr        error
		firstStatusErr   bool
		syncDockerfile   bool
		publish          bool
		firstBadCA       bool
		secondBadCA      bool
		sameIssuer       bool
		sameWorker       bool
		sameBuild        bool
		proxy            bool
		scope            depotBuilderScope
		secrets          map[string]string
		wantFallback     bool
		cancelAfterFirst bool
		wantAttempts     int
		wantError        string
	}{
		{name: "recovered from provisioning error", firstEnsureErr: io.ErrUnexpectedEOF, wantAttempts: 2},
		{name: "provisioning retry limit", firstEnsureErr: io.ErrUnexpectedEOF, secondEnsureErr: io.ErrClosedPipe, wantAttempts: 2, wantError: "closed pipe"},
		{name: "recovered from acquisition error", firstAcquireErr: true, wantAttempts: 2},
		{name: "recovered from worker readiness timeout", firstNotReady: true, wantAttempts: 2},
		{name: "canceled during provisioning", firstEnsureErr: io.ErrUnexpectedEOF, cancelAfterFirst: true, wantAttempts: 1, wantError: "unexpected EOF"},
		{name: "graceful shutdown during solve", firstErr: drained, publish: true, wantAttempts: 2},
		{name: "graceful shutdown after inputs", firstErr: drained, syncDockerfile: true, publish: true, wantAttempts: 1, wantError: "graceful_stop"},
		{name: "graceful shutdown retry limit", firstErr: drained, secondErr: drained, wantAttempts: 2, wantError: "graceful_stop"},
		{name: "graceful shutdown after cancellation", firstErr: drained, cancelAfterFirst: true, wantAttempts: 1, wantError: "graceful_stop"},
		{name: "graceful shutdown on status alone", firstErr: drained, firstStatusErr: true, wantAttempts: 1, wantError: "failed to receive status"},
		{name: "other goaway", firstErr: status.Error(codes.Unavailable, strings.Replace(gracefulStopMessage, "graceful_stop", "other", 1)), wantAttempts: 1, wantError: "prior goaway"},
		{name: "shutdown text in build output", firstErr: status.Error(codes.Unavailable, "RUN: "+gracefulStopMessage), wantAttempts: 1, wantError: "graceful_stop"},
		{name: "wrong shutdown code", firstErr: status.Error(codes.Unknown, gracefulStopMessage), wantAttempts: 1, wantError: "graceful_stop"},
		{name: "recovered from status EOF", firstErr: eof, firstStatusErr: true, wantAttempts: 2},
		{name: "recovered from status timeout", firstErr: timedOut, firstStatusErr: true, wantAttempts: 2},
		{name: "recovered from connection timeout", firstErr: connectionTimedOut, firstStatusErr: true, wantAttempts: 2},
		{name: "recovered from status reset", firstErr: reset, firstStatusErr: true, wantAttempts: 2},
		{name: "recovered from Windows status reset", firstErr: windowsReset, firstStatusErr: true, wantAttempts: 2},
		{name: "recovered from Windows status timeout", firstErr: windowsTimeout, firstStatusErr: true, wantAttempts: 2},
		{name: "recovered on the same worker", firstErr: eof, sameWorker: true, wantAttempts: 2},
		{name: "recovered from closing connection", firstErr: closing, wantAttempts: 2},
		{name: "closing connection retry limit", firstErr: closing, secondErr: closing, wantAttempts: 2, wantError: "grpc: the client connection is closing"},
		{name: "recovered from raw closing connection", firstErr: rawClosing, wantAttempts: 2},
		{name: "raw closing connection returns final error", firstErr: rawClosing, secondErr: secondBuildFailure, wantAttempts: 2, wantError: "second Depot build failed"},
		{name: "recovered from nested RPC closing connection", firstErr: nestedRPCClosing, wantAttempts: 2},
		{name: "nested RPC closing connection returns final error", firstErr: nestedRPCClosing, secondErr: secondBuildFailure, wantAttempts: 2, wantError: "second Depot build failed"},
		{name: "recovered from mismatched worker CA", firstBadCA: true, sameIssuer: true, wantAttempts: 2},
		{name: "mismatched worker CA retry limit", firstBadCA: true, secondBadCA: true, wantAttempts: 2, wantError: "x509: certificate signed by unknown authority"},
		{name: "untrusted certificates for the same target", firstBadCA: true, secondBadCA: true, sameWorker: true, wantAttempts: 2, wantError: "x509: certificate signed by unknown authority", wantFallback: true},
		{name: "certificate signature diagnostic", firstBadCA: true, secondBadCA: true, sameWorker: true, sameIssuer: true, wantAttempts: 2, wantError: "unknown authority"},
		{name: "reused Depot build", firstBadCA: true, sameBuild: true, wantAttempts: 2, wantError: "unknown authority"},
		{name: "configured HTTPS proxy", firstBadCA: true, secondBadCA: true, sameWorker: true, proxy: true, wantAttempts: 2, wantError: "unknown authority"},
		{name: "app cache stays on Depot", firstBadCA: true, secondBadCA: true, sameWorker: true, scope: DepotBuilderScopeApp, wantAttempts: 2, wantError: "unknown authority"},
		{name: "build secrets stay on Depot", firstBadCA: true, secondBadCA: true, sameWorker: true, secrets: map[string]string{"KEY": "value"}, wantAttempts: 2, wantError: "unknown authority"},
		{name: "certificate failure after Solve", firstErr: eof, secondBadCA: true, sameWorker: true, wantAttempts: 2, wantError: "unknown authority"},
		{name: "retry limit", firstErr: eof, secondErr: eof, wantAttempts: 2, wantError: "error reading from server: EOF"},
		{name: "other unavailable", firstErr: status.Error(codes.Unavailable, "registry unavailable"), wantAttempts: 1, wantError: "registry unavailable"},
		{name: "unexpected EOF", firstErr: status.Error(codes.Unavailable, "error reading from server: unexpected EOF"), firstStatusErr: true, wantAttempts: 1, wantError: "unexpected EOF"},
		{name: "non-TCP read timeout", firstErr: status.Error(codes.Unavailable, "error reading from server: read unix /tmp/socket: read: operation timed out"), firstStatusErr: true, wantAttempts: 1, wantError: "operation timed out"},
		{name: "TLS record error", firstErr: status.Error(codes.Unavailable, "error reading from server: local error: tls: bad record MAC"), wantAttempts: 1, wantError: "bad record MAC"},
		{name: "local address exhaustion", firstErr: status.Error(codes.Unavailable, "error reading from server: dial tcp 10.0.0.2:443: connect: cannot assign requested address"), wantAttempts: 1, wantError: "cannot assign requested address"},
		{name: "other canceled", firstErr: status.Error(codes.Canceled, "build canceled"), wantAttempts: 1, wantError: "build canceled"},
		{name: "closing message with trailing text", firstErr: status.Error(codes.Canceled, "failed to push: Canceled: grpc: the client connection is closing (build canceled)"), wantAttempts: 1, wantError: "(build canceled)"},
		{name: "raw closing message with trailing text", firstErr: status.Error(codes.Canceled, "grpc: the client connection is closing (build canceled)"), wantAttempts: 1, wantError: "(build canceled)"},
		{name: "nested RPC closing message with trailing text", firstErr: status.Error(codes.Canceled, "rpc error: code = Canceled desc = grpc: the client connection is closing (build canceled)"), wantAttempts: 1, wantError: "(build canceled)"},
		{name: "other code with closing suffix", firstErr: status.Error(codes.Unknown, "build failed: Canceled: grpc: the client connection is closing"), wantAttempts: 1, wantError: "grpc: the client connection is closing"},
		{name: "build failure", firstErr: status.Error(codes.Unknown, "error reading from server: EOF"), wantAttempts: 1, wantError: "error reading from server: EOF"},
		{name: "canceled", firstErr: eof, cancelAfterFirst: true, wantAttempts: 1, wantError: "error reading from server: EOF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder.Reset()
			if tc.proxy {
				t.Setenv("HTTPS_PROXY", "http://proxy.invalid")
			}
			t.Setenv("TMPDIR", t.TempDir())
			testTimeout := 10 * time.Second
			if tc.firstNotReady {
				testTimeout = 20 * time.Second
			}
			ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
			defer cancel()
			streams, _, _, stderr := iostreams.Test()
			ctx = iostreams.NewContext(ctx, streams)
			ctx = config.NewContext(ctx, &config.Config{Tokens: &tokens.Tokens{}})

			const first, second = "first-depot-build", "second-depot-build"
			const firstWorkerID = "82d1104c0034d8"
			secondWorkerID := "a2d1104c0034d9"
			if tc.sameWorker {
				secondWorkerID = firstWorkerID
			}
			digest := "sha256:" + strings.Repeat("a", 64)
			firstWorker := &depotRetryWorker{solveErr: tc.firstErr}
			if tc.syncDockerfile {
				manager, err := session.NewManager()
				require.NoError(t, err)
				firstWorker.sessions = manager
				firstWorker.dest = t.TempDir()
			}
			if tc.firstStatusErr {
				firstWorker.statusErr = tc.firstErr
			}
			if tc.firstNotReady {
				firstWorker.readyErr = status.Error(codes.Unavailable, "worker not ready")
			}
			connections := map[string]*cliv1.GetBuildKitConnectionResponse{
				first:  serveDepotRetryWorker(t, firstWorker, firstWorkerID),
				second: serveDepotRetryWorker(t, &depotRetryWorker{solveErr: tc.secondErr, digest: digest}, secondWorkerID),
			}
			// A matching issuer name adds a signature diagnostic to the bare
			// unknown-authority error.
			issuer := "unrelated CA"
			if tc.sameIssuer {
				issuer = "depot test"
			}
			if tc.firstBadCA {
				wrongCA, _ := depotTestCertWithSubject(t, issuer)
				connections[first].GetActive().CaCert.Cert = wrongCA
			}
			if tc.secondBadCA {
				wrongCA, _ := depotTestCertWithSubject(t, issuer)
				connections[second].GetActive().CaCert.Cert = wrongCA
			}
			finished := make(chan *cliv1.FinishBuildRequest, 3)
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/proto")
				method := filepath.Base(r.URL.Path)
				// A retry can cancel a health report while it is being sent.
				if method == "ReportBuildHealth" {
					w.WriteHeader(http.StatusOK)

					return
				}
				body, err := io.ReadAll(r.Body)
				if !assert.NoError(t, err) {
					return
				}
				switch method {
				case "GetBuildKitConnection":
					req := &cliv1.GetBuildKitConnectionRequest{}
					if !assert.NoError(t, proto.Unmarshal(body, req)) || !assert.Contains(t, connections, req.BuildId) {
						return
					}
					if req.BuildId == first && tc.firstAcquireErr {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusUnauthorized)
						w.Write([]byte(`{"code":"unauthenticated","message":"Invalid token"}`))
						return
					}
					response, err := proto.Marshal(connections[req.BuildId])
					if assert.NoError(t, err) {
						w.Write(response)
					}
				case "FinishBuild":
					req := &cliv1.FinishBuildRequest{}
					if !assert.NoError(t, proto.Unmarshal(body, req)) {
						return
					}
					finished <- req
					if tc.cancelAfterFirst {
						cancel()
					}
				default:
					t.Errorf("unexpected SDK path %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(api.Close)
			t.Setenv("DEPOT_API_URL", api.URL)

			var attempts int
			var created []string
			var wantAttemptAttributes []map[string]string
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{EnsureDepotBuilderFunc: func(context.Context, uiex.EnsureDepotBuilderRequest) (*uiex.EnsureDepotBuilderResponse, error) {
				attempts++
				require.LessOrEqual(t, attempts, 2)
				require.Len(t, finished, len(created))

				id, ensureErr := first, tc.firstEnsureErr
				if attempts == 2 && !tc.sameBuild {
					id, ensureErr = second, tc.secondEnsureErr
				}
				attrs := make(map[string]string)
				wantAttemptAttributes = append(wantAttemptAttributes, attrs)
				if ensureErr != nil {
					if tc.cancelAfterFirst {
						cancel()
					}

					return nil, ensureErr
				}

				attrs["depot.build.id"] = id
				if id != first || !tc.firstAcquireErr {
					attrs["depot.worker.id"] = connections[id].GetActive().GetServerName()
				}
				created = append(created, id)

				return &uiex.EnsureDepotBuilderResponse{BuildId: &id, BuildToken: new("test-token")}, nil
			}})

			dir := t.TempDir()
			dockerfile := filepath.Join(dir, "Dockerfile")
			require.NoError(t, os.WriteFile(dockerfile, []byte("FROM scratch\n"), 0o600))
			attempt := func(ctx context.Context, streams *iostreams.IOStreams, opts ImageOptions, dockerfilePath string, state *build, scope depotBuilderScope, timeout time.Duration) (*DeploymentImage, bool, error) {
				if tc.firstNotReady && attempts == 0 {
					// Only the worker that never becomes ready needs a short provisioning deadline.
					timeout = 5 * time.Second
				}
				return depotBuildAttempt(ctx, streams, opts, dockerfilePath, state, scope, timeout)
			}
			image, err := depotBuildWithAttempt(ctx, streams, ImageOptions{WorkingDir: dir, DockerfilePath: dockerfile, Tag: "registry.example/app:deploy", Publish: tc.publish, BuildSecrets: tc.secrets}, dockerfile, newBuild(42, false), tc.scope, depotProvisionTimeout, attempt)
			require.Equal(t, tc.wantFallback, isDepotFallbackError(err))
			if tc.wantError == "" {
				require.NoError(t, err)
				require.Equal(t, digest, image.ID)
			} else {
				require.ErrorContains(t, err, tc.wantError)
				require.Nil(t, image)
			}
			require.Equal(t, tc.wantAttempts, attempts)
			if tc.syncDockerfile {
				data, readErr := os.ReadFile(filepath.Join(firstWorker.dest, "Dockerfile"))
				require.NoError(t, readErr)
				require.Equal(t, "FROM scratch\n", string(data))
			}
			require.Len(t, finished, len(created))
			require.Equal(t, tc.wantAttempts-1, strings.Count(stderr.String(), "Retrying the image build once"))
			if tc.firstBadCA || tc.firstNotReady || tc.firstAcquireErr {
				require.Zero(t, firstWorker.solveCalls)
			}
			var attemptAttributes []map[string]string
			for _, span := range recorder.Ended() {
				if span.Name() != "depot_build" {
					continue
				}
				attrs := make(map[string]string)
				for _, attr := range span.Attributes() {
					if strings.HasPrefix(string(attr.Key), "depot.") {
						attrs[string(attr.Key)] = attr.Value.AsString()
					}
				}
				attemptAttributes = append(attemptAttributes, attrs)
			}
			require.Equal(t, wantAttemptAttributes, attemptAttributes)
			for _, id := range created {
				result := <-finished
				require.Equal(t, id, result.BuildId)
				attemptErr, badCA := tc.firstErr, tc.firstBadCA
				if id == second {
					attemptErr, badCA = tc.secondErr, tc.secondBadCA
				}
				switch {
				case id == first && tc.firstAcquireErr:
					require.Contains(t, result.GetError().GetError(), "Invalid token")
				case id == first && tc.firstNotReady:
					require.Contains(t, result.GetError().GetError(), "timed out connecting to machine: context deadline exceeded")
					require.Contains(t, result.GetError().GetError(), "worker not ready")
				case status.Code(attemptErr) == codes.Canceled:
					require.NotNil(t, result.GetCanceled())
				case badCA:
					require.Contains(t, result.GetError().GetError(), "certificate signed by unknown authority")
				case attemptErr != nil:
					require.NotNil(t, result.GetError())
				default:
					require.NotNil(t, result.GetSuccess())
				}
			}
		})
	}
}

const depotHandshakeDeadlineMessage = `connection error: desc = "transport: authentication handshake failed: context deadline exceeded"`

func TestDepotBuildFallbackEligibility(t *testing.T) {
	handshakeDeadline := status.Error(codes.Unavailable, depotHandshakeDeadlineMessage)
	tlsTimeout := fmt.Errorf("timed out connecting to machine: %w: failed to list workers: %w", context.DeadlineExceeded, handshakeDeadline)
	wrongCode := fmt.Errorf("%w: %w", context.DeadlineExceeded, status.Error(codes.PermissionDenied, depotHandshakeDeadlineMessage))
	otherTimeout := fmt.Errorf("%w: %w", context.DeadlineExceeded, status.Error(codes.Unavailable, "worker reported: "+depotHandshakeDeadlineMessage))
	reset := status.Error(codes.Unavailable, `connection error: desc = "transport: authentication handshake failed: read tcp 127.0.0.1:1234->127.0.0.1:443: read: connection reset by peer"`)
	resetTimeout := fmt.Errorf("timed out connecting to machine: %w: %w", context.DeadlineExceeded, reset)
	windowsReset := status.Error(codes.Unavailable, `connection error: desc = "transport: authentication handshake failed: read tcp 127.0.0.1:1234->127.0.0.1:443: wsarecv: An existing connection was forcibly closed by the remote host."`)
	windowsResetTimeout := fmt.Errorf("timed out connecting to machine: %w: %w", context.DeadlineExceeded, windowsReset)

	handshakeEOF := status.Error(codes.Unavailable, `connection error: desc = "transport: authentication handshake failed: EOF"`)
	unknownAuthority := status.Error(codes.Unavailable, `connection error: desc = "transport: authentication handshake failed: x509: certificate signed by unknown authority"`)
	connectionTimeout := status.Error(codes.Unavailable, "error reading from server: read tcp 10.0.0.2:443: connection timed out")
	for _, tc := range []struct {
		name   string
		stages [2]string
		errs   [2]error
		want   bool
	}{
		{name: "both workers time out during TLS handshake", stages: [2]string{"tls_handshake", "tls_handshake"}, errs: [2]error{tlsTimeout, tlsTimeout}, want: true},
		{name: "handshake deadline before provisioning expires", stages: [2]string{"tls_handshake", "tls_handshake"}, errs: [2]error{tlsTimeout, handshakeDeadline}},
		{name: "handshake deadline with wrong code", stages: [2]string{"tls_handshake", "tls_handshake"}, errs: [2]error{wrongCode, tlsTimeout}},
		{name: "quoted handshake deadline", stages: [2]string{"tls_handshake", "tls_handshake"}, errs: [2]error{otherTimeout, tlsTimeout}},
		{name: "TLS reset then handshake deadline", stages: [2]string{"tls_handshake", "tls_handshake"}, errs: [2]error{resetTimeout, tlsTimeout}},
		{name: "handshake deadline then TLS reset", stages: [2]string{"tls_handshake", "tls_handshake"}, errs: [2]error{tlsTimeout, resetTimeout}},
		{name: "build ran before handshake deadline", stages: [2]string{"ready", "tls_handshake"}, errs: [2]error{tlsTimeout, tlsTimeout}},
		{name: "both workers time out with TLS resets", stages: [2]string{"tls_handshake", "tls_handshake"}, errs: [2]error{resetTimeout, resetTimeout}, want: true},
		{name: "both workers time out with Windows TLS resets", stages: [2]string{"tls_handshake", "tls_handshake"}, errs: [2]error{windowsResetTimeout, windowsResetTimeout}, want: true},
		{name: "Windows TLS reset without deadline", stages: [2]string{"tls_handshake", "tls_handshake"}, errs: [2]error{windowsResetTimeout, windowsReset}},
		{name: "TLS reset without deadline", stages: [2]string{"tls_handshake", "tls_handshake"}, errs: [2]error{resetTimeout, reset}},
		{name: "build ran before TLS reset", stages: [2]string{"ready", "tls_handshake"}, errs: [2]error{resetTimeout, resetTimeout}},
		{name: "certificate failure then TLS reset", stages: [2]string{"tls_handshake", "tls_handshake"}, errs: [2]error{unknownAuthority, resetTimeout}},
		{name: "TLS reset then EOF", stages: [2]string{"tls_handshake", "tls_handshake"}, errs: [2]error{resetTimeout, handshakeEOF}},
		{name: "both workers reach TLS EOF limit", stages: [2]string{"tls_handshake", "tls_handshake"}, errs: [2]error{handshakeEOF, handshakeEOF}, want: true},
		{name: "pending workers reach acquisition deadline", stages: [2]string{"acquire", "acquire"}, errs: [2]error{errDepotWorkerDeadline, errDepotWorkerDeadline}, want: true},
		{name: "repeated negative Depot DNS answers", stages: [2]string{"acquire", "acquire"}, errs: [2]error{connect.NewError(connect.CodeUnavailable, &net.DNSError{Name: "api.depot.dev", IsNotFound: true}), connect.NewError(connect.CodeUnavailable, &net.DNSError{Name: "api.depot.dev", IsNotFound: true})}, want: true},
		{name: "DNS timeout", stages: [2]string{"acquire", "acquire"}, errs: [2]error{connect.NewError(connect.CodeUnavailable, &net.DNSError{Name: "api.depot.dev", IsTimeout: true}), connect.NewError(connect.CodeUnavailable, &net.DNSError{Name: "api.depot.dev", IsTimeout: true})}},
		{name: "negative DNS during provisioning", stages: [2]string{"ensure_builder", "ensure_builder"}, errs: [2]error{connect.NewError(connect.CodeUnavailable, &net.DNSError{Name: "api.depot.dev", IsNotFound: true}), connect.NewError(connect.CodeUnavailable, &net.DNSError{Name: "api.depot.dev", IsNotFound: true})}},
		{name: "negative DNS after worker ready", stages: [2]string{"ready", "acquire"}, errs: [2]error{connect.NewError(connect.CodeUnavailable, &net.DNSError{Name: "api.depot.dev", IsNotFound: true}), connect.NewError(connect.CodeUnavailable, &net.DNSError{Name: "api.depot.dev", IsNotFound: true})}},
		{name: "other DNS name", stages: [2]string{"acquire", "acquire"}, errs: [2]error{connect.NewError(connect.CodeUnavailable, &net.DNSError{Name: "other.example", IsNotFound: true}), connect.NewError(connect.CodeUnavailable, &net.DNSError{Name: "other.example", IsNotFound: true})}},
		{name: "authentication refusal then negative DNS", stages: [2]string{"acquire", "acquire"}, errs: [2]error{connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("invalid token")), connect.NewError(connect.CodeUnavailable, &net.DNSError{Name: "api.depot.dev", IsNotFound: true})}},
		{name: "negative DNS then authentication refusal", stages: [2]string{"acquire", "acquire"}, errs: [2]error{connect.NewError(connect.CodeUnavailable, &net.DNSError{Name: "api.depot.dev", IsNotFound: true}), connect.NewError(connect.CodePermissionDenied, fmt.Errorf("forbidden"))}},
		{name: "negative DNS then other failure", stages: [2]string{"acquire", "acquire"}, errs: [2]error{connect.NewError(connect.CodeUnavailable, &net.DNSError{Name: "api.depot.dev", IsNotFound: true}), io.ErrUnexpectedEOF}},
		{name: "setup then acquisition deadline", stages: [2]string{"ensure_builder", "acquire"}, errs: [2]error{io.ErrUnexpectedEOF, errDepotWorkerDeadline}, want: true},
		{name: "certificate failure then acquisition deadline", stages: [2]string{"tls_handshake", "acquire"}, errs: [2]error{unknownAuthority, errDepotWorkerDeadline}},
		{name: "authentication refusal then acquisition deadline", stages: [2]string{"acquire", "acquire"}, errs: [2]error{connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("invalid token")), errDepotWorkerDeadline}},
		{name: "acquisition deadline then authentication refusal", stages: [2]string{"acquire", "acquire"}, errs: [2]error{errDepotWorkerDeadline, connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("invalid token"))}},
		{name: "build interrupted before acquisition deadline", stages: [2]string{"ready", "acquire"}, errs: [2]error{connectionTimeout, errDepotWorkerDeadline}},
		{name: "unrelated deadline after acquisition timeout", stages: [2]string{"acquire", "ensure_builder"}, errs: [2]error{errDepotWorkerDeadline, context.DeadlineExceeded}},
		{name: "first worker has unknown authority", stages: [2]string{"tls_handshake", "tls_handshake"}, errs: [2]error{unknownAuthority, handshakeEOF}},
		{name: "first worker has connection timeout", stages: [2]string{"tcp_connect", "tls_handshake"}, errs: [2]error{connectionTimeout, handshakeEOF}},
		{name: "second worker has another error", stages: [2]string{"tls_handshake", "tcp_connect"}, errs: [2]error{handshakeEOF, connectionTimeout}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			streams, _, _, _ := iostreams.Test()
			buildState := newBuild(42, false)
			attempts := 0
			_, err := depotBuildWithAttempt(t.Context(), streams, ImageOptions{}, "", buildState, DepotBuilderScopeOrganization, time.Second, func(_ context.Context, _ *iostreams.IOStreams, _ ImageOptions, _ string, state *build, _ depotBuilderScope, _ time.Duration) (*DeploymentImage, bool, error) {
				state.BuilderMeta.DepotConnectionStage = tc.stages[attempts]
				err := tc.errs[attempts]
				attempts++

				return nil, true, err
			})
			require.Equal(t, 2, attempts)
			require.Equal(t, tc.want, isDepotFallbackError(err))
		})
	}
}

// Ensure a pending Depot acquisition stops reporting health before flyctl
// finishes that build and requests a fresh one.
func TestDepotPendingAcquisitionStopsHealthBeforeRetry(t *testing.T) {
	const first, second = "pending-depot-build", "retry-depot-build"
	const provisionTimeout = 2 * time.Second
	digest := "sha256:" + strings.Repeat("a", 64)

	pending, err := proto.Marshal(&cliv1.GetBuildKitConnectionResponse{
		Connection: &cliv1.GetBuildKitConnectionResponse_Pending{
			Pending: &cliv1.GetBuildKitConnectionResponse_PendingConnection{WaitMs: 30_000},
		},
	})
	require.NoError(t, err)
	active, err := proto.Marshal(serveDepotRetryWorker(t, &depotRetryWorker{digest: digest}, "builder.test"))
	require.NoError(t, err)

	firstHealthStarted := make(chan struct{})
	firstHealthStopped := make(chan struct{})
	firstFinished := make(chan struct{})
	var firstHealthCalls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/proto")
		body, err := io.ReadAll(r.Body)
		if !assert.NoError(t, err) {
			return
		}

		switch filepath.Base(r.URL.Path) {
		case "GetBuildKitConnection":
			req := &cliv1.GetBuildKitConnectionRequest{}
			if !assert.NoError(t, proto.Unmarshal(body, req)) {
				return
			}
			if req.GetBuildId() == first {
				select {
				case <-firstHealthStarted:
					w.Write(pending)
				case <-r.Context().Done():
				}
			} else if assert.Equal(t, second, req.GetBuildId()) {
				w.Write(active)
			}
		case "ReportBuildHealth":
			req := &cliv1.ReportBuildHealthRequest{}
			if !assert.NoError(t, proto.Unmarshal(body, req)) {
				return
			}
			if req.GetBuildId() == first && assert.EqualValues(t, 1, firstHealthCalls.Add(1)) {
				close(firstHealthStarted)
				select {
				case <-r.Context().Done():
					close(firstHealthStopped)
				case <-t.Context().Done():
				}
			}
		case "FinishBuild":
			req := &cliv1.FinishBuildRequest{}
			if !assert.NoError(t, proto.Unmarshal(body, req)) {
				return
			}
			if req.GetBuildId() == first {
				assert.Contains(t, req.GetError().GetError(), context.DeadlineExceeded.Error())
				select {
				case <-firstHealthStopped:
					close(firstFinished)
				case <-time.After(time.Second):
					t.Error("first build was finished with a health report still running")
				}
			}
		default:
			t.Errorf("unexpected SDK path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(api.Close)
	t.Setenv("DEPOT_API_URL", api.URL)
	t.Setenv("TMPDIR", t.TempDir())

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	streams, _, _, _ := iostreams.Test()
	ctx = iostreams.NewContext(ctx, streams)
	ctx = config.NewContext(ctx, &config.Config{Tokens: &tokens.Tokens{}})
	attempts := 0
	ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{EnsureDepotBuilderFunc: func(context.Context, uiex.EnsureDepotBuilderRequest) (*uiex.EnsureDepotBuilderResponse, error) {
		attempts++
		id := first
		if attempts > 1 {
			require.Equal(t, 2, attempts)
			select {
			case <-firstFinished:
			default:
				t.Fatal("retried before the first build's health reporting stopped and the build finished")
			}
			id = second
		}

		return &uiex.EnsureDepotBuilderResponse{BuildId: &id, BuildToken: new("test-token")}, nil
	}})

	dir := t.TempDir()
	dockerfile := filepath.Join(dir, "Dockerfile")
	require.NoError(t, os.WriteFile(dockerfile, []byte("FROM scratch\n"), 0o600))
	image, err := depotBuild(ctx, streams, ImageOptions{WorkingDir: dir, DockerfilePath: dockerfile, Tag: "registry.example/app:deploy"}, dockerfile, newBuild(42, false), DepotBuilderScopeOrganization, provisionTimeout)
	require.NoError(t, err)
	require.Equal(t, digest, image.ID)
	require.Equal(t, 2, attempts)
	require.EqualValues(t, 1, firstHealthCalls.Load())
}

type depotRetryWorker struct {
	namedDepotWorker
	readyErr   error
	solveErr   error
	statusErr  error
	digest     string
	solveCalls int
	sessions   *session.Manager
	dest       string
}

func (w *depotRetryWorker) ListWorkers(ctx context.Context, req *control.ListWorkersRequest) (*control.ListWorkersResponse, error) {
	if w.readyErr != nil {
		return nil, w.readyErr
	}
	return w.namedDepotWorker.ListWorkers(ctx, req)
}

func (w *depotRetryWorker) Solve(ctx context.Context, req *control.SolveRequest) (*control.SolveResponse, error) {
	w.solveCalls++
	if w.sessions != nil {
		caller, err := w.sessions.Get(ctx, req.Session, false)
		if err != nil {
			return nil, err
		}
		if err := filesync.FSSync(ctx, caller, filesync.FSSendRequestOpt{
			Name: "dockerfile", DestDir: w.dest,
			Filter: func(_ string, st *fstypes.Stat) bool {
				st.Uid, st.Gid = uint32(os.Getuid()), uint32(os.Getgid())

				return true
			},
		}); err != nil {
			return nil, err
		}
	}
	if w.statusErr != nil {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if w.solveErr != nil {
		return nil, w.solveErr
	}
	descriptor := base64.StdEncoding.EncodeToString([]byte(`{"annotations":{"depot.containerimage.manifest":"{}"}}`))

	return &control.SolveResponse{ExporterResponse: map[string]string{
		"containerimage.digest":     w.digest,
		"containerimage.descriptor": descriptor,
	}}, nil
}

func (w *depotRetryWorker) Status(*control.StatusRequest, control.Control_StatusServer) error {
	return w.statusErr
}

func (w *depotRetryWorker) Session(stream control.Control_SessionServer) error {
	if w.sessions == nil {
		return nil
	}
	conn, closed, opts := grpchijack.Hijack(stream)
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	go func() {
		select {
		case <-closed:
			cancel()
		case <-ctx.Done():
		}
	}()

	return w.sessions.HandleConn(ctx, conn, opts)
}

func serveDepotRetryWorker(t *testing.T, worker *depotRetryWorker, serverName string) *cliv1.GetBuildKitConnectionResponse {
	t.Helper()
	certPEM, keyPEM := depotTestCert(t, serverName)
	cert, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})))
	control.RegisterControlServer(server, worker)
	go server.Serve(listener)
	t.Cleanup(server.Stop)

	return activeConnection("tcp://"+listener.Addr().String(), serverName, certPEM, keyPEM)
}

func serveDepotHandshakeEOF(t *testing.T, serverName string) *cliv1.GetBuildKitConnectionResponse {
	t.Helper()
	certPEM, keyPEM := depotTestCert(t, serverName)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 4096)
			_, _ = conn.Read(buf)
			conn.Close()
		}
	}()

	return activeConnection("tcp://"+listener.Addr().String(), serverName, certPEM, keyPEM)
}
