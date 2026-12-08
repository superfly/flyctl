package imgsrc

import (
	"errors"
	"testing"

	"github.com/docker/docker/errdefs"
	gatewaypb "github.com/moby/buildkit/frontend/gateway/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestIsUnlazyApplier(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"exact BuildKit status", status.Error(codes.Unknown, "unlazy requires an applier"), true},
		{"cache-key BuildKit status", status.Error(codes.Unknown, "failed to compute cache key: unlazy requires an applier"), true},
		{"quoted Dockerfile text", status.Error(codes.InvalidArgument, `invalid instruction "unlazy requires an applier"`), false},
		{"plain error", errors.New("unlazy requires an applier"), false},
		{"RUN exit", &gatewaypb.ExitError{ExitCode: 1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isUnlazyApplier(tc.err); got != tc.want {
				t.Fatalf("isUnlazyApplier(%v) = %t, want %t", tc.err, got, tc.want)
			}
		})
	}
}

func TestBuilderImageNeedsReload(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"missing image", errdefs.NotFound(errors.New("No such image")), true},
		{"missing layer", errors.New("layer does not exist"), true},
		{"other inspect failure", errors.New("Docker unavailable"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := builderImageNeedsReload(tc.err); got != tc.want {
				t.Fatalf("builderImageNeedsReload(%v) = %t, want %t", tc.err, got, tc.want)
			}
		})
	}
}

func TestImageRefFromVertex(t *testing.T) {
	for _, tc := range []struct {
		vertex string
		ref    string
	}{
		{"docker-image://docker.io/docker/dockerfile:1", "docker.io/docker/dockerfile:1"},
		{"[1/1] FROM docker.io/library/alpine:3.19", "docker.io/library/alpine:3.19"},
		{"[1/1] FROM scratch", ""},
		{`[1/1] RUN psql -c "SELECT 1 FROM users"`, ""},
		{"[2/2] RUN echo docker-image://example.com/foo", ""},
	} {
		got, ok := imageRefFromVertex(tc.vertex)
		if got != tc.ref || ok != (tc.ref != "") {
			t.Errorf("imageRefFromVertex(%q) = %q, %t; want %q", tc.vertex, got, ok, tc.ref)
		}
	}
}
