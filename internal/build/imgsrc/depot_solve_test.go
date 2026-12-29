package imgsrc

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	control "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/session/auth"
	"github.com/moby/buildkit/session/secrets"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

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
	server := grpc.NewServer()
	control.RegisterControlServer(server, worker)
	listener := bufconn.Listen(1024 * 1024)
	go server.Serve(listener)
	defer server.Stop()
	c, err := client.New(ctx, "tcp://builder.test:1234", client.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		return listener.DialContext(ctx)
	}))
	require.NoError(t, err)
	defer c.Close()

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
