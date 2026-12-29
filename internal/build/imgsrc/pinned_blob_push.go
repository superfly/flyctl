package imgsrc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
	dockerclient "github.com/moby/moby/client"
	"github.com/oklog/ulid/v2"
	"github.com/opencontainers/go-digest"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/iostreams"
)

// Push layers from the build's immutable source using the original daemon.
// Publish the caller's label only from the exact manifest in the registry.
func pushBuiltManifest(ctx context.Context, docker *dockerclient.Client, streams *iostreams.IOStreams, tag, imageID string) (digest.Digest, error) {
	localID, err := digest.Parse(imageID)
	if err != nil || localID.Algorithm() != digest.SHA256 {
		return "", errors.New("build did not return a sha256 digest")
	}
	ref, err := name.NewTag(tag, name.StrictValidation)
	if err != nil {
		return "", err
	}
	token := config.Tokens(ctx).Docker()
	creds := registryAuth(token)
	if ref.RegistryStr() != creds.ServerAddress {
		return "", errors.New("registry differs from configured Fly registry")
	}
	inspect, err := docker.ImageInspect(ctx, imageID)
	if err != nil {
		return "", err
	}
	if inspect.Descriptor == nil || !types.MediaType(inspect.Descriptor.MediaType).IsImage() ||
		inspect.Descriptor.Digest.Validate() != nil || inspect.Descriptor.Digest.Algorithm() != digest.SHA256 {
		return "", errors.New("daemon did not confirm a single-image manifest for the built image")
	}
	expected := inspect.Descriptor.Digest
	if inspect.ID != imageID && expected != localID {
		return "", errors.New("daemon returned a different image for the build digest")
	}
	staging := ref.Context().Tag("deployment-" + ulid.Make().String())
	if staging == ref {
		return "", errors.New("recovery tag matches requested tag")
	}
	if _, err := docker.ImageTag(ctx, dockerclient.ImageTagOptions{Source: imageID, Target: staging.Name()}); err != nil {
		return "", err
	}
	// Keep the daemon tag: Docker cannot atomically untag only if another tag remains.
	if _, err := pushToFlyWithDigest(ctx, docker, streams, staging.Name()); err != nil {
		return "", err
	}
	opts := []remote.Option{remote.WithContext(ctx), remote.WithAuth(&authn.Basic{Username: creds.Username, Password: creds.Password}), remote.WithRetryStatusCodes(), remote.WithRetryPredicate(func(error) bool { return false })}
	manifest, err := remote.Get(ref.Context().Digest(expected.String()), opts...)
	if err != nil {
		return "", err
	}
	if digest.FromBytes(manifest.Manifest) != expected {
		return "", errors.New("registry manifest differs from build digest")
	}
	// Docker can return the config digest instead of the manifest digest.
	if localID != expected {
		image, err := v1.ParseManifest(bytes.NewReader(manifest.Manifest))
		if err != nil || image.Config.Digest.String() != imageID {
			return "", errors.New("registry manifest does not reference the built image config")
		}
	}
	if err := promoteManifest(ctx, streams.ErrOut, ref, staging, manifest, opts...); err != nil {
		return "", err
	}

	return expected, nil
}

func promoteManifest(ctx context.Context, warnings io.Writer, ref, staging name.Tag, manifest remote.Taggable, opts ...remote.Option) error {
	if err := remote.Tag(ref, manifest, opts...); err != nil {
		return err
	}
	// The custom tag now references the manifest. Delete only our temporary
	// tag, never the digest shared by the release and other tags.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := remote.Delete(staging, append(opts, remote.WithContext(cleanup))...); err != nil {
		// Bubblegum may return 404 when the token lacks delete access.
		fmt.Fprintf(warnings, "Could not confirm removal of registry recovery tag %s: %v\n", staging, err)
	}

	return nil
}
