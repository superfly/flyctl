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
	"go.opentelemetry.io/otel/trace"
)

// Only a matching launch event establishes the cause of the failed update.
type imageUnpackError struct {
	failure *machine.FailedCandidateError
	limit   string
}

func (e *imageUnpackError) Error() string {
	return fmt.Sprintf("%v. Could not unpack the image. It may exceed %s. Try reducing the image size", e.failure, e.limit)
}

func (e *imageUnpackError) Unwrap() error { return e.failure }

func (md *machineDeployment) verifyDeployUpdate(ctx, deployCtx context.Context, previous, target *fly.Machine, waitErr error) error {
	_, err := machine.VerifyUpdateApplied(ctx, md.flapsClient, md.app.Name, previous, target, waitErr)
	// net/http may return the errgroup's cancellation cause, including a
	// different Machine's FailedCandidateError.
	if ctx.Err() != nil && errors.Is(err, context.Cause(ctx)) {
		return ctx.Err()
	}
	var failed *machine.FailedCandidateError
	if !errors.As(err, &failed) || md.restartOnly || deployCtx.Err() != nil ||
		target.ID == "" || target.Version == "" || target.InstanceID != target.Version ||
		target.Config == nil || target.Config.Image == "" || digest.Digest(target.ImageRef.Digest).Validate() != nil {
		return err
	}

	// MachineRequest omits the launch failure. A sibling can cancel the worker
	// while we read the pinned version. Keep the readiness deadline and span,
	// but let only the deploy cancel this read.
	deadline := time.Now().Add(2 * time.Second)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	parent := trace.ContextWithSpan(deployCtx, trace.SpanFromContext(ctx))
	readCtx, cancel := context.WithDeadline(fly.WithoutHTTPRetries(parent), deadline)
	defer cancel()
	if readCtx.Err() != nil {
		return err
	}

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
	if errors.Is(deployCtx.Err(), context.Canceled) {
		return deployCtx.Err()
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

	return &unrecoverableError{err: &imageUnpackError{failure: failed, limit: limit}}
}

var uncompressedLimit = regexp.MustCompile(`^possibly exceeds maximum of ([1-9][0-9]{0,3}(\.[0-9]{1,3})?([KMGTPE]i)?B) uncompressed$`)
