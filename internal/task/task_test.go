package task

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/superfly/flyctl/internal/logger"
)

func TestFromContextPanics(t *testing.T) {
	assert.Panics(t, func() { _ = FromContext(context.Background()) })
}

func TestClient(t *testing.T) {
	exp := new(manager)

	ctx := WithContext(context.Background(), exp)
	assert.Same(t, exp, FromContext(ctx))
}

// A signal cancels the command's context while the command is still running.
// Finalizers must wait for Shutdown, so they see what the command did after
// the signal, such as recording its metrics.
func TestFinalizerWaitsForShutdownNotCancellation(t *testing.T) {
	defer func(g time.Duration) { finalizerGrace = g }(finalizerGrace)
	finalizerGrace = time.Hour // only Shutdown may release the finalizer

	ctx, signal := context.WithCancel(testContext())
	m := New()
	m.Start(ctx)

	var recorded atomic.Bool
	ran := make(chan bool, 1)
	m.RunFinalizer(func(context.Context) { ran <- recorded.Load() })

	signal()
	select {
	case <-ran:
		t.Fatal("finalizer ran on cancellation, before Shutdown")
	case <-time.After(100 * time.Millisecond):
	}

	recorded.Store(true) // the command returns and records its stats
	m.Shutdown()

	select {
	case sawRecord := <-ran:
		assert.True(t, sawRecord, "finalizer ran before the command finished")
	default:
		t.Fatal("finalizer did not run during Shutdown")
	}
}

// A command that doesn't return after a signal still gets its finalizers run,
// after finalizerGrace, as it did when they ran at the signal.
func TestFinalizerRunsAfterGraceIfCommandNeverReturns(t *testing.T) {
	defer func(g time.Duration) { finalizerGrace = g }(finalizerGrace)
	finalizerGrace = 50 * time.Millisecond

	ctx, signal := context.WithCancel(testContext())
	m := New()
	m.Start(ctx)
	t.Cleanup(m.Shutdown)

	ran := make(chan struct{})
	m.RunFinalizer(func(context.Context) { close(ran) })

	signal()
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("finalizer never ran though Shutdown never came")
	}
}

// Without a signal, finalizers run during Shutdown as before.
func TestFinalizerRunsOnShutdown(t *testing.T) {
	m := New()
	m.Start(testContext())

	ran := make(chan struct{})
	m.RunFinalizer(func(ctx context.Context) {
		assert.Error(t, ctx.Err(), "finalizers still get a cancelled context")
		close(ran)
	})

	m.Shutdown()

	select {
	case <-ran:
	default:
		t.Fatal("finalizer did not run during Shutdown")
	}
}

func testContext() context.Context {
	return logger.NewContext(context.Background(), logger.New(io.Discard, logger.Info, false))
}
