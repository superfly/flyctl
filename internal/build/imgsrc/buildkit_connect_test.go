package imgsrc

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	control "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/client"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/mock"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type infoServer struct {
	control.UnimplementedControlServer
	err error
}

func (s infoServer) Info(context.Context, *control.InfoRequest) (*control.InfoResponse, error) {
	return &control.InfoResponse{}, s.err
}

// Ensure an unresponsive endpoint gets one new connection to the same
// server before the build, and never causes an extra provisioning fallback.
func TestBuildkitInfoReconnect(t *testing.T) {
	for _, tc := range []struct {
		name         string
		dials        int32
		ok, fallback bool
	}{
		{"silent then healthy", 2, true, false},
		{"preface error then healthy", 2, true, false},
		{"both silent", 2, false, false},
		{"permission denied", 1, false, false},
		{"dial deadline then healthy", 2, true, false},
		{"dial refused", 1, false, true},
		{"TCP timeout then healthy", 2, true, false},
		{"two preface failures", 2, false, false},
		{"blocked dial then healthy", 2, true, false},
		{"caller canceled", 1, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := grpc.NewServer()
			lis := bufconn.Listen(1 << 20)
			svc := infoServer{}
			if tc.name == "permission denied" {
				svc.err = status.Error(codes.PermissionDenied, "denied")
			}
			control.RegisterControlServer(server, svc)
			go func() { _ = server.Serve(lis) }()
			defer server.Stop()
			recorder := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
			defer provider.Shutdown(context.Background())
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ctx, span := provider.Tracer("test").Start(ctx, "connect")
			defer span.End()
			var dials atomic.Int32
			dial := client.WithContextDialer(func(dialCtx context.Context, addr string) (net.Conn, error) {
				n := dials.Add(1)
				if tc.name == "TCP timeout then healthy" && n == 1 {
					return nil, errors.New("dial tcp 127.0.0.1:1234: i/o timeout")
				}
				if tc.name == "dial refused" {
					return nil, errors.New("connection refused")
				}
				if tc.name == "dial deadline then healthy" && n == 1 {
					return nil, context.DeadlineExceeded
				}
				if tc.name == "blocked dial then healthy" && n == 1 {
					<-dialCtx.Done()
					return nil, dialCtx.Err()
				}
				if tc.name == "caller canceled" {
					cancel()
					return nil, context.Canceled
				}
				if tc.name == "two preface failures" || tc.name == "preface error then healthy" && n == 1 {
					return nil, errors.New("error reading server preface: use of closed network connection")
				}
				if tc.name == "both silent" || tc.name == "silent then healthy" && n == 1 {
					c, peer := net.Pipe()
					go func() { defer peer.Close(); _, _ = io.Copy(io.Discard, peer) }()
					return c, nil
				}
				conn, err := lis.DialContext(dialCtx)
				if err != nil {
					return nil, err
				}

				return &buildkitConn{Conn: conn, span: span}, nil
			})
			repairs := 0
			c, fallback, err := probeBuildkit(ctx, "tcp://builder.test:1234", 350*time.Millisecond, true, func() bool { repairs++; return false }, dial)
			require.Equal(t, int(tc.dials)-1, repairs)
			if c != nil {
				defer c.Close()
			}
			require.Equal(t, tc.fallback, fallback)
			if tc.ok {
				require.NoError(t, err)
				cancel()
				// The connection budget does not own the lifetime of the build.
				next, stop := context.WithTimeout(t.Context(), time.Second)
				defer stop()
				_, err = c.Info(next)
				require.NoError(t, err)
				span.End()
				var bytes int
				for _, s := range recorder.Ended() {
					for _, e := range s.Events() {
						if e.Name == "buildkit.first_byte" {
							bytes++
						}
					}
				}
				require.Equal(t, 1, bytes)
			} else {
				require.Error(t, err)
				require.Nil(t, c)
			}
			require.Equal(t, tc.dials, dials.Load())
		})
	}
}

// Ensure a preface failure hands confirmed builder problems to the
// existing repair path. A healthy builder only needs a new connection.
func TestBuilderRepairAfterPrefaceFailure(t *testing.T) {
	for _, tc := range []struct {
		state  string
		port   int
		repair bool
	}{
		{"stopped", 1234, true}, {"starting", 1234, true}, {"stopping", 1234, true},
		{"created", 1234, true}, {"started", 1234, false}, {"stopped", 2375, true},
	} {
		api := &mock.FlapsClient{ListFunc: func(context.Context, string, string) ([]*fly.Machine, error) {
			return []*fly.Machine{{ID: "m1", State: tc.state, Config: &fly.MachineConfig{Services: []fly.MachineService{{InternalPort: tc.port}}}}}, nil
		}}
		ctx := flapsutil.NewContextWithClient(testingContext(t), api)
		b := &BuildkitBuilder{provisioner: &Provisioner{buildkitImage: "builder"}}
		var dials atomic.Int32
		dial := client.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			dials.Add(1)
			return nil, errors.New("error reading server preface: EOF")
		})
		needsRepair := func() bool { return b.builderNeedsRepair(ctx, &flaps.App{Name: "existing"}) }
		_, fallback, err := probeBuildkit(ctx, "tcp://builder.test:1234", time.Second, true, needsRepair, dial)
		require.Error(t, err)
		require.Equal(t, tc.repair, fallback)
		if tc.repair {
			require.Equal(t, int32(1), dials.Load())
		} else {
			require.Equal(t, int32(2), dials.Load())
		}
	}
}
