package imgsrc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"sync/atomic"
	"time"

	control "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/identity"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/session/filesync"
	"github.com/moby/buildkit/util/grpcerrors"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/pkg/errors"
	"github.com/tonistiigi/fsutil"
	fstypes "github.com/tonistiigi/fsutil/types"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
)

type depotSolve struct {
	rpcErr         error
	inputRequested atomic.Bool
}

func (s *depotSolve) retryable(err error, compressionRetried bool) bool {
	if !isDepotGracefulStop(s.rpcErr) {
		return isDepotConnectionLoss(err)
	}

	// Status can fail after a successful Solve. Even a lost Solve response
	// can hide a completed push once the worker has read the Dockerfile.
	return !compressionRetried && !s.inputRequested.Load() && isDepotGracefulStop(err)
}

func isDepotGracefulStop(err error) bool {
	st, ok := grpcerrors.AsGRPCStatus(err)
	return ok && st != nil && st.Code() == codes.Unavailable &&
		st.Message() == `closing transport due to: connection error: desc = "error reading from server: EOF", received prior goaway: code: NO_ERROR, debug data: "graceful_stop"`
}

// Keep the first stream error, but let an in-flight Solve report the same
// shutdown before canceling it. Caller cancellation always reaches Solve
// directly. A missing response at the deadline is not evidence for a retry.
func (s *depotSolve) solveContext(ctx, groupCtx context.Context) (context.Context, context.CancelFunc) {
	solveCtx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(groupCtx, func() {
		cause := context.Cause(groupCtx)
		if !s.inputRequested.Load() && isDepotGracefulStop(cause) {
			select {
			case <-solveCtx.Done():
				return
			case <-time.After(time.Second):
				cause = context.Canceled
			}
		}
		cancel(cause)
	})

	return solveCtx, func() {
		stop()
		cancel(context.Canceled)
	}
}

// Client.Solve returns the first error from Solve, Status or Session. Use the
// same connection's control API for Depot's single Dockerfile image export so
// we can check the unary result even when the status stream fails first.
func (s *depotSolve) run(ctx context.Context, c *client.Client, opt client.SolveOpt, ch chan *client.SolveStatus, displayDone <-chan struct{}) (*client.SolveResponse, error) {
	defer close(ch)

	// As in BuildKit, drain progress independently of Solve cancellation.
	streamCtx, stop := context.WithCancel(trace.ContextWithSpan(context.Background(), trace.SpanFromContext(ctx)))
	defer stop()
	sess, err := session.NewSession(streamCtx, opt.SharedKey)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create session")
	}
	group, groupCtx := errgroup.WithContext(ctx)
	sess.Allow(filesync.NewFSSyncProvider(filesync.StaticDirSource(opt.LocalMounts), func(_ string, filter *fsutil.FilterOpt) error {
		// dockerfile.v0 must request local files before executing any steps.
		s.inputRequested.Store(true)
		// During the grace period collect only the pending result. A live
		// session must not start feeding a build after Status failed.
		if err := groupCtx.Err(); err != nil {
			return err
		}
		// Match the ownership of Client.Solve's local mounts.
		filter.Map = func(_ string, st *fstypes.Stat) fsutil.MapResult {
			st.Uid, st.Gid = 0, 0

			return fsutil.MapResultKeep
		}

		return nil
	}))
	for _, provider := range opt.Session {
		sess.Allow(provider)
	}

	export := opt.Exports[0]
	req := &control.SolveRequest{
		Ref:           identity.NewID(),
		Session:       sess.ID(),
		Internal:      opt.Internal,
		Frontend:      opt.Frontend,
		FrontendAttrs: opt.FrontendAttrs,
		Cache:         &control.CacheOptions{},
		Exporters:     []*control.Exporter{{Type: export.Type, Attrs: export.Attrs}},
		// Older workers read the single-export fields.
		ExporterDeprecated:      export.Type,
		ExporterAttrsDeprecated: export.Attrs,
	}
	api := c.ControlClient()
	solveCtx, cancelSolve := s.solveContext(ctx, groupCtx)
	defer cancelSolve()
	group.Go(func() error { return sess.Run(streamCtx, c.Dialer()) })
	activity := make(chan struct{}, 1)
	var resp *control.SolveResponse
	group.Go(func() error {
		resp, s.rpcErr = api.Solve(solveCtx, req)
		go stopIdleDepotStreams(streamCtx, stop, activity)
		_ = sess.Close()

		return errors.Wrap(s.rpcErr, "failed to solve")
	})
	group.Go(func() error {
		stream, err := api.Status(streamCtx, &control.StatusRequest{Ref: req.Ref})
		if err != nil {
			return errors.Wrap(err, "failed to get status")
		}
		for {
			msg, err := stream.Recv()
			if err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) || streamCtx.Err() != nil {
					return nil
				}

				return errors.Wrap(err, "failed to receive status")
			}
			select {
			case activity <- struct{}{}:
			default:
			}
			// Caller cancellation still allows final progress to drain.
			select {
			case ch <- client.NewSolveStatus(msg):
			case <-displayDone:
				return nil
			}
		}
	})
	if err := group.Wait(); err != nil {
		return nil, err
	}

	// Client.Solve validates export descriptors even without local stores.
	if manifest := resp.ExporterResponse["cache.manifest"]; manifest != "" {
		if err := json.Unmarshal([]byte(manifest), new(ocispecs.Descriptor)); err != nil {
			return nil, err
		}
	}
	if encoded := resp.ExporterResponse["containerimage.descriptor"]; encoded != "" {
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, new(ocispecs.Descriptor)); err != nil {
			return nil, err
		}
	}

	return &client.SolveResponse{ExporterResponse: resp.ExporterResponse}, nil
}

// BuildKit allows five seconds of inactivity after the Solve RPC finishes.
func stopIdleDepotStreams(ctx context.Context, stop context.CancelFunc, activity <-chan struct{}) {
	const timeout = 5 * time.Second
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-activity:
			timer.Reset(timeout)
		case <-timer.C:
			stop()
			return
		}
	}
}
