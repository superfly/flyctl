package imgsrc

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dockerclient "github.com/docker/docker/client"
	control "github.com/moby/buildkit/api/services/control"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/config"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type disconnectedBuilder struct {
	control.UnimplementedControlServer
	activeFirst     bool
	stall           bool
	cancel          context.CancelFunc
	statuses        []*control.VertexStatus
	t               *testing.T
	failure         error
	event           *control.BuildHistoryEvent
	ref             atomic.Value
	solves, lookups atomic.Int32
}

func (b *disconnectedBuilder) Solve(_ context.Context, r *control.SolveRequest) (*control.SolveResponse, error) {
	b.ref.Store(r.Ref)
	b.solves.Add(1)
	return nil, b.failure
}

func (b *disconnectedBuilder) Status(req *control.StatusRequest, s control.Control_StatusServer) error {
	if b.lookups.Load() > 0 && b.statuses != nil {
		if req.Ref != b.ref.Load() {
			b.t.Error("wrong status ref")
		}
		return s.Send(&control.StatusResponse{Statuses: b.statuses})
	}

	return nil
}

func (b *disconnectedBuilder) Session(s control.Control_SessionServer) error {
	<-s.Context().Done()
	return s.Context().Err()
}

func (b *disconnectedBuilder) ListenBuildHistory(r *control.BuildHistoryRequest, s control.Control_ListenBuildHistoryServer) error {
	b.lookups.Add(1)
	if r.Ref == "" || r.Ref != b.ref.Load() || r.EarlyExit {
		b.t.Error("history read was not scoped to this solve")
		return nil
	}
	if b.stall {
		// Check the history budget directly. The initial Solve can spend
		// additional time shutting down its own status and session streams.
		deadline, ok := s.Context().Deadline()
		if !ok || time.Until(deadline) > 5*time.Second {
			b.t.Error("expected a five-second history deadline")
			return nil
		}
	}
	if b.cancel != nil {
		b.cancel()
	}
	if b.cancel != nil || b.stall {
		<-s.Context().Done()
		return s.Context().Err()
	}
	if b.event == nil {
		return nil
	}
	if b.event.Record.Ref == "" {
		b.event.Record.Ref = r.Ref
	}
	if b.activeFirst {
		if err := s.Send(&control.BuildHistoryEvent{Type: control.BuildHistoryEventType_STARTED, Record: &control.BuildHistoryRecord{Ref: r.Ref}}); err != nil {
			return err
		}
	}

	return s.Send(b.event)
}

