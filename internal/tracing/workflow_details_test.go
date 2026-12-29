package tracing

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"syscall"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

type sqlStateError struct{ state string }

func (e sqlStateError) Error() string    { return "private SQL and credentials" }
func (e sqlStateError) SQLState() string { return e.state }

// Ensure workflow redaction preserves typed SQLSTATE and filesystem causes,
// while rejecting malformed states, mixed causes and private diagnostic text.
func TestWorkflowStructuredErrorDetails(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want map[string]string
	}{
		{"SQLSTATE", fmt.Errorf("private wrapper: %w", sqlStateError{"42P01"}), map[string]string{"error.type": "postgresql", "db.response.status_code": "42P01"}},
		{"invalid SQLSTATE", sqlStateError{"secret"}, map[string]string{"error.type": "postgresql"}},
		{"local permission", &os.PathError{Op: "open", Path: "private-path", Err: syscall.EACCES}, map[string]string{"error.type": "filesystem", "error.os_code": "permission_denied"}},
		{"network refusal", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, map[string]string{"error.type": "network", "network.error.code": "connection_refused"}},
		{"DNS lookup", &net.DNSError{Name: "private-host", IsNotFound: true}, map[string]string{"error.type": "network", "network.error.code": "dns_not_found"}},
		{"wrapped DNS lookup", &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Name: "private-host", IsNotFound: true}}, map[string]string{"error.type": "network", "network.error.code": "dns_not_found"}},
		{"json type", &json.UnmarshalTypeError{Field: "private-field"}, map[string]string{"error.type": "json_type"}},
		{"certificate", fmt.Errorf("private: %w", x509.UnknownAuthorityError{}), map[string]string{"error.type": "tls_unknown_authority"}},
		{"short read", fmt.Errorf("private: %w", io.ErrUnexpectedEOF), map[string]string{"error.type": "unexpected_eof"}},
		{"end of stream", io.EOF, map[string]string{"error.type": "eof"}},
		{"ambiguous stream", errors.Join(io.EOF, io.ErrUnexpectedEOF), nil},
		{"mixed failures", errors.Join(sqlStateError{"42P01"}, errors.New("private")), nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			provider := trace.NewTracerProvider(trace.WithSpanProcessor(recorder))
			ctx, span := provider.Tracer("test").Start(context.Background(), "workflow.execute_sql")
			finishWorkflowSpan(ctx, span, tt.err)
			got := recorder.Ended()[0]
			if len(got.Attributes()) != len(tt.want)+1 || len(got.Events()) != 0 {
				t.Fatalf("unexpected diagnostic fields: %v", got.Attributes())
			}
			for key, want := range tt.want {
				if value := attrValue(got.Attributes(), key); value != want {
					t.Fatalf("%s=%q, want %q", key, value, want)
				}
			}
			if got.Status().Description != "workflow operation failed" {
				t.Fatal(got.Status())
			}
		})
	}
}

// Ensure the actual child exit status survives wrapped process errors without
// exporting argv, SQL, paths, stdout or stderr.
func TestWorkflowProcessExitDetails(t *testing.T) {
	if os.Getenv("FLYCTL_WORKFLOW_EXIT_HELPER") == "1" {
		os.Exit(17)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestWorkflowProcessExitDetails$")
	cmd.Env = append(os.Environ(), "FLYCTL_WORKFLOW_EXIT_HELPER=1")
	err := cmd.Run()
	if err == nil {
		t.Fatal("expected failed child")
	}
	recorder := tracetest.NewSpanRecorder()
	provider := trace.NewTracerProvider(trace.WithSpanProcessor(recorder))
	ctx, span := provider.Tracer("test").Start(context.Background(), "workflow.execute_sql")
	finishWorkflowSpan(ctx, span, fmt.Errorf("private SQL: %w", err))
	attrs := recorder.Ended()[0].Attributes()
	if attrValue(attrs, "error.type") != "process_exit" {
		t.Fatal(attrs)
	}
	var found bool
	for _, a := range attrs {
		if string(a.Key) == "process.exit.code" {
			found = a.Value == attribute.IntValue(17)
		}
	}
	if !found || len(attrs) != 3 {
		t.Fatal(attrs)
	}
}
