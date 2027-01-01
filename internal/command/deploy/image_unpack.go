package deploy

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/opencontainers/go-digest"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/machine"
)

func (md *machineDeployment) verifyDeployUpdate(ctx context.Context, previous, target *fly.Machine, waitErr error) error {
	_, err := machine.VerifyUpdateApplied(ctx, md.flapsClient, md.app.Name, previous, target, waitErr)
	var failed *machine.FailedCandidateError
	if !errors.As(err, &failed) || md.restartOnly || ctx.Err() != nil ||
		target.ID == "" || target.Version == "" || target.InstanceID != target.Version ||
		target.Config == nil || target.Config.Image == "" || digest.Digest(target.ImageRef.Digest).Validate() != nil {
		return err
	}

	// MachineRequest omits the launch failure. Read only the failed version
	// within the original wait budget, leaving ambiguous failures retryable.
	readCtx, cancel := context.WithTimeout(fly.WithoutHTTPRetries(ctx), 2*time.Second)
	defer cancel()
	var version struct {
		ID, Version, State string
		InstanceID         string `json:"instance_id"`
		Config             struct{ Image string }
		ImageRef           struct{ Digest string } `json:"image_ref"`
		Events             []struct {
			ID, Type, Status, Source string
			Request                  struct{ Transition, Error string }
		}
	}
	readErr := md.flapsClient.GetMachineVersion(readCtx, md.app.Name, target.ID, target.Version, &version)
	if ctx.Err() == context.Canceled {
		return ctx.Err()
	}
	if readErr != nil || readCtx.Err() != nil || version.ID != target.ID ||
		version.InstanceID != target.Version || (version.Version != "" && version.Version != target.Version) ||
		version.Config.Image != target.Config.Image || version.ImageRef.Digest != target.ImageRef.Digest ||
		version.State != "failed" || len(version.Events) == 0 {
		return err
	}

	// Events are newest first. A host can also run out of disk downloading
	// layers, so only accept the explicit uncompressed image size diagnostic.
	event := version.Events[0]
	if event.ID == "" || event.Type != "launch" || event.Status != "failed" ||
		event.Source != "flyd" || event.Request.Transition != "prepareImage" {
		return err
	}
	reason, ok := strings.CutPrefix(event.Request.Error, "image, "+target.Config.Image+", ")
	if !ok {
		return err
	}

	limit := "the host's uncompressed size limit"
	if match := uncompressedLimit.FindStringSubmatch(reason); match != nil {
		limit = "the " + match[1] + " uncompressed size limit"
	} else if reason != "possibly exceeds the host's maximum uncompressed image size" {
		return err
	}

	return &unrecoverableError{err: fmt.Errorf("%w. Could not unpack the image. It may exceed %s. Try reducing the image size", err, limit)}
}

var uncompressedLimit = regexp.MustCompile(`^possibly exceeds maximum of ([1-9][0-9]{0,3}(\.[0-9]{1,3})?([KMGTPE]i)?B) uncompressed$`)
