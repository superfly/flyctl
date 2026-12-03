// Package task implements async task handling.
package task

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/terminal"
)

type contextKey struct{}

// WithContext derives a Context that carries the given Manager from ctx.
func WithContext(ctx context.Context, m Manager) context.Context {
	return context.WithValue(ctx, contextKey{}, m)
}

// FromContext returns the Manager ctx carries. It panics in case ctx carries
// no Manager.
func FromContext(ctx context.Context) Manager {
	return ctx.Value(contextKey{}).(Manager)
}

// NewWithContext derives a Context that carries a new Manager
func NewWithContext(ctx context.Context) context.Context {
	return WithContext(ctx, New())
}

// New initializes and returns a Manager which runs its tasks on the chain
// of the given parent context.
func New() Manager {
	return &manager{
		queue:    make(chan Task, 10),
		stopping: make(chan struct{}),
	}
}

// Task wraps the set of tasks.
type Task func(context.Context)

// Manager implements a task manager.
type Manager interface {
	pkg() // internal

	// Start begins running background tasks with the provided context.
	Start(context.Context)

	// Run enqueues the task to run in the background.
	Run(Task)

	// RunFinalizer enqueues the task to run in the background once Shutdown
	// begins, or finalizerGrace after the context is cancelled if Shutdown
	// hasn't begun by then. Finalizers run only if Start was called.
	RunFinalizer(Task)

	// Shutdown instructs all the tasks to shutdown and waits until they've done
	// so.
	Shutdown()

	// ShutdownWithTimeout instructs all the tasks to shutdown and waits up until the timeout for them to complete.
	ShutdownWithTimeout(time.Duration)
}

// finalizerGrace is how long finalizers wait, once the context is cancelled,
// for the command to return and Shutdown to begin.
var finalizerGrace = 2 * time.Second

type manager struct {
	queue chan Task
	// stopping is closed by Shutdown, so finalizers wait for it rather than
	// for the context, which a signal cancels while the command still runs.
	stopping chan struct{}
	started  atomic.Bool
	sync.WaitGroup
}

func (*manager) pkg() {}

func (m *manager) Start(ctx context.Context) {
	log := logger.FromContext(ctx)

	ctx, cancel := context.WithCancelCause(ctx)

	started := m.started.Swap(true)
	if started {
		cancel(fmt.Errorf("task manager stopped: %w", context.Canceled))
		log.Debug("Task manager has already started; not starting again")

		return
	}

	go func() {
		defer cancel(fmt.Errorf("task manager stopped: %w", context.Canceled))

		log.Debug("Starting task manager")

		for t := range m.queue {
			go func() {
				defer m.Done()
				t(ctx)
			}()
		}

		log.Debug("Task manager done")
	}()
}

func (m *manager) Run(t Task) {
	m.Add(1)
	m.queue <- t
}

func (m *manager) RunFinalizer(t Task) {
	m.Run(func(ctx context.Context) {
		// Wait for Shutdown, not just the context: Ctrl+C or SIGTERM cancels
		// the context at once, before the command has returned and recorded
		// what it did (such as its command/stats metric). A command that
		// doesn't return soon after the signal may never do so, so don't
		// wait on it past finalizerGrace.
		select {
		case <-m.stopping:
		case <-ctx.Done():
			select {
			case <-m.stopping:
			case <-time.After(finalizerGrace):
			}
		}
		<-ctx.Done()

		t(ctx)
	})
}

func (m *manager) Shutdown() {
	close(m.stopping)
	close(m.queue)
	started := m.started.Swap(true)
	if started {
		m.Wait()
	}
}

func (m *manager) ShutdownWithTimeout(timeout time.Duration) {
	ctx, cancel := context.WithTimeoutCause(context.Background(), timeout, fmt.Errorf("shutting down background tasks: %w", context.DeadlineExceeded))
	defer cancel()

	done := make(chan struct{}, 1)
	go func() {
		m.Shutdown()
		done <- struct{}{}
	}()

	select {
	case <-ctx.Done():
		terminal.Debug("Shutdown timed out, exiting")
	case <-done:
	}
}
