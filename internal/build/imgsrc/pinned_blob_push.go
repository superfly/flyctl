package imgsrc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/docker/docker/api/types/image"

	dockerclient "github.com/docker/docker/client"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/oklog/ulid/v2"
	"github.com/opencontainers/go-digest"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/iostreams"
)

// Push layers from the build's immutable source using the original daemon.
// Publish the caller's label only from the exact manifest in the registry.
func pushBuiltManifest(ctx context.Context, docker *dockerclient.Client, streams *iostreams.IOStreams, tag, imageID string) (digest.Digest, error) {
	expected, err := digest.Parse(imageID)
	if err != nil || expected.Algorithm() != digest.SHA256 {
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
	if inspect.Descriptor == nil || inspect.Descriptor.Digest != expected || !types.MediaType(inspect.Descriptor.MediaType).IsImage() {
		return "", errors.New("daemon did not confirm a single-image manifest for the build digest")
	}
	staging := ref.Context().Tag("deployment-" + ulid.Make().String())
	if staging == ref {
		return "", errors.New("recovery tag matches requested tag")
	}
	if err := docker.ImageTag(ctx, imageID, staging.Name()); err != nil {
		return "", err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		// Removing the daemon's last tag can also remove the built image.
		local, err := docker.ImageInspect(cleanup, staging.Name())
		if err == nil && len(local.RepoTags) > 1 && local.Descriptor != nil && local.Descriptor.Digest == expected {
			if _, err = docker.ImageRemove(cleanup, staging.Name(), image.RemoveOptions{}); err != nil {
				fmt.Fprintf(streams.ErrOut, "Could not remove local recovery tag %s: %v\n", staging, err)
			}
		}
	}()
	if _, err := pushToFlyWithDigest(ctx, docker, streams, staging.Name()); err != nil {
		return "", err
	}
	opts := []remote.Option{remote.WithContext(ctx), remote.WithAuth(&authn.Basic{Username: creds.Username, Password: creds.Password}), remote.WithRetryStatusCodes(), remote.WithRetryPredicate(func(error) bool { return false })}
	manifest, err := remote.Get(ref.Context().Digest(imageID), opts...)
	if err != nil {
		return "", err
	}
	if digest.FromBytes(manifest.Manifest) != expected {
		return "", errors.New("registry manifest differs from build digest")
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
