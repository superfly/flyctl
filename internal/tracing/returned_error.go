package tracing

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/superfly/fly-go/flaps"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type observedErrorsKey struct{}

// Keep a bounded, command-local history. Only span IDs leave the process.
// The same error may have been observed by several enclosing operations.
type observedErrors struct {
	mu        sync.Mutex
	entries   []observedError
	truncated bool
}
type observedError struct {
	err error
	id  trace.SpanID
}

func withErrorObservations(ctx context.Context, name string) context.Context {
	switch name {
	case "cmd.deploy", "cmd.deploy.rollback", "cmd.launch", "cmd.ssh.console", "cmd.machine.run", "cmd.machine.start", "cmd.machine.update", "cmd.secrets.set", "cmd.ips.allocate", "cmd.scale.count", "cmd.certs.add":
		if ctx.Value(observedErrorsKey{}) == nil {
			return context.WithValue(ctx, observedErrorsKey{}, &observedErrors{})
		}
	}

	return ctx
}

// Match identity only. Never guess from message equality, error type, the most
// recent failure or errors.Is (which can match unrelated HTTP responses).
func recordReturnedError(ctx context.Context, span trace.Span, err error) {
	history, _ := ctx.Value(observedErrorsKey{}).(*observedErrors)
	if history == nil || err == nil || !span.IsRecording() {
		return
	}
	state := "active"
	switch ctx.Err() {
	case context.Canceled:
		state = "canceled"
	case context.DeadlineExceeded:
		state = "deadline"
	}
	// Each call replaces the whole snapshot, including absent fields. A retry
	// may have already recorded a different error on this span.
	deadline, hasDeadline := ctx.Deadline()
	var linked string
	var truncated, multiple bool
	var status int
	defer func() {
		span.SetAttributes(
			attribute.String("failure.context_state", state),
			attribute.Bool("failure.deadline_elapsed", hasDeadline && !time.Now().Before(deadline)),
			attribute.Int("failure.flaps_status", status),
			attribute.String("failure.observed_span_ids", linked),
			attribute.Bool("failure.multiple_causes", multiple),
			attribute.Bool("failure.observations_truncated", truncated),
		)
	}()
	var chain []error
	var observed error
	for cause, depth := err, 0; cause != nil; depth++ {
		typ := reflect.TypeOf(cause)
		if depth == 32 || (typ.Kind() == reflect.Pointer && reflect.ValueOf(cause).IsNil()) {
			truncated = true
			status = 0

			return
		}
		var next error
		if joined, ok := cause.(interface{ Unwrap() []error }); ok {
			for _, child := range joined.Unwrap() {
				if child == nil {
					continue
				}
				if next != nil {
					multiple = true
					status = 0

					break
				}
				next = child
			}
		} else {
			next = errors.Unwrap(cause)
		}
		api, isAPI := cause.(*flaps.FlapsError)
		if isAPI && status == 0 && api.ResponseStatusCode >= 400 && api.ResponseStatusCode <= 599 {
			status = api.ResponseStatusCode
		}
		// A wrapped pointer has a stable identity. Avoid common leaf sentinels
		// (including context.Canceled and io.EOF), values and zero-size pointers.
		if typ.Kind() == reflect.Pointer && typ.Elem().Size() > 0 && (next != nil || isAPI) {
			chain = append(chain, cause)
			if depth == 0 {
				observed = cause
			}
		}
		// A wrapper around a join may itself be returned intact. Link that
		// observation without descending into any individual branch.
		if multiple {
			break
		}
		cause = next
	}
	if len(chain) > 0 {
		var ids []string
		ids, truncated = history.observe(span.SpanContext().SpanID(), observed, chain)
		linked = strings.Join(ids, ",")
	}
}

func (h *observedErrors) observe(id trace.SpanID, observed error, chain []error) ([]string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var ids []string
	for _, prior := range h.entries {
		if prior.id != id && slices.Contains(chain, prior.err) && !slices.Contains(ids, prior.id.String()) {
			ids = append(ids, prior.id.String())
		}
	}
	// Only the error this operation returned, not causes inside its wrapper,
	// is eligible for a subsequent match.
	if observed == nil || !id.IsValid() {
		return ids, h.truncated
	}
	const limit = 32
	if len(h.entries) == limit {
		h.entries = slices.Delete(h.entries, 0, 1)
		h.truncated = true
	}
	h.entries = append(h.entries, observedError{observed, id})

	return ids, h.truncated
}