func TestDisconnectedDockerSolve(t *testing.T) {
	id := digest.FromString("solve result").String()
	tag := "registry.fly.io/demo:deployment-01M8SCPC83KX7AFGGTSV69RDH7"
	eof := status.Error(codes.Unavailable, "error reading from server: EOF")
	closing := status.Error(codes.Canceled, "grpc: the client connection is closing")
	for _, tc := range []struct {
		name                    string
		failure                 error
		remoteHTTPS             bool
		label                   string
		wantLookup, wantSuccess bool
	}{
		{"finishes during lookup", eof, true, "", true, true},
		{"read timeout", status.Error(codes.Unavailable, "error reading from server: read tcp: operation timed out"), true, "", true, true},
		{"completed", eof, true, "", true, true},
		{"closing connection", closing, true, "", true, true},
		{"stalled history", eof, true, "", true, false},
		{"pre-submission EOF", status.Error(codes.Unavailable, "connection error: desc = EOF"), true, "", false, false},
		{"classic", eof, true, "", true, true},
		{"classic tag replaced", eof, true, "", true, false},
		{"classic different vertices", eof, true, "", true, false},
		{"classic conflicting write", eof, true, "", true, false},
		{"classic incomplete", eof, true, "", true, false},
		{"classic large log", eof, true, "", true, false},
		{"canceled during lookup", eof, true, "", true, false},
		{"caller canceled", status.Error(codes.Canceled, "context canceled"), true, "", false, false},
		{"active", eof, true, "", true, false},
		{"failed", eof, true, "", true, false},
		{"unrelated record", eof, true, "", true, false},
		{"tag replaced", eof, true, "", true, false},
		{"no history", eof, true, "", true, false},
		{"custom tag", eof, true, "custom", false, false},
		{"WireGuard or local Docker", eof, false, "", false, false},
		{"authentication", status.Error(codes.Unauthenticated, "bad credentials"), true, "", false, false},
		{"upgrade refused", status.Error(codes.Unavailable, "connection error: unable to upgrade to h2c, received 500"), true, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			event := &control.BuildHistoryEvent{Type: control.BuildHistoryEventType_COMPLETE, Record: &control.BuildHistoryRecord{CompletedAt: timestamppb.Now(), Result: &control.BuildResultInfo{Results: map[int64]*control.Descriptor{0: {Digest: id}}}}}
			tagID := id
			switch tc.name {
			case "active":
				event.Type = control.BuildHistoryEventType_STARTED
			case "failed":
				event.Record.Error = status.New(codes.Internal, "build failed").Proto()
			case "unrelated record":
				event.Record.Ref = "another-ref"
			case "tag replaced":
				tagID = digest.FromString("another image").String()
			case "no history":
				event = nil
			}
			b := &disconnectedBuilder{t: t, failure: tc.failure, event: event, activeFirst: tc.name == "finishes during lookup"}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			b.stall = tc.name == "stalled history"
			if tc.name == "canceled during lookup" {
				b.cancel = cancel
			}
			if strings.HasPrefix(tc.name, "classic") {
				event.Record.Result = nil
				event.Record.Logs = &control.Descriptor{Size: 2048}
				event.Record.Exporters = []*control.Exporter{{Type: "moby", Attrs: map[string]string{"name": tag}}}
				b.statuses = []*control.VertexStatus{
					{ID: "writing image " + id, Vertex: "export", Completed: timestamppb.Now()},
					{ID: "naming to " + tag, Vertex: "export", Completed: timestamppb.Now()},
				}
				switch tc.name {
				case "classic tag replaced":
					tagID = digest.FromString("another image").String()
				case "classic different vertices":
					b.statuses[0].Vertex = "other"
				case "classic conflicting write":
					b.statuses = append(b.statuses, &control.VertexStatus{ID: "writing image " + digest.FromString("other").String(), Vertex: "export", Completed: timestamppb.Now()})
				case "classic incomplete":
					b.statuses[1].Completed = nil
				case "classic large log":
					event.Record.Logs.Size = 10 << 20
				}
			}
			g := grpc.NewServer()
			control.RegisterControlServer(g, b)
			defer g.Stop()
			var connections atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/grpc") {
					c, buf, err := w.(http.Hijacker).Hijack()
					if err != nil {
						return
					}
					defer c.Close()
					fmt.Fprint(buf, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n")
					buf.Flush()
					// The original transport can no longer serve RPCs after the closing error.
					first := connections.Add(1) == 1
					handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if first && tc.name == "closing connection" && strings.HasSuffix(r.URL.Path, "/ListenBuildHistory") {
							http.Error(w, "connection closing", http.StatusServiceUnavailable)
							return
						}
						g.ServeHTTP(w, r)
					})
					(&http2.Server{}).ServeConn(c, &http2.ServeConnOpts{Handler: handler})

					return
				}
				if strings.HasSuffix(r.URL.Path, "/images/"+tag+"/json") {
					fmt.Fprintf(w, `{"Id":%q}`, tagID)
					return
				}
				if strings.HasSuffix(r.URL.Path, "/_ping") {
					fmt.Fprint(w, "OK")
					return
				}
				t.Errorf("unexpected Docker request %s", r.URL.Path)
				http.NotFound(w, r)
			}))
			defer server.Close()
			docker, err := dockerclient.NewClientWithOpts(dockerclient.WithHost("tcp://"+strings.TrimPrefix(server.URL, "http://")), dockerclient.WithVersion("1.47"))
			require.NoError(t, err)
			defer docker.Close()
			dir := t.TempDir()
			file := filepath.Join(dir, "Dockerfile")
			require.NoError(t, os.WriteFile(file, []byte("FROM scratch\n"), 0600))
			ctx = config.NewContext(ctx, &config.Config{Tokens: tokens.Parse("")})
			got, err := runBuildKitBuild(ctx, docker, ImageOptions{WorkingDir: dir, Tag: tag, ImageLabel: tc.label}, file, nil, tc.remoteHTTPS)
			require.EqualValues(t, 1, b.solves.Load())
			if tc.wantLookup {
				require.EqualValues(t, 1, b.lookups.Load())
			} else {
				require.Zero(t, b.lookups.Load())
			}
			if tc.wantSuccess {
				require.NoError(t, err)
				require.Equal(t, id, got)
			} else {
				require.Error(t, err)
				require.Empty(t, got)
				require.ErrorContains(t, err, status.Convert(tc.failure).Message())
			}
		})
	}
}
