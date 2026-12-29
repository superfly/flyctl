package imgsrc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	gatewaypb "github.com/moby/buildkit/frontend/gateway/pb"
	"github.com/moby/buildkit/solver/errdefs"
	"github.com/moby/buildkit/util/grpcerrors"
	pkgerrors "github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/superfly/flyctl/internal/flyerr"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fromBuilder sends err through gRPC the way a builder's BuildKit sends a
// failed solve to flyctl, then wraps it the way flyctl does on its way up to
// fly deploy.
func fromBuilder(err error) error {
	received := grpcerrors.FromGRPC(grpcerrors.ToGRPC(context.Background(), err))
	return fmt.Errorf("failed to fetch an image or build from source: %w", pkgerrors.Wrap(received, "error building"))
}

func TestIsBuildFailure(t *testing.T) {
	runFailed := pkgerrors.Wrapf(&gatewaypb.ExitError{ExitCode: 1}, "process %q did not complete successfully", "/bin/sh -c npm run build")

	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"RUN step exits non-zero", fromBuilder(runFailed), true},
		{"RUN step inside a solve error", fromBuilder(errdefs.WithSolveError(runFailed, nil, nil, nil)), true},
		// BuildKit wraps every solve failure as a SolveError, including losing
		// the session to flyctl, which another connection might fix.
		{"session lost during solve", fromBuilder(errdefs.WithSolveError(errors.New("error from sender: context canceled"), nil, nil, nil)), false},
		{"process never started", fromBuilder(&gatewaypb.ExitError{ExitCode: gatewaypb.UnknownExitStatus, Err: errors.New("failed to start")}), false},
		{"connection dropped", fromBuilder(status.Error(codes.Unavailable, "error reading from server: EOF")), false},
		{"builder unreachable", errors.New("failed building options: tunnel unavailable"), false},
		{"nil", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsBuildFailure(tc.err))
		})
	}

	assert.ErrorContains(t, fromBuilder(runFailed), `process "/bin/sh -c npm run build" did not complete successfully: exit code: 1`)
}

func TestIsBuilderHTTPSUnsupported(t *testing.T) {
	// gRPC reports the dialer's error inside its own connection error.
	refused := status.Error(codes.Unavailable, `connection error: desc = "transport: Error while dialing: unable to upgrade to h2c, received 500"`)

	assert.True(t, IsBuilderHTTPSUnsupported(fmt.Errorf("error building: %w", refused)))
	assert.False(t, IsBuilderHTTPSUnsupported(errors.New("error reading from server: EOF")))
	assert.False(t, IsBuilderHTTPSUnsupported(nil))
}

func TestWithBuilderCacheRecoveryAdvice(t *testing.T) {
	const (
		recreate = "The remote builder cache is damaged. Recreating the shared builder discards its cache and can interrupt other builds. Wait for other builds to finish, then add --recreate-builder to the same fly deploy command."
		retry    = "The remote builder lost a cached image layer this build needs. This is a builder problem, not a problem with your Dockerfile. Run the same fly deploy command again. If it fails the same way, wait for other builds to finish, then add --recreate-builder, which replaces the shared builder and discards its cache."

		// What a builder sent back when its cache prune removed a layer as the build started.
		layerMissing = "failed to prepare sha256:f646bd66e2407082bbefb3fc86d3465e1af662c29e614a64866825f69795b632 as 33u9q9n8jekahslmmre1e4zrp: open /data/docker/overlay2/gantpw463ymb31s5d19s1iydh/.tmp-committed934014194: no such file or directory"
	)

	for _, tc := range []struct {
		name        string
		err         error
		recreatable bool
		want        string
	}{
		{"bare BuildKit status", fromBuilder(errors.New("unlazy requires an applier")), true, recreate},
		{"cache-key BuildKit status", fromBuilder(errors.New("failed to compute cache key: unlazy requires an applier")), true, recreate},
		{"local builder", status.Error(codes.Unknown, "unlazy requires an applier"), false, ""},
		{"quoted Dockerfile text", status.Error(codes.InvalidArgument, `invalid instruction "unlazy requires an applier"`), true, ""},
		{"plain error", errors.New("unlazy requires an applier"), true, ""},
		{"RUN step exits non-zero", &gatewaypb.ExitError{ExitCode: 1}, true, ""},

		{"cached layer directory missing", fromBuilder(errors.New(layerMissing)), true, retry},
		{"cached layer directory missing inside a solve error", fromBuilder(errdefs.WithSolveError(errors.New(layerMissing), nil, nil, nil)), true, retry},
		{"cached layer directory missing on a local builder", fromBuilder(errors.New(layerMissing)), false, ""},
		{"COPY source missing", fromBuilder(errors.New(`failed to compute cache key: failed to calculate checksum of ref 33u9q9n8jekahslmmre1e4zrp::gantpw463ymb31s5d19s1iydh: "/app/missing": not found`)), true, ""},
		{"RUN step prints the layer error", fromBuilder(&gatewaypb.ExitError{ExitCode: 1, Err: errors.New(layerMissing)}), true, ""},
		{"layer error quoted in other text", fromBuilder(fmt.Errorf("invalid instruction %q", layerMissing)), true, ""},
		{"another file missing in the layer directory", fromBuilder(errors.New(strings.Replace(layerMissing, ".tmp-committed934014194", "link", 1))), true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := withBuilderCacheRecoveryAdvice(tc.err, tc.recreatable)
			assert.Equal(t, tc.want, flyerr.GetErrorSuggestion(got))
			assert.Equal(t, tc.err.Error(), got.Error())
			assert.ErrorIs(t, got, tc.err)
		})
	}
}
