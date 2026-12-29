package imgsrc

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	control "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/session/auth"
	"github.com/moby/buildkit/session/secrets"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

func TestDepotSolveStreamFailure(t *testing.T) {
	shutdown := status.Error(codes.Unavailable, gracefulStopMessage)
	for _, tc := range []struct {
		name                string
		streamErr           error
		input, cancelCaller bool
		wantWait            time.Duration
	}{
		{name: "pending solve", streamErr: shutdown, wantWait: time.Second},
		{name: "caller canceled", streamErr: shutdown, cancelCaller: true},
		{name: "already sent inputs", streamErr: shutdown, input: true},
		{name: "ordinary stream failure", streamErr: errors.New("status failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var solve depotSolve
				solve.inputRequested.Store(tc.input)
				groupCtx, fail := context.WithCancelCause(ctx)
				solveCtx, stop := solve.solveContext(ctx, groupCtx)
				defer stop()
				start := time.Now()
				fail(tc.streamErr)
				synctest.Wait()
				if tc.cancelCaller {
					require.NoError(t, solveCtx.Err())
					cancel()
				}
				<-solveCtx.Done()
				require.Equal(t, tc.wantWait, time.Since(start))
				if tc.wantWait > 0 {
					require.ErrorIs(t, context.Cause(solveCtx), context.Canceled)
				}
			})
		})
	}
}

// Keep the Depot request and session aligned with Client.Solve as we upgrade BuildKit.
func TestDepotSolveMatchesBuildKit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	manager, err := session.NewManager()
	require.NoError(t, err)
	worker := &depotSolveWorker{
		depotRetryWorker: depotRetryWorker{sessions: manager, dest: t.TempDir()},
		requests:         make(chan *control.SolveRequest, 2),
		refs:             make(chan string, 2),
	}
	c := newDepotSolveClient(t, ctx, worker)

	opts := ImageOptions{
		WorkingDir: t.TempDir(), Tag: "registry.example/app:deploy", Publish: true,
		Target: "final", NoCache: true, Compression: "zstd", CompressionLevel: 5,
		BuildArgs: map[string]string{"ARG": "value"}, Label: map[string]string{"label": "value"},
		BuildSecrets: map[string]string{"fixture": "example"},
	}
	path := filepath.Join(opts.WorkingDir, "Dockerfile.test")
	require.NoError(t, os.WriteFile(path, []byte("FROM scratch AS final\n"), 0600))
	want, err := buildImage(ctx, c, opts, path)
	require.NoError(t, err)
	got, retry, err := buildDepotImage(ctx, c, opts, path)
	require.NoError(t, err)
	require.False(t, retry)
	require.Equal(t, want, got)

	require.Len(t, worker.requests, 2)
	require.Len(t, worker.refs, 2)
	first, second := <-worker.requests, <-worker.requests
	require.Equal(t, first.Ref, <-worker.refs)
	require.Equal(t, second.Ref, <-worker.refs)
	require.NotEmpty(t, second.Ref)
	require.NotEmpty(t, second.Session)
	require.NotEqual(t, first.Ref, second.Ref)
	require.NotEqual(t, first.Session, second.Session)
	first.Ref, first.Session = second.Ref, second.Session
	require.True(t, proto.Equal(first, second), "BuildKit %v, Depot %v", first, second)
}

func newDepotSolveClient(t *testing.T, ctx context.Context, worker control.ControlServer) *client.Client {
	t.Helper()
	server := grpc.NewServer()
	control.RegisterControlServer(server, worker)
	listener := bufconn.Listen(1024 * 1024)
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	c, err := client.New(ctx, "tcp://builder.test:1234", client.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		return listener.DialContext(ctx)
	}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })

	return c
}

func TestDepotSolveStatusFirst(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c := newDepotSolveClient(t, ctx, &depotProgressWorker{})
	dir := t.TempDir()
	_, retry, err := buildDepotImage(ctx, c, ImageOptions{WorkingDir: dir}, filepath.Join(dir, "Dockerfile"))
	require.ErrorContains(t, err, "graceful_stop")
	require.True(t, retry)
}

func TestDepotSolveDisplayFailure(t *testing.T) {
	t.Setenv("BUILDKIT_PROGRESS", "invalid")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	worker := &depotProgressWorker{}
	c := newDepotSolveClient(t, ctx, worker)
	dir := t.TempDir()
	done := make(chan error, 1)
	go func() {
		_, _, err := buildDepotImage(ctx, c, ImageOptions{WorkingDir: dir}, filepath.Join(dir, "Dockerfile"))
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorContains(t, err, "invalid progress mode")
	case <-ctx.Done():
		t.Fatal("blocked sending progress after the display exited")
	}
}

type depotProgressWorker struct{ depotRetryWorker }

func (*depotProgressWorker) Status(_ *control.StatusRequest, stream control.Control_StatusServer) error {
	if err := stream.Send(&control.StatusResponse{}); err != nil {
		return err
	}

	return status.Error(codes.Unavailable, gracefulStopMessage)
}

// The worker loses both streams, but the unary error arrives later.
func (*depotProgressWorker) Solve(ctx context.Context, _ *control.SolveRequest) (*control.SolveResponse, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(100 * time.Millisecond):
		return nil, status.Error(codes.Unavailable, gracefulStopMessage)
	}
}

type depotSolveWorker struct {
	depotRetryWorker
	requests chan *control.SolveRequest
	refs     chan string
}

func (w *depotSolveWorker) Solve(ctx context.Context, req *control.SolveRequest) (*control.SolveResponse, error) {
	caller, err := w.sessions.Get(ctx, req.Session, false)
	if err != nil {
		return nil, err
	}
	if !caller.Supports(auth.Auth_Credentials_FullMethodName) {
		return nil, errors.New("missing auth provider")
	}
	data, err := secrets.GetSecret(ctx, caller, "fixture")
	if err != nil {
		return nil, err
	}
	if string(data) != "example" {
		return nil, errors.New("missing build secret")
	}
	w.requests <- req

	return w.depotRetryWorker.Solve(ctx, req)
}

func (w *depotSolveWorker) Status(req *control.StatusRequest, stream control.Control_StatusServer) error {
	w.refs <- req.Ref

	return stream.Send(&control.StatusResponse{})
}
