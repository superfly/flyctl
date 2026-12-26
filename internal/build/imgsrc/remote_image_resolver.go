package imgsrc

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/distribution/reference"
	"github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/iostreams"
	"go.opentelemetry.io/otel/trace"
)

var ErrInvalidImageReference = errors.New("invalid image reference")

// ValidateRemoteImageReference checks registry syntax without rewriting the caller's reference.
func ValidateRemoteImageReference(ref string) error {
	if _, err := reference.ParseNormalizedNamed(ref); err != nil {
		return fmt.Errorf("%w %q: %w", ErrInvalidImageReference, ref, err)
	}

	return nil
}

type flyClient interface {
	ResolveImageForApp(ctx context.Context, appName, imageRef string) (*fly.Image, error)
}

type remoteImageResolver struct {
	flyApi flyClient
}

func (*remoteImageResolver) Name() string {
	return "Remote Image Reference"
}

func (s *remoteImageResolver) Run(ctx context.Context, _ *dockerClientFactory, streams *iostreams.IOStreams, opts RefOptions, build *build) (*DeploymentImage, string, error) {
	ctx, span := tracing.GetTracer().Start(ctx, "remote_image_resolver", trace.WithAttributes(opts.ToSpanAttributes()...))
	defer span.End()

	build.BuildStart()
	if err := ValidateRemoteImageReference(opts.ImageRef); err != nil {
		build.BuildFinish()
		tracing.RecordError(ctx, span, err, "invalid image reference")

		return nil, "", err
	}

	fmt.Fprintf(streams.ErrOut, "Searching for image '%s' remotely...\n", opts.ImageRef)

	img, err := resolveImageWithRetry(ctx, s.flyApi, opts.AppName, opts.ImageRef, defaultImageWait, streams.ErrOut)
	build.BuildFinish()
	if err != nil {
		tracing.RecordError(ctx, span, err, "failed to resolve image")

		return nil, "", err
	}
	if img == nil {
		span.AddEvent("no image found and no error occurred")

		return nil, "no image found and no error occurred", nil
	}

	fmt.Fprintf(streams.ErrOut, "image found: %s\n", img.ID)

	size, err := strconv.ParseUint(img.CompressedSize, 10, 64)
	if err != nil {
		tracing.RecordError(ctx, span, err, "failed to parse size")

		return nil, "", err
	}

	_, requestedDigest, _ := strings.Cut(opts.ImageRef, "@")
	if requestedDigest != "" && img.Digest != "" && requestedDigest != img.Digest {
		fmt.Fprintf(streams.ErrOut, "Warning: requested digest %s does not match resolved image digest %s\n", requestedDigest, img.Digest)
	}
	di := &DeploymentImage{
		pinDigest: requestedDigest,
		ID:        img.ID,
		Tag:       img.Ref,
		Digest:    img.Digest,
		Size:      int64(size),
	}

	if img.Manifest != nil && img.Manifest.Annotations != nil {
		if id, ok := img.Manifest.Annotations["fly_builder_id"]; ok {
			di.BuilderID = id
			build.BuilderMeta.RemoteMachineId = id
		}
	}

	span.SetAttributes(di.ToSpanAttributes()...)

	return di, "", nil
}
