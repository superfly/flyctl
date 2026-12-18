package deploy

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// blueGreenHealthDiagnostics snapshots completed polls and in-flight work at the
// outer wait's return. Machine identities and check contents are never emitted.
type blueGreenHealthDiagnostics struct {
	mu                                                      sync.Mutex
	statuses                                                map[string]*fly.HealthCheckStatus
	skipped, successes, failures, transientRetries          int
	inFlight, gracePending                                  int
	httpErrors, transportErrors, contextErrors, otherErrors int
	lastHTTPStatus                                          int
}

func (d *blueGreenHealthDiagnostics) graceStarted(grace time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if grace > 0 {
		d.gracePending++
	}
}

func (d *blueGreenHealthDiagnostics) graceFinished(grace time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if grace > 0 {
		d.gracePending--
	}
}

func (d *blueGreenHealthDiagnostics) pollStarted() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.inFlight++
}

func (d *blueGreenHealthDiagnostics) pollFinished(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.inFlight--
	if err == nil {
		d.successes++
		return
	}
	d.failures++
	var apiErr *flaps.FlapsError
	var netErr net.Error
	switch {
	case errors.As(err, &apiErr):
		d.httpErrors++
		if apiErr.ResponseStatusCode >= 100 && apiErr.ResponseStatusCode < 600 {
			d.lastHTTPStatus = apiErr.ResponseStatusCode
		}
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		d.contextErrors++
	case errors.As(err, &netErr), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		d.transportErrors++
	default:
		d.otherErrors++
	}
}

func (d *blueGreenHealthDiagnostics) retried() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.transientRetries++
}

func (d *blueGreenHealthDiagnostics) observeChecks(id string, status *fly.HealthCheckStatus) {
	d.mu.Lock()
	defer d.mu.Unlock()
	copy := *status
	d.statuses[id] = &copy
}

func (d *blueGreenHealthDiagnostics) record(parent context.Context, span trace.Span, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	outcome := "api_error"
	switch {
	case err == nil:
		outcome = "passed"
	case errors.Is(err, ErrAborted):
		outcome = "aborted"
	case errors.Is(err, context.Canceled) && errors.Is(parent.Err(), context.Canceled):
		outcome = "parent_canceled"
	case errors.Is(err, context.DeadlineExceeded) && errors.Is(parent.Err(), context.DeadlineExceeded):
		outcome = "parent_deadline"
	case errors.Is(err, ErrWaitTimeout):
		outcome = "wait_deadline"
	case errors.Is(err, context.DeadlineExceeded):
		outcome = "poll_deadline"
	case errors.Is(err, context.Canceled):
		outcome = "poll_canceled"
	}
	unobserved, empty, passing, nonpassing, checks, checksPassing := 0, 0, 0, 0, 0, 0
	for _, status := range d.statuses {
		switch {
		case status == nil:
			unobserved++
		case status.Total == 0:
			empty++
		case status.Total == status.Passing:
			passing++
		default:
			nonpassing++
		}
		if status != nil {
			checks += status.Total
			checksPassing += status.Passing
		}
	}
	span.SetAttributes(
		attribute.String("health.wait.outcome", outcome),
		attribute.Int("health.machines.configured", len(d.statuses)),
		attribute.Int("health.machines.skipped", d.skipped),
		attribute.Int("health.results.machines_unobserved", unobserved),
		attribute.Int("health.results.machines_empty", empty),
		attribute.Int("health.results.machines_passing", passing),
		attribute.Int("health.results.machines_nonpassing", nonpassing),
		attribute.Int("health.results.last_total", checks),
		attribute.Int("health.results.last_passing", checksPassing),
		attribute.Int("health.results.last_nonpassing", checks-checksPassing),
		attribute.Int("health.poll.success_count", d.successes),
		attribute.Int("health.poll.error_count", d.failures),
		attribute.Int("health.poll.transient_retry_count", d.transientRetries),
		attribute.Int("health.poll.in_flight", d.inFlight),
		attribute.Int("health.poll.grace_pending", d.gracePending),
		attribute.Int("health.poll.http_error_count", d.httpErrors),
		attribute.Int("health.poll.transport_error_count", d.transportErrors),
		attribute.Int("health.poll.context_error_count", d.contextErrors),
		attribute.Int("health.poll.other_error_count", d.otherErrors),
		attribute.Int("health.poll.last_http_error_status", d.lastHTTPStatus),
	)
}
