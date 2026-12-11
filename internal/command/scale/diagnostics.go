package scale

import (
	"context"
	"errors"

	"github.com/superfly/flyctl/internal/tracing"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type scaleFailureReason int

const (
	scaleInputInvalid scaleFailureReason = iota
	scaleUnknownGroup
	scaleRegionEmpty
	scaleGuestInvalid
	scaleEnvironmentInvalid
	scaleSecretsUnavailable
	scaleMachineConfigInvalid
	scaleRelativeOverflow
	scaleRegionLimit
	scaleVolumeMissing
	scaleVolumesLookup
	scaleVolumeCreate
	scaleMachineCreate
	scaleMachineDestroy
	scaleLease
	scaleConfirmation
	scaleConfirmationRequired
)

// Only counts from the failed check are retained, never group/region names,
// environment values, configuration bodies or error messages.
type scaleFailureCounts struct {
	current, target, limit, relative            *int
	requestedGroups, validGroups, unknownGroups *int
}

type scaleFailure struct {
	err    error
	reason scaleFailureReason
	code   tracing.WorkflowErrorCode
	counts scaleFailureCounts
}

func (e *scaleFailure) Error() string                                { return e.err.Error() }
func (e *scaleFailure) Unwrap() error                                { return e.err }
func (e *scaleFailure) WorkflowErrorCode() tracing.WorkflowErrorCode { return e.code }

func withScaleFailure(err error, reason scaleFailureReason, counts scaleFailureCounts) error {
	if err == nil || scaleFailureDetails(err) != nil {
		return err
	}
	code := tracing.WorkflowErrorCodeFor(err)
	if code == tracing.WorkflowErrorCanceled || code == tracing.WorkflowErrorDeadlineExceeded {
		return err
	}
	if code == tracing.WorkflowErrorUnknown {
		switch reason {
		case scaleInputInvalid, scaleUnknownGroup, scaleRegionEmpty, scaleEnvironmentInvalid, scaleRelativeOverflow, scaleRegionLimit:
			code = tracing.WorkflowErrorScaleInputInvalid
		case scaleGuestInvalid, scaleSecretsUnavailable, scaleMachineConfigInvalid:
			code = tracing.WorkflowErrorScaleConfiguration
		case scaleVolumeMissing:
			code = tracing.WorkflowErrorMachineVolumeMissing
		case scaleLease:
			code = tracing.WorkflowErrorMachineLease
		case scaleConfirmation:
			code = tracing.WorkflowErrorPrompt
		case scaleConfirmationRequired:
			code = tracing.WorkflowErrorPromptNonInteractive
		default:
			code = tracing.WorkflowErrorScaleApply
		}
	}

	return &scaleFailure{err: err, reason: reason, code: code, counts: counts}
}

func scaleFailureDetails(err error) *scaleFailure {
	var detail *scaleFailure
	for err != nil {
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			children := joined.Unwrap()
			if len(children) != 1 {
				return nil
			}
			err = children[0]

			continue
		}
		if value, ok := err.(*scaleFailure); ok && detail == nil {
			detail = value
		}
		err = errors.Unwrap(err)
	}

	return detail
}

func recordScaleFailure(ctx context.Context, err error) {
	detail := scaleFailureDetails(err)
	if detail == nil {
		return
	}
	names := [...]string{"invalid_count_input", "unknown_process_group", "empty_region", "guest_configuration", "environment_syntax", "secrets_state_unavailable", "machine_configuration", "relative_count_overflow", "max_per_region_exceeded", "volume_input_missing", "volume_lookup_failed", "volume_create_failed", "machine_create_failed", "machine_destroy_failed", "lease_failed", "confirmation_failed", "confirmation_required"}
	if detail.reason < 0 || int(detail.reason) >= len(names) {
		return
	}
	phase := "planning"
	if detail.reason >= scaleVolumesLookup && detail.reason <= scaleLease {
		phase = "api"
	}
	attrs := []attribute.KeyValue{attribute.String("scale.failure.reason", names[detail.reason]), attribute.String("scale.failure.phase", phase)}
	for _, value := range []struct {
		key string
		n   *int
	}{
		{"scale.current_count", detail.counts.current}, {"scale.target_count", detail.counts.target},
		{"scale.max_per_region", detail.counts.limit}, {"scale.relative_count", detail.counts.relative},
		{"scale.requested_group_count", detail.counts.requestedGroups}, {"scale.valid_group_count", detail.counts.validGroups},
		{"scale.unknown_group_count", detail.counts.unknownGroups},
	} {
		if value.n != nil {
			attrs = append(attrs, attribute.Int(value.key, *value.n))
		}
	}
	trace.SpanFromContext(ctx).SetAttributes(attrs...)
}

// A disabled workflow phase reuses its parent context. Leave parent attribution
// to the terminal error, so concurrent actions cannot overwrite it with one cause.
func recordScalePhaseFailure(ctx context.Context, parent trace.SpanID, err error) {
	if trace.SpanFromContext(ctx).SpanContext().SpanID() != parent {
		recordScaleFailure(ctx, err)
	}
}
