package tracing

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/superfly/fly-go/flaps"
	"go.opentelemetry.io/otel/sdk/trace"
	"golang.org/x/crypto/ssh"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Ensure a cancellation in the parent cannot mask the actual returned cause,
// and chains with no unique cause clear every previous diagnostic.
func TestReturnedKinds(t *testing.T) {
	ctx, cancel := context.WithCancel(withErrorObservations(t.Context(), "cmd.deploy"))
	cancel()
	tracer := trace.NewTracerProvider().Tracer("test")
	_, span := tracer.Start(ctx, "deploy")
	defer span.End()
	api := &flaps.FlapsError{ResponseStatusCode: 422, ResponseBody: []byte(`{"status":"insufficient_capacity","error":"private"}`)}
	var nilAPI *flaps.FlapsError
	var deep error = api
	for range 32 {
		deep = fmt.Errorf("private: %w", deep)
	}
	for _, tc := range []struct {
		err  error
		kind string
		http string
	}{
		{fmt.Errorf("private: %w", api), "flaps_insufficient_capacity", "422"},
		{&flaps.FlapsError{ResponseStatusCode: 422, ResponseBody: []byte(`{"status":"private"}`)}, "flaps_response", "422"},
		{&flaps.FlapsError{ResponseStatusCode: 200, OriginalError: io.EOF}, "eof", "0"},
		{&flaps.FlapsError{ResponseStatusCode: 503, OriginalError: context.Canceled}, "flaps_response", "503"},
		{errors.Join(api, io.EOF), "unknown", "0"},
		{deep, "unknown", "0"},
		{nilAPI, "unknown", "0"},
		{fmt.Errorf("private: %w", status.Error(codes.Unavailable, "private")), "grpc_Unavailable", "0"},
		{status.Error(codes.Code(9000), "private"), "unknown", "0"},
		{&net.OpError{Op: "read", Err: syscall.EHOSTUNREACH}, "host_unreachable", "0"},
		{&net.DNSError{Name: "private", IsNotFound: true}, "dns_not_found", "0"},
		{&ssh.ExitMissingError{}, "ssh_exit_missing", "0"},
		{errors.New("private: context canceled"), "unknown", "0"},
		{context.DeadlineExceeded, "deadline", "0"},
	} {
		recordReturnedError(ctx, span, tc.err)
		a := span.(trace.ReadOnlySpan).Attributes()
		if returnedValue(a, "failure.returned_kind") != tc.kind || returnedValue(a, "failure.flaps_status") != tc.http || returnedValue(a, "failure.context_state") != "canceled" || strings.Contains(fmt.Sprint(a), "private") {
			t.Fatalf("expected %s, got %v", tc.kind, a)
		}
	}
}

// Ensure old links cannot silently resolve to the new error after a retry
// overwrites a span. Also check the replacement with no pointer identity.
func TestReturnedSnapshotReplaced(t *testing.T) {
	ctx := withErrorObservations(t.Context(), "cmd.deploy")
	tracer := trace.NewTracerProvider().Tracer("test")
	_, child := tracer.Start(ctx, "image")
	defer child.End()
	_, parent := tracer.Start(ctx, "deploy")
	defer parent.End()
	err := fmt.Errorf("wrapped: %w", io.EOF)
	recordReturnedError(ctx, child, err)
	recordReturnedError(ctx, parent, err)
	ids := parent.(trace.ReadOnlySpan).Attributes()
	linked := returnedValue(ids, "failure.observed_seqs")
	if returnedValue(ids, "failure.observed_span_ids") != child.SpanContext().SpanID().String() || linked == "" || linked != returnedValue(child.(trace.ReadOnlySpan).Attributes(), "failure.observation_seq") {
		t.Fatal("missing snapshot")
	}
	recordReturnedError(ctx, child, err)
	if linked == returnedValue(child.(trace.ReadOnlySpan).Attributes(), "failure.observation_seq") {
		t.Fatal("same pointer did not advance the sequence")
	}
	recordReturnedError(ctx, child, context.Canceled)
	if linked == returnedValue(child.(trace.ReadOnlySpan).Attributes(), "failure.observation_seq") {
		t.Fatal("stale observation still matches")
	}
	recordReturnedError(ctx, parent, err)
	ids = parent.(trace.ReadOnlySpan).Attributes()
	if returnedValue(ids, "failure.observed_span_ids") != "" || returnedValue(ids, "failure.observed_seqs") != "" {
		t.Fatal("linked a superseded error")
	}
}

// Ensure only retained observations are linked under concurrent failures,
// with a corresponding command-local sequence for each retained span.
func TestReturnedConcurrentHistory(t *testing.T) {
	ctx := withErrorObservations(t.Context(), "cmd.machine.start")
	tracer := trace.NewTracerProvider().Tracer("test")
	err := fmt.Errorf("same failure: %w", io.EOF)
	var wg sync.WaitGroup
	pairs := sync.Map{}
	for range 48 {
		wg.Go(func() {
			_, child := tracer.Start(ctx, "phase")
			defer child.End()
			recordReturnedError(ctx, child, err)
			pairs.Store(child.SpanContext().SpanID().String(), returnedValue(child.(trace.ReadOnlySpan).Attributes(), "failure.observation_seq"))
		})
	}
	wg.Wait()
	_, cmd := tracer.Start(ctx, "command")
	defer cmd.End()
	recordReturnedError(ctx, cmd, err)
	attrs := cmd.(trace.ReadOnlySpan).Attributes()
	ids := strings.Split(returnedValue(attrs, "failure.observed_span_ids"), ",")
	refs := strings.Split(returnedValue(attrs, "failure.observed_seqs"), ",")
	if len(ids) != 32 || len(refs) != 32 || returnedValue(attrs, "failure.observations_truncated") != "true" {
		t.Fatal("history bound")
	}
	for i, id := range ids {
		if seq, ok := pairs.Load(id); !ok || seq != refs[i] {
			t.Fatal("mismatched observation")
		}
	}

	// An unlinked sentinel has no missing pointer matches, even after eviction.
	recordReturnedError(ctx, cmd, io.EOF)
	attrs = cmd.(trace.ReadOnlySpan).Attributes()
	if returnedValue(attrs, "failure.observations_truncated") != "false" || returnedValue(attrs, "failure.returned_kind") != "eof" {
		t.Fatal("a bare sentinel inherited history eviction")
	}
}
