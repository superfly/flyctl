package machine

import (
	"context"
	"errors"
	"io"
	"net"
	"syscall"

	"github.com/superfly/fly-go/flaps"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// healthPollDiagnostics retains only counts and bounded classifications, never
// check names, outputs, request data, or API/transport error text.
type healthPollDiagnostics struct {
	interrupted, starting, targetChanged                  bool
	pending                                               int
	waitContextStopped                                    bool
	successes, errors, transientErrors, consecutiveErrors int
	lastErrorKind                                         string
	lastHTTPErrorStatus                                   int
	observed                                              bool
	total, passing                                        int
}

func (d *healthPollDiagnostics) observeRead(err error) {
	if err == nil {
		d.successes++
		d.consecutiveErrors = 0
		return
	}
	d.errors++
	d.consecutiveErrors++
	d.lastHTTPErrorStatus = 0
	var apiErr *flaps.FlapsError
	var netErr net.Error
	switch {
	case errors.As(err, &apiErr):
		d.lastErrorKind = "http"
		if apiErr.ResponseStatusCode >= 100 && apiErr.ResponseStatusCode < 600 {
			d.lastHTTPErrorStatus = apiErr.ResponseStatusCode
		}
	case errors.Is(err, context.Canceled):
		d.lastErrorKind = "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		d.lastErrorKind = "deadline"
	case errors.Is(err, syscall.EADDRNOTAVAIL):
		d.lastErrorKind = "address_unavailable"
	case errors.As(err, &netErr), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		d.lastErrorKind = "transport"
	default:
		d.lastErrorKind = "other"
	}
}

func (d *healthPollDiagnostics) record(parent context.Context, span trace.Span, err error, configured int) {
	outcome := "api_error"
	switch {
	case configured == 0:
		outcome = "not_required"
	case err == nil:
		outcome = "passed"
	case d.targetChanged:
		outcome = "target_changed"
	case d.waitContextStopped && errors.Is(parent.Err(), context.Canceled):
		outcome = "parent_canceled"
	case d.waitContextStopped && errors.Is(parent.Err(), context.DeadlineExceeded):
		outcome = "parent_deadline"
	case d.waitContextStopped && errors.Is(err, context.Canceled):
		outcome = "wait_canceled"
	case d.waitContextStopped && errors.Is(err, context.DeadlineExceeded):
		outcome = "wait_deadline"
	}
	result := "not_observed"
	if d.observed {
		switch d.total {
		case 0:
			result = "empty"
		case d.passing:
			result = "passing"
		default:
			result = "nonpassing"
		}
	}
	lastError := d.lastErrorKind
	if lastError == "" {
		lastError = "none"
	}
	span.SetAttributes(
		attribute.String("health.wait.outcome", outcome),
		attribute.Bool("health.poll.interrupted", d.interrupted),
		attribute.Int("health.poll.success_count", d.successes),
		attribute.Int("health.poll.error_count", d.errors),
		attribute.Int("health.poll.consecutive_errors", d.consecutiveErrors),
		attribute.Int("health.poll.transient_error_count", d.transientErrors),
		attribute.String("health.poll.last_error_kind", lastError),
		attribute.Int("health.poll.last_http_error_status", d.lastHTTPErrorStatus),
		attribute.Bool("health.results.observed", d.observed),
		attribute.Bool("health.results.starting", d.starting),
		attribute.Int("health.results.pending", d.pending),
		attribute.String("health.results.last_state", result),
		attribute.Int("health.results.last_total", d.total),
		attribute.Int("health.results.last_passing", d.passing),
		attribute.Int("health.results.last_nonpassing", d.total-d.passing),
	)
}
