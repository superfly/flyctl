//go:build !windows

package trace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/iostreams"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func TestRunChildPassesTraceContextAndExitStatus(t *testing.T) {
	provider := sdktrace.NewTracerProvider()
	ctx, span := provider.Tracer("test").Start(iostreams.NewContext(context.Background(), iostreams.System()), "wrapper")
	defer span.End()

	dir := t.TempDir()
	capture := filepath.Join(dir, "parent")
	err := runChild(ctx, []string{"/bin/sh", "-c", `printf '%s' "$FLYCTL_TRACEPARENT" > "$1"; exit 23`, "child", capture})
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Code != 23 {
		t.Fatalf("want exit 23, got %v", err)
	}
	parent, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	sc := span.SpanContext()
	want := "00-" + sc.TraceID().String() + "-" + sc.SpanID().String() + "-01"
	if string(parent) != want {
		t.Fatalf("traceparent = %q, want %q", parent, want)
	}
}

func TestRunChildForwardsInterruptAndPreservesSuccessfulCancellation(t *testing.T) {
	streams := iostreams.System()
	streams.In = nil // Exercise the separate process group used by the deployer.
	ctx := iostreams.NewContext(context.Background(), streams)
	ready := filepath.Join(t.TempDir(), "ready")
	done := make(chan error, 1)

	go func() {
		done <- runChild(ctx, []string{"/bin/sh", "-c", `trap 'exit 0' INT; echo "$$" > "$1"; while :; do sleep 1; done`, "child", ready})
	}()

	deadline := time.After(5 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case err := <-done:
			t.Fatalf("child exited before interrupt: %v", err)
		case <-deadline:
			t.Fatal("child was not ready")
		case <-ticker.C:
			if data, err := os.ReadFile(ready); err == nil && len(data) > 0 {
				goto interrupt
			}
		}
	}

interrupt:
	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		var exit *ExitError
		if !errors.As(err, &exit) || exit.Code != 0 {
			t.Fatalf("want Ruby-style successful cancellation, got %v", err)
		}
	case <-deadline:
		t.Fatal("child did not receive interrupt")
	}
}

// Ensure a terminal code survives the child boundary without changing its exit
// status, and arbitrary output or a successful exit cannot create a failure.
func TestRunChildRelaysOnlyKnownTerminalFailureCodes(t *testing.T) {
	ctx := iostreams.NewContext(context.Background(), iostreams.System())
	for _, test := range []struct {
		name, output, exit string
		want               tracing.WorkflowErrorCode
	}{
		{"known", "deployer_git_fetch_failed", "23", tracing.WorkflowErrorDeployerGitFetchFailed},
		{"arbitrary text", "private child diagnostics", "23", tracing.WorkflowErrorUnknown},
		{"multiple codes", "deployer_git_fetch_failed\ndeployer_plan_failed", "23", tracing.WorkflowErrorUnknown},
		{"successful child", "deployer_git_fetch_failed", "0", tracing.WorkflowErrorUnknown},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := runChild(ctx, []string{"/bin/sh", "-c", `test "$FLY_DEPLOYER_FAILURE_FD" = 3 && printf '%s' "$1" >&3; exit "$2"`, "child", test.output, test.exit})
			if test.exit == "0" {
				if err != nil {
					t.Fatalf("successful command returned %v", err)
				}
				return
			}
			var exit *ExitError
			if !errors.As(err, &exit) || exit.Code != 23 {
				t.Fatalf("want exit 23, got %v", err)
			}
			if code := tracing.WorkflowErrorCodeFor(err); code != test.want {
				t.Fatalf("want %s, got %s", test.want, code)
			}
		})
	}
}
