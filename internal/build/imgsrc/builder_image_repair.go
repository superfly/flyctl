package imgsrc

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/docker/docker/api/types/system"
	dockerclient "github.com/docker/docker/client"
	"github.com/docker/docker/errdefs"
	"github.com/docker/docker/pkg/jsonmessage"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/moby/buildkit/frontend/dockerfile/parser"
	"github.com/moby/buildkit/util/grpcerrors"
	"github.com/superfly/flyctl/internal/config"
)

type builderImageKeychain struct {
	registry string
	token    func() string
}

func (k builderImageKeychain) Resolve(resource authn.Resource) (authn.Authenticator, error) {
	if resource.RegistryStr() == k.registry {
		return authn.FromConfig(authn.AuthConfig{Username: "x", Password: k.token()}), nil
	}
	if resource.RegistryStr() == "index.docker.io" {
		user, password := os.Getenv("DOCKER_HUB_USERNAME"), os.Getenv("DOCKER_HUB_PASSWORD")
		if user != "" && password != "" {
			return authn.FromConfig(authn.AuthConfig{Username: user, Password: password}), nil
		}
	}

	return authn.DefaultKeychain.Resolve(resource)
}

func isUnlazyApplier(err error) bool {
	if err == nil || IsBuildFailure(err) {
		return false
	}
	status, ok := grpcerrors.AsGRPCStatus(err)
	if !ok {
		return false
	}

	switch status.Message() {
	case "unlazy requires an applier", "failed to compute cache key: unlazy requires an applier":
		return true
	default:
		return false
	}
}

func builderImageNeedsReload(err error) bool {
	return errdefs.IsNotFound(err) || strings.Contains(err.Error(), "layer does not exist")
}

func imageRefFromVertex(vertexName string) (string, bool) {
	var ref string
	switch {
	case strings.HasPrefix(vertexName, "docker-image://"):
		ref = strings.TrimPrefix(vertexName, "docker-image://")
	case strings.HasPrefix(vertexName, "["):
		_, instruction, ok := strings.Cut(vertexName, "] ")
		if !ok || !strings.HasPrefix(instruction, "FROM ") {
			return "", false
		}
		ref = strings.TrimPrefix(instruction, "FROM ")
	case strings.HasPrefix(vertexName, "FROM "):
		ref = strings.TrimPrefix(vertexName, "FROM ")
	default:
		return "", false
	}
	fields := strings.Fields(ref)
	if len(fields) == 0 || fields[0] == "scratch" {
		return "", false
	}

	return fields[0], true
}

// repairBuilderImages reloads only the syntax image and source images whose
// Docker image-store metadata points to a missing layer.
func repairBuilderImages(ctx context.Context, docker *dockerclient.Client, dockerfilePath string, serverInfo system.Info, sourceRefs []string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	dockerfile, err := os.ReadFile(dockerfilePath)
	if err != nil {
		return err
	}
	syntax, _, _, hasSyntax := parser.DetectSyntax(dockerfile)
	if hasSyntax {
		sourceRefs = append([]string{syntax}, sourceRefs...)
	}
	seen := make(map[string]bool)
	repaired := 0
	for _, sourceRef := range sourceRefs {
		if seen[sourceRef] {
			continue
		}
		seen[sourceRef] = true
		if sourceRef != syntax || !hasSyntax {
			_, inspectErr := docker.ImageInspect(ctx, sourceRef)
			if inspectErr == nil || !builderImageNeedsReload(inspectErr) {
				continue
			}
		}
		if err := loadBuilderImage(ctx, docker, sourceRef, serverInfo); err != nil {
			return err
		}
		repaired++
	}
	if repaired == 0 {
		return fmt.Errorf("no damaged source image found in the builder's Docker image store")
	}

	return nil
}

func loadBuilderImage(ctx context.Context, docker *dockerclient.Client, sourceRef string, serverInfo system.Info) error {
	ref, err := name.ParseReference(sourceRef)
	if err != nil {
		return err
	}
	arch := serverInfo.Architecture
	switch arch {
	case "aarch64":
		arch = "arm64"
	case "x86_64":
		arch = "amd64"
	}
	img, err := remote.Image(ref,
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(builderImageKeychain{
			registry: config.FromContext(ctx).RegistryHost,
			token:    config.Tokens(ctx).Docker,
		}),
		remote.WithPlatform(v1.Platform{OS: serverInfo.OSType, Architecture: arch}),
	)
	if err != nil {
		return err
	}

	r, w := io.Pipe()
	written := make(chan error, 1)
	go func() {
		err := tarball.Write(ref, img, w)
		w.CloseWithError(err)
		written <- err
	}()
	response, err := docker.ImageLoad(ctx, r)
	if err != nil {
		r.CloseWithError(err)
		<-written
		return err
	}
	defer response.Body.Close()
	err = jsonmessage.DisplayJSONMessagesStream(response.Body, io.Discard, 0, false, nil)
	r.Close()
	if err != nil {
		r.CloseWithError(err)
		<-written
		return err
	}
	if err := <-written; err != nil {
		return err
	}

	return nil
}
