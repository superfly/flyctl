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
	attrs := []attribute.KeyValue{attribute.String("failure.context_state", state)}
	if deadline, ok := ctx.Deadline(); ok {
		attrs = append(attrs, attribute.Bool("failure.deadline_elapsed", !time.Now().Before(deadline)))
	}
	var chain []error
	var status int
	var observed error
	for cause, depth := err, 0; cause != nil; depth++ {
		if depth == 32 {
			span.SetAttributes(append(attrs, attribute.Bool("failure.observations_truncated", true))...)
			return
		}
		if _, joined := cause.(interface{ Unwrap() []error }); joined {
			span.SetAttributes(append(attrs, attribute.Bool("failure.multiple_causes", true))...)
			return
		}
		if api, ok := cause.(*flaps.FlapsError); ok && api != nil && status == 0 {
			status = api.ResponseStatusCode
		}
		// A wrapped pointer has a stable identity. Avoid common leaf sentinels
		// (including context.Canceled and io.EOF), values and zero-size pointers.
		next := errors.Unwrap(cause)
		typ := reflect.TypeOf(cause)
		if typ.Kind() == reflect.Pointer && typ.Elem().Size() > 0 && next != nil {
			chain = append(chain, cause)
			if depth == 0 {
				observed = cause
			}
		}
		cause = next
	}
	if status >= 400 && status <= 599 {
		attrs = append(attrs, attribute.Int("failure.flaps_status", status))
	}
	if len(chain) > 0 {
		ids, truncated := history.observe(span.SpanContext().SpanID(), observed, chain)
		if len(ids) > 0 {
			attrs = append(attrs, attribute.String("failure.observed_span_ids", strings.Join(ids, ",")))
		}
		if truncated {
			attrs = append(attrs, attribute.Bool("failure.observations_truncated", true))
		}
	}
	span.SetAttributes(attrs...)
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
