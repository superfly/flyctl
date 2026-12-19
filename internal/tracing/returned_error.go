package tracing

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/superfly/fly-go/flaps"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type observedErrorsKey struct{}

// Keep a bounded, command-local history. Never export the errors.
// The same error may have been observed by several enclosing operations.
type observedErrors struct {
	mu        sync.Mutex
	entries   []observedError
	seq       int64
	truncated bool
}
type observedError struct {
	err error
	id  trace.SpanID
	seq int64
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
	var chain []error
	var observed error
	kind := "unknown"
	var truncated, multiple bool
	var status int
	defer func() {
		if truncated || multiple {
			kind = "unknown"
		}
		if truncated {
			chain, observed = nil, nil
		}
		id := span.SpanContext().SpanID()
		// Workers can share a span. Publish its snapshot in the same order
		// as the history so an older writer cannot overwrite a newer one.
		history.mu.Lock()
		defer history.mu.Unlock()
		seq, ids, refs, incomplete := history.observeLocked(id, observed, chain)
		span.SetAttributes(
			attribute.String("failure.context_state", state),
			attribute.Bool("failure.deadline_elapsed", hasDeadline && !time.Now().Before(deadline)),
			attribute.Int("failure.flaps_status", status),
			attribute.String("failure.observed_span_ids", strings.Join(ids, ",")),
			attribute.Int64("failure.observation_seq", seq),
			attribute.String("failure.observed_seqs", strings.Join(refs, ",")),
			attribute.String("failure.returned_kind", kind),
			attribute.Bool("failure.multiple_causes", multiple),
			attribute.Bool("failure.observations_truncated", truncated || len(chain) > 0 && incomplete),
		)
	}()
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
		if kind == "unknown" {
			kind = returnedKind(cause)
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
}

// A later call can replace a span's attributes, even with an untrackable
// error. Consumers must match both its ID and the corresponding sequence
// before using that snapshot. Sequences are local to this command.
func (h *observedErrors) observeLocked(id trace.SpanID, observed error, chain []error) (int64, []string, []string, bool) {
	h.seq++
	// An identical observation can reuse its slot. For a different error,
	// retain the old identity within the same bound. A zero sequence means
	// the exported snapshot was replaced and must never be linked.
	h.entries = slices.DeleteFunc(h.entries, func(old observedError) bool {
		return old.id == id && old.err == observed
	})
	var ids, refs []string
	var superseded bool
	for i, prior := range h.entries {
		if prior.id == id {
			h.entries[i].seq = 0
			continue
		}
		if !slices.Contains(chain, prior.err) {
			continue
		}
		if prior.seq == 0 {
			superseded = true
			continue
		}
		ids = append(ids, prior.id.String())
		refs = append(refs, strconv.FormatInt(prior.seq, 10))
	}

	if observed != nil && id.IsValid() {
		const limit = 32
		if len(h.entries) == limit {
			h.entries = slices.Delete(h.entries, 0, 1)
			h.truncated = true
		}
		h.entries = append(h.entries, observedError{observed, id, h.seq})
	}

	return h.seq, ids, refs, h.truncated || superseded
}
