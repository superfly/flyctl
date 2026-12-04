package imgsrc

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cliv1 "github.com/depot/depot-go/proto/depot/cli/v1"
	control "github.com/moby/buildkit/api/services/control"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Ensure a build-phase Depot connection loss gets at most one fresh attempt,
// and the failed Depot build is finished before the next acquisition.
func TestDepotBuildRetry(t *testing.T) {
	eof := status.Error(codes.Unavailable, "error reading from server: EOF")
	closing := status.Error(codes.Canceled, "failed to push registry.example/app:deploy: Canceled: grpc: the client connection is closing")
	for _, tc := range []struct {
		name             string
		firstErr         error
		secondErr        error
		firstStatusErr   bool
		firstBadCA       bool
		secondBadCA      bool
		cancelAfterFirst bool
		wantAttempts     int
		wantError        string
	}{
		{name: "recovered from status EOF", firstErr: eof, firstStatusErr: true, wantAttempts: 2},
		{name: "recovered from closing connection", firstErr: closing, wantAttempts: 2},
		{name: "closing connection retry limit", firstErr: closing, secondErr: closing, wantAttempts: 2, wantError: "grpc: the client connection is closing"},
		{name: "recovered from mismatched worker CA", firstBadCA: true, wantAttempts: 2},
		{name: "mismatched worker CA retry limit", firstBadCA: true, secondBadCA: true, wantAttempts: 2, wantError: "x509: certificate signed by unknown authority"},
		{name: "retry limit", firstErr: eof, secondErr: eof, wantAttempts: 2, wantError: "error reading from server: EOF"},
		{name: "other unavailable", firstErr: status.Error(codes.Unavailable, "registry unavailable"), wantAttempts: 1, wantError: "registry unavailable"},
		{name: "other canceled", firstErr: status.Error(codes.Canceled, "build canceled"), wantAttempts: 1, wantError: "build canceled"},
		{name: "closing message with trailing text", firstErr: status.Error(codes.Canceled, "failed to push: Canceled: grpc: the client connection is closing (build canceled)"), wantAttempts: 1, wantError: "(build canceled)"},
		{name: "other code with closing suffix", firstErr: status.Error(codes.Unknown, "build failed: Canceled: grpc: the client connection is closing"), wantAttempts: 1, wantError: "grpc: the client connection is closing"},
		{name: "build failure", firstErr: status.Error(codes.Unknown, "error reading from server: EOF"), wantAttempts: 1, wantError: "error reading from server: EOF"},
		{name: "canceled", firstErr: eof, cancelAfterFirst: true, wantAttempts: 1, wantError: "error reading from server: EOF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			streams, _, _, stderr := iostreams.Test()
			ctx = iostreams.NewContext(ctx, streams)
			ctx = config.NewContext(ctx, &config.Config{Tokens: &tokens.Tokens{}})

			const first, second = "first-depot-build", "second-depot-build"
			digest := "sha256:" + strings.Repeat("a", 64)
			firstWorker := &depotRetryWorker{solveErr: tc.firstErr}
			if tc.firstStatusErr {
				firstWorker.statusErr = tc.firstErr
			}
			connections := map[string]*cliv1.GetBuildKitConnectionResponse{
				first:  serveDepotRetryWorker(t, firstWorker),
				second: serveDepotRetryWorker(t, &depotRetryWorker{solveErr: tc.secondErr, digest: digest}),
			}
			if tc.firstBadCA {
				wrongCA, _ := depotTestCert(t)
				connections[first].GetActive().CaCert.Cert = wrongCA
			}
			if tc.secondBadCA {
				wrongCA, _ := depotTestCert(t)
				connections[second].GetActive().CaCert.Cert = wrongCA
			}
			finished := make(chan *cliv1.FinishBuildRequest, 3)
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/proto")
				body, err := io.ReadAll(r.Body)
				if !assert.NoError(t, err) {
					return
				}
				switch filepath.Base(r.URL.Path) {
				case "GetBuildKitConnection":
					req := &cliv1.GetBuildKitConnectionRequest{}
					if !assert.NoError(t, proto.Unmarshal(body, req)) || !assert.Contains(t, connections, req.BuildId) {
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
				case "ReportBuildHealth":
					w.WriteHeader(http.StatusOK)
				default:
					t.Errorf("unexpected SDK path %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(api.Close)
			t.Setenv("DEPOT_API_URL", api.URL)

			var attempted []string
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{EnsureDepotBuilderFunc: func(context.Context, uiex.EnsureDepotBuilderRequest) (*uiex.EnsureDepotBuilderResponse, error) {
				id := first
				if len(attempted) > 0 {
					require.Len(t, attempted, 1)
					require.Len(t, finished, 1)
					id = second
				}
				attempted = append(attempted, id)

				return &uiex.EnsureDepotBuilderResponse{BuildId: &id, BuildToken: new("test-token")}, nil
			}})

			dir := t.TempDir()
			dockerfile := filepath.Join(dir, "Dockerfile")
			require.NoError(t, os.WriteFile(dockerfile, []byte("FROM scratch\n"), 0o600))
			builder := &DepotBuilder{Scope: DepotBuilderScopeOrganization}
			image, _, err := builder.Run(ctx, nil, streams, ImageOptions{WorkingDir: dir, DockerfilePath: dockerfile, Tag: "registry.example/app:deploy"}, newBuild(42, false))
			if tc.wantError == "" {
				require.NoError(t, err)
				require.Equal(t, digest, image.ID)
			} else {
				require.ErrorContains(t, err, tc.wantError)
				require.Nil(t, image)
			}
			require.Len(t, attempted, tc.wantAttempts)
			require.Len(t, finished, tc.wantAttempts)
			require.Equal(t, tc.wantAttempts-1, strings.Count(stderr.String(), "Retrying the image build once"))
			if tc.firstBadCA {
				require.Zero(t, firstWorker.solveCalls)
			}
			for _, id := range attempted {
				result := <-finished
				require.Equal(t, id, result.BuildId)
				attemptErr, badCA := tc.firstErr, tc.firstBadCA
				if id == second {
					attemptErr, badCA = tc.secondErr, tc.secondBadCA
				}
				if status.Code(attemptErr) == codes.Canceled {
					require.NotNil(t, result.GetCanceled())
				} else if attemptErr != nil || badCA {
					require.NotNil(t, result.GetError())
				} else {
					require.NotNil(t, result.GetSuccess())
				}
			}
		})
	}
}

type depotRetryWorker struct {
	namedDepotWorker
	solveErr   error
	statusErr  error
	digest     string
	solveCalls int
}

func (w *depotRetryWorker) Solve(ctx context.Context, _ *control.SolveRequest) (*control.SolveResponse, error) {
	w.solveCalls++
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

func (*depotRetryWorker) Session(control.Control_SessionServer) error {
	return nil
}

func serveDepotRetryWorker(t *testing.T, worker *depotRetryWorker) *cliv1.GetBuildKitConnectionResponse {
	t.Helper()
	certPEM, keyPEM := depotTestCert(t)
	cert, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})))
	control.RegisterControlServer(server, worker)
	go server.Serve(listener)
	t.Cleanup(server.Stop)

	return activeConnection("tcp://"+listener.Addr().String(), "builder.test", certPEM, keyPEM)
}
