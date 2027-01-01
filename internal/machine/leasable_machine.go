package machine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jpillora/backoff"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/ctrlc"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/statuslogger"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/terminal"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// exitEventReadTimeout bounds each Machine GET while waiting for an exit event,
// so one stalled read leaves time for another poll.
var exitEventReadTimeout = 30 * time.Second

const (
	// LeaseRequestTimeout bounds a single background refresh or lease release.
	LeaseRequestTimeout = 10 * time.Second

	// First delay before retrying a failed background refresh.
	leaseRefreshRetryDelay = 250 * time.Millisecond
)

// How long a release waits for an in-flight refresh before canceling it.
var leaseRefreshGracePeriod = 3 * time.Second

type WaitOptions struct {
	allowInfinite bool
	justCreated   bool
	version       string
}

type WaitOption func(*WaitOptions)

func WithAllowInfinite(allow bool) WaitOption {
	return func(opts *WaitOptions) {
		opts.allowInfinite = allow
	}
}

func WithJustCreated() WaitOption {
	return func(opts *WaitOptions) {
		opts.justCreated = true
	}
}

func WithVersion(version string) WaitOption {
	return func(opts *WaitOptions) {
		opts.version = version
	}
}

type LeasableMachine interface {
	Machine() *fly.Machine
	HasLease() bool
	OwnsLease(nonce string) bool
	AcquireLease(context.Context, time.Duration) error
	RefreshLease(context.Context, time.Duration) error
	VerifyLease(context.Context) (int64, error)
	ReleaseLease(context.Context) error
	StartBackgroundLeaseRefresh(context.Context, time.Duration, time.Duration)
	Update(context.Context, fly.LaunchMachineInput) error
	Start(context.Context) error
	Stop(context.Context, string) error
	Destroy(context.Context, bool) error
	MarkDestroyed()
	Cordon(context.Context) error
	WaitForState(context.Context, string, time.Duration, ...WaitOption) error
	WaitForSmokeChecksToPass(context.Context) error
	WaitForHealthchecksToPass(context.Context, time.Duration) error
	WaitForEventType(context.Context, string, time.Duration, bool) (*fly.MachineEvent, error)
	WaitForEventTypeAfterType(context.Context, string, string, time.Duration, bool) (*fly.MachineEvent, error)
	FormattedMachineId() string
	GetMinIntervalAndMinGracePeriod() (time.Duration, time.Duration)
	SetMetadata(ctx context.Context, k, v string) error
	GetMetadata(ctx context.Context) (map[string]string, error)
}

type leasableMachine struct {
	flapsClient            flapsutil.FlapsClient
	io                     *iostreams.IOStreams
	colorize               *iostreams.ColorScheme
	appName                string
	machine                *fly.Machine
	machineID              string // Update replaces machine while the background refresher is running.
	leaseRefreshCancelFunc context.CancelFunc
	destroyed              atomic.Bool // Read by the background lease refresher during teardown.
	showLogs               bool
	retryDelay             func(time.Duration) time.Duration

	// Serialize refresh and release so a late refresh can't recreate a cleared lease.
	mu             sync.Mutex
	leaseNonce     string
	leaseExpiresAt time.Time
}

func (lm *leasableMachine) nextRetryDelay(b *backoff.Backoff) time.Duration {
	delay := b.Duration()
	if lm.retryDelay != nil {
		return lm.retryDelay(delay)
	}

	return delay
}

// NewLeasableMachine creates a wrapper for the given machine.
// A lease must be held before calling this function.
func NewLeasableMachine(flapsClient flapsutil.FlapsClient, io *iostreams.IOStreams, appName string, machine *fly.Machine, showLogs bool) LeasableMachine {
	// TODO: make sure the other functions handle showLogs correctly
	return NewLeasableMachineWithExpiry(flapsClient, io, appName, machine, showLogs, time.Time{})
}

// NewLeasableMachineWithExpiry keeps the grant expiry or a conservative launch deadline.
func NewLeasableMachineWithExpiry(flapsClient flapsutil.FlapsClient, io *iostreams.IOStreams, appName string, machine *fly.Machine, showLogs bool, expiresAt time.Time) LeasableMachine {
	return &leasableMachine{
		flapsClient:    flapsClient,
		io:             io,
		colorize:       io.ColorScheme(),
		appName:        appName,
		machine:        machine,
		machineID:      machine.ID,
		leaseNonce:     machine.LeaseNonce,
		leaseExpiresAt: expiresAt,
		showLogs:       showLogs,
	}
}

func (lm *leasableMachine) Update(ctx context.Context, input fly.LaunchMachineInput) error {
	if lm.IsDestroyed() {
		return fmt.Errorf("error cannot update machine %s that was already destroyed", lm.machine.ID)
	}
	if !lm.HasLease() {
		return fmt.Errorf("no current lease for machine %s", lm.machine.ID)
	}
	input.ID = lm.machine.ID
	updateMachine, err := lm.flapsClient.Update(ctx, lm.appName, input, lm.leaseNonce)
	if err != nil {
		return err
	}
	lm.machine = updateMachine

	return nil
}

func (lm *leasableMachine) Stop(ctx context.Context, signal string) error {
	if lm.IsDestroyed() {
		return fmt.Errorf("cannon stop machine %s that was already destroyed", lm.machine.ID)
	}

	input := fly.StopMachineInput{
		ID:     lm.machine.ID,
		Signal: signal,
	}

	return lm.flapsClient.Stop(ctx, lm.appName, input, lm.leaseNonce)
}

func (lm *leasableMachine) Destroy(ctx context.Context, kill bool) error {
	if lm.IsDestroyed() {
		return nil
	}
	input := fly.RemoveMachineInput{
		ID:   lm.machine.ID,
		Kill: kill,
	}
	err := lm.flapsClient.Destroy(ctx, lm.appName, input, lm.leaseNonce)
	if err != nil {
		return err
	}
	lm.MarkDestroyed()

	return nil
}

// MarkDestroyed records a successful deletion even when the caller had to
// destroy the Machine without its lease.
func (lm *leasableMachine) MarkDestroyed() {
	lm.destroyed.Store(true)
	// An in-flight refresh holds mu until its request returns. Stop it now
	// so ReleaseLease can take mu even if the response never arrives.
	if lm.leaseRefreshCancelFunc != nil {
		lm.leaseRefreshCancelFunc()
	}
}

func (lm *leasableMachine) Cordon(ctx context.Context) error {
	if lm.IsDestroyed() {
		return fmt.Errorf("cannot cordon machine %s that was already destroyed", lm.machine.ID)
	}

	return lm.flapsClient.Cordon(ctx, lm.appName, lm.machine.ID, lm.leaseNonce)
}

func (lm *leasableMachine) FormattedMachineId() string {
	m := lm.Machine()
	processGroup := m.ProcessGroup()
	if processGroup == "" || m.IsFlyAppsReleaseCommand() || m.IsFlyAppsConsole() {
		return m.ID
	}

	return fmt.Sprintf("%s [%s]", m.ID, processGroup)
}

func (lm *leasableMachine) logStatusWaiting(ctx context.Context, desired string) {
	statuslogger.Logf(ctx, "Waiting for %s to have state: %s", lm.colorize.Bold(lm.FormattedMachineId()), lm.colorize.Yellow(desired))
}

func (lm *leasableMachine) logStatusFinished(ctx context.Context, current string) {
	statuslogger.Logf(ctx, "Machine %s has state: %s", lm.colorize.Bold(lm.FormattedMachineId()), lm.colorize.Green(current))
}

func (lm *leasableMachine) logHealthCheckStatus(ctx context.Context, status *fly.HealthCheckStatus) {
	if status == nil {
		return
	}
	resColor := lm.colorize.Green
	if status.Passing != status.Total {
		resColor = lm.colorize.Yellow
	}
	statuslogger.Logf(ctx,
		"Waiting for %s to become healthy: %s\n",
		lm.colorize.Bold(lm.FormattedMachineId()),
		resColor(fmt.Sprintf("%d/%d", status.Passing, status.Total)),
	)
}

func (lm *leasableMachine) Start(ctx context.Context) error {
	if lm.IsDestroyed() {
		return fmt.Errorf("error cannot start machine %s that was already destroyed", lm.machine.ID)
	}
	if lm.HasLease() {
		return fmt.Errorf("error cannot start machine %s because it has a lease", lm.machine.ID)
	}
	if lm.showLogs {
		lm.logStatusWaiting(ctx, fly.MachineStateStarted)
	}
	_, err := lm.flapsClient.Start(ctx, lm.appName, lm.machine.ID, "")
	if err != nil {
		return err
	}

	return nil
}

// ResolveWaitTimeoutContext returns a context that will timeout, with the possibility of an untimed context on time=0 if
// the flag allowInfinite is set to true.
func ResolveWaitTimeoutContext(ctx context.Context, timeout time.Duration, allowInfinite bool) (context.Context, context.CancelFunc, time.Duration) {
	// This situation is a bug, so we'll just go with vaguely normal behavior.
	if !allowInfinite && timeout == 0 {
		terminal.Warnf("ResolveWaitTimeoutContext: allowInfinite is false and timeout is 0, setting timeout to 2 minutes\n")
		timeout = 2 * time.Minute
	}
	if timeout != 0 {
		// If we have a timeout, put it on the context.
		waitCtx, cancel := context.WithTimeoutCause(ctx, timeout, fmt.Errorf("waiting for machine state: %w", context.DeadlineExceeded))

		return waitCtx, cancel, timeout
	} else {
		// We'll set a timeout of 2 minutes for flaps, knowing that it will keep
		// polling until the machine is in the desired state. (this is just so we don't keep spamming the API)
		// We'll keep polling because the actual stopping mechanism is the context, which we haven't set a timeout on.
		return ctx, func() {}, 2 * time.Minute
	}
}

func (lm *leasableMachine) WaitForState(ctx context.Context, desiredState string, timeout time.Duration, opts ...WaitOption) error {
	options := &WaitOptions{}
	for _, opt := range opts {
		opt(options)
	}

	waitCtx, cancel, timeout := ResolveWaitTimeoutContext(ctx, timeout, options.allowInfinite)
	waitCtx, cancel = ctrlc.HookCancelableContext(waitCtx, cancel)
	defer cancel()
	defer func() { tracing.RecordCancellation(waitCtx, trace.SpanFromContext(waitCtx)) }()
	b := &backoff.Backoff{
		Min:    500 * time.Millisecond,
		Max:    2 * time.Second,
		Factor: 2,
		Jitter: true,
	}
	if lm.showLogs {
		lm.logStatusWaiting(ctx, desiredState)
	}
	waitOpts := []flaps.WaitOption{flaps.WithWaitStates(desiredState), flaps.WithWaitTimeout(timeout)}
	if options.version != "" {
		waitOpts = append(waitOpts, flaps.WithWaitVersion(options.version))
	}
	var poll stateWait
	for {
		err := poll.once(waitCtx, lm.flapsClient, lm.appName, lm.Machine().ID, waitOpts...)
		notFoundResponse := isNotFoundErr(err)
		switch {
		case errors.Is(waitCtx.Err(), context.Canceled):
			return err
		case errors.Is(waitCtx.Err(), context.DeadlineExceeded):
			return WaitTimeoutErr{
				machineID:    lm.machine.ID,
				timeout:      timeout,
				desiredState: desiredState,
			}
		case notFoundResponse && desiredState == fly.MachineStateDestroyed:
			// We're waiting for destroyed state and the machine no longer exists - success
		case options.version != "" && isTerminalVersionWaitError(err):
			return err
		case notFoundResponse && options.justCreated:
			// Machine not found but we just created it - retry with backoff (it may not be visible yet)
			select {
			case <-time.After(lm.nextRetryDelay(b)):
			case <-waitCtx.Done():
			}

			continue
		case notFoundResponse:
			// Machine not found and we didn't just create it - return error immediately
			return err
		case err != nil:
			// Otherwise retry with backoff
			select {
			case <-time.After(lm.nextRetryDelay(b)):
			case <-waitCtx.Done():
			}

			continue
		default:
			// Success
		}
		if lm.showLogs {
			lm.logStatusFinished(ctx, desiredState)
		}

		return nil
	}
}

const smokeWindow = 10 * time.Second

func smokeExit(event *fly.MachineEvent) *fly.MachineExitEvent {
	req := event.Request
	if req == nil {
		return nil
	}
	if req.ExitEvent == nil && req.MonitorEvent != nil {
		return req.MonitorEvent.ExitEvent
	}

	return req.ExitEvent
}

// Events are newest first. Never borrow a restart across a launch.
func smokeTransition(events []*fly.MachineEvent) *fly.MachineEvent {
	for _, event := range events {
		if event == nil || event.Type == "exit" || event.Type == "launch" {
			return event
		}
	}

	return nil
}

func unexpectedSmokeRestart(event *fly.MachineEvent) bool {
	if event == nil || event.Type != "exit" {
		return false
	}
	exit := smokeExit(event)

	return exit != nil && exit.Restarting && !exit.RequestedStop && exit.ExitCode != 0
}

type smokeHistory struct {
	transition *fly.MachineEvent
	startedAt  int64
}

// Remember a newer launch or clean exit too. Otherwise a short response
// can resurrect a restart that a previous poll already ruled out.
func (h *smokeHistory) checkExit(target, machine *fly.Machine) (*fly.MachineEvent, error) {
	if machine == nil || slices.Contains(machine.Events, nil) {
		return nil, errors.New("incomplete machine event during smoke checks")
	}
	version := updateVersion(target)
	if machine.ID != target.ID || (version != "" && (updateVersion(machine) != version || hasOtherInstance(target, machine))) {
		return nil, nil
	}
	if start := machine.GetLatestEventOfType("start"); start != nil {
		h.startedAt = max(h.startedAt, start.Timestamp)
	}
	event := smokeTransition(machine.Events)
	if event == nil {
		// The retry target can be the only snapshot with the first exit.
		// A recent restart still needs its observation window.
		prior := smokeTransition(target.Events)
		if h.transition == nil && version != "" && unexpectedSmokeRestart(prior) &&
			prior.Request.RestartCount == 1 && time.Since(prior.Time()) < smokeWindow {
			return prior, nil
		}

		return nil, nil
	}
	if h.transition != nil && event.Timestamp < h.transition.Timestamp {
		return nil, nil
	}
	if event.Type == "launch" {
		h.transition = event

		return nil, nil
	}
	exit := smokeExit(event)
	if exit == nil {
		return nil, errors.New("incomplete exit event during smoke checks")
	}
	count := event.Request.RestartCount
	if exit.RequestedStop || exit.ExitCode == 0 || count < 1 {
		h.transition = event

		return nil, nil
	}
	if !exit.Restarting {
		// Re-reading the terminal exit must not erase what preceded it.
		if event.Timestamp <= h.startedAt || !h.repeatExit(target, machine) {
			return nil, nil
		}
	} else if count == 1 {
		h.transition = event
		if version == "" {
			return nil, nil
		}

		return event, nil
	}

	return nil, flyerr.Expected(errors.New("the app appears to be crashing"))
}

// Metadata writes inherit the stopped state and can push the exit down
// the event list. A later lifecycle event must still block that exit.
func stoppedSmokeHistory(m *fly.Machine) *fly.Machine {
	for i, e := range m.Events {
		if e != nil && e.Status == fly.MachineStateStopped {
			switch e.Type {
			case "metadata_update", "cordon", "uncordon", "promote", "rootfs_usage":
				continue
			}
		}
		if i == 0 {
			return m
		}
		snapshot := *m
		snapshot.Events = m.Events[i:]

		return &snapshot
	}

	return m
}

// The previous exit can fall out of the five recent events. Use the most
// recent evidence from this response, earlier polls and the retry target.
func (h *smokeHistory) repeatExit(target, machine *fly.Machine) bool {
	machine = stoppedSmokeHistory(machine)
	target = stoppedSmokeHistory(target)
	latest := machine.Events[0]
	history := target.Events
	if evidence := inspectStoppedHealth(target, machine); evidence.exit == nil {
		// A retried deploy may use an already refreshed Machine. The exit
		// can be in both reads, but it must still be the latest in both.
		if evidence.kind != "stale" || target.State != fly.MachineStateStopped || latest.ID == "" {
			return false
		}
		known := target.Events[0]
		if known.Type != "exit" || known.ID != latest.ID || known.Timestamp != latest.Timestamp {
			return false
		}
		history = history[1:]
	}
	if latest.Status != "" && latest.Status != fly.MachineStateStopped {
		return false
	}
	prior := smokeTransition(machine.Events[1:])
	for _, candidate := range []*fly.MachineEvent{smokeTransition(history), prior} {
		if candidate != nil && (h.transition == nil || candidate.Timestamp >= h.transition.Timestamp) {
			h.transition = candidate
		}
	}
	if prior != nil && prior.Type == "launch" {
		return false
	}
	first := h.transition
	if first == nil || first.Type == "launch" {
		// Without a previous exit, only rely on multiple retries under
		// the default or on-failure policy. Always can restart clean exits.
		cfg := machine.GetConfig()
		if cfg == nil || cfg.Restart == nil {
			cfg = target.GetConfig()
		}

		return latest.Request.RestartCount > 1 && (cfg == nil || cfg.Restart == nil ||
			cfg.Restart.Policy == "" || cfg.Restart.Policy == fly.MachineRestartPolicyOnFailure)
	}

	return first.Timestamp > 0 && latest.Timestamp > first.Timestamp &&
		(first.ID == "" || latest.ID != first.ID) && unexpectedSmokeRestart(first)
}

// A recovered Machine can still show the old exit after its launch has
// fallen out of the event history. Keep the original observation window.
func recoveredSmokeRestart(machine *fly.Machine, restart *fly.MachineEvent) bool {
	start := machine.GetLatestEventOfType("start")

	return start != nil && start.Status == fly.MachineStateStarted && start.Timestamp > restart.Timestamp &&
		time.Since(start.Time()) > smokeWindow
}

func (lm *leasableMachine) WaitForSmokeChecksToPass(ctx context.Context) error {
	ctx, cancel := ctrlc.HookContext(ctx)
	defer cancel()

	err := lm.waitForSmokeChecks(ctx)
	if errors.Is(err, context.Canceled) && ctx.Err() == ctrlc.AbortedByUser {
		return ctrlc.AbortedByUser
	}

	return err
}

// A slow response can still be valid. Give it the full window while
// allowing one overlapping GET on a separate connection. The boolean
// tells the caller to isolate later reads only if that route won.
func (lm *leasableMachine) smokeRead(ctx context.Context, id string, deadline time.Time, b *backoff.Backoff, observed bool) (*fly.Machine, error, bool) {
	type result struct {
		m     *fly.Machine
		err   error
		fresh bool
	}
	done := make(chan result, 2)
	get := func(ctx context.Context) {
		m, err := lm.flapsClient.Get(ctx, lm.appName, id)
		done <- result{m, err, flapsutil.IsFreshRead(ctx)}
	}
	go get(ctx)
	timer := time.NewTimer(min(smokeWindow/2, time.Until(deadline)/2))
	defer timer.Stop()
	select {
	case r := <-done:
		return r.m, r.err, false
	case <-timer.C:
		if ctx.Err() != nil {
			return nil, ctx.Err(), false
		}
	}
	fresh, cancel := context.WithCancel(flapsutil.WithFreshRead(ctx))
	defer cancel()
	go get(fresh)
	// Retry on the route that answered, keeping at most one request on
	// each route. A 404 must survive the other read hitting its deadline.
	var retry <-chan time.Time
	var retryCtx context.Context
	var failure result
	// A server response is stronger evidence than a dial error, even if
	// both are retryable. A missing Machine needs special treatment below.
	priority := func(err error) int {
		var api *flaps.FlapsError
		switch {
		case isNotFoundErr(err):
			return 4
		case errors.As(err, &api) && api.ResponseStatusCode > 0:
			return 3
		case flapsutil.IsTransientFlapsError(err):
			return 2
		case err != nil:
			return 1
		default:
			return 0
		}
	}
	for {
		select {
		case r := <-done:
			if ctx.Err() != nil && failure.err != nil {
				return nil, failure.err, failure.fresh
			}
			// Let the outer loop reserve its final version check after a late
			// lookup miss. A transport error on one connection cannot rule out
			// a successful answer on the other.
			var apiErr *flaps.FlapsError
			if r.err == nil || (observed && isMachineLookupMiss(r.err)) ||
				(errors.As(r.err, &apiErr) && apiErr.ResponseStatusCode >= 400 && !isNotFoundErr(r.err) && !flapsutil.IsTransientFlapsError(r.err)) {
				return r.m, r.err, r.fresh
			}
			if rank, previous := priority(r.err), priority(failure.err); rank > previous || (rank == previous && !r.fresh) {
				failure = r
			}
			if retry != nil { // Both attempts failed.
				return nil, failure.err, failure.fresh
			}
			retryCtx = ctx
			if r.fresh {
				retryCtx = fresh
			}
			retry = time.After(lm.nextRetryDelay(b))
		case <-retry:
			if ctx.Err() != nil {
				return nil, failure.err, failure.fresh
			}
			retry = nil
			go get(retryCtx)
		case <-ctx.Done():
			if failure.err != nil {
				return nil, failure.err, failure.fresh
			}
			return nil, ctx.Err(), true
		}
	}
}

func (lm *leasableMachine) waitForSmokeChecks(ctx context.Context) error {
	ctx, span := tracing.GetTracer().Start(ctx, "wait_for_smoke_checks")
	defer span.End()

	timeout := fmt.Errorf("observing machine smoke checks: %w", context.DeadlineExceeded)
	waitCtx, cancel := context.WithTimeoutCause(ctx, smokeWindow, timeout)
	defer cancel()

	b := &backoff.Backoff{
		Min:    500 * time.Millisecond,
		Max:    2 * time.Second,
		Factor: 2,
		Jitter: true,
	}

	if lm.showLogs {
		statuslogger.Logf(ctx, "Checking that %s is up and running", lm.colorize.Bold(lm.FormattedMachineId()))
	}

	target := lm.Machine()
	version := updateVersion(target)
	started := func(m *fly.Machine) bool {
		return m != nil && m.ID == target.ID && version != "" && updateVersion(m) == version &&
			m.State == fly.MachineStateStarted && m.HostStatus == fly.HostStatusOk
	}
	deadline, _ := waitCtx.Deadline()
	observed, finalRead, extended := false, false, false
	var history smokeHistory
	var notFoundErr error
	var seen bool
	readCtx, stopReads := context.WithCancel(waitCtx)
	defer stopReads()
	for {
		var machine *fly.Machine
		// The window can close during a delay. A read after that can only fail.
		err := waitCtx.Err()
		if err == nil {
			if finalRead || flapsutil.IsFreshRead(waitCtx) || time.Until(deadline) < time.Second {
				machine, err = lm.flapsClient.Get(waitCtx, lm.appName, target.ID)
			} else {
				var recovered bool
				machine, err, recovered = lm.smokeRead(readCtx, target.ID, deadline, b, observed)
				if recovered {
					stopReads()
					// Canceling an HTTP/2 stream leaves its connection in the pool.
					// Isolate later reads as well, including any restart extension.
					ctx = flapsutil.WithFreshRead(ctx)
					waitCtx = flapsutil.WithFreshRead(waitCtx)
				}
			}
		}
		switch {
		case finalRead:
			if err != nil {
				return fmt.Errorf("rechecking machine %s during smoke checks: %w", target.ID, err)
			}
			if waitCtx.Err() != nil {
				return waitCtx.Err()
			}
			if !started(machine) || time.Until(deadline) <= 0 {
				return fmt.Errorf("could not confirm machine %s at version %s after lookup failure: %w", target.ID, version, notFoundErr)
			}
		case errors.Is(waitCtx.Err(), context.Canceled):
			tracing.RecordCancellation(waitCtx, span)
			return waitCtx.Err()
		case errors.Is(waitCtx.Err(), context.DeadlineExceeded):
			if isNotFoundErr(err) {
				notFoundErr = err
			}
			if notFoundErr != nil {
				tracing.RecordErrorEvent(waitCtx, span, notFoundErr)
				return fmt.Errorf("error getting machine %s from api: %w", lm.Machine().ID, notFoundErr)
			}
			tracing.RecordCancellation(waitCtx, span)
			if !seen {
				return fmt.Errorf("could not observe machine %s during smoke checks: %w", target.ID, waitCtx.Err())
			}

			return nil
		case isNotFoundErr(err):
			// Smoke checks run right after a machine is created, so it's
			// possible for the machine to not be found yet; especially if we're
			// checking across regions.
			notFoundErr = err
			delay := lm.nextRetryDelay(b)
			// If backoff would exhaust the smoke check, use the remaining
			// time for one read of the version we just saw running.
			if observed && isMachineLookupMiss(err) && time.Until(deadline) <= delay {
				finalRead = true
				continue
			}
			observed = false
			select {
			case <-time.After(delay):
			case <-waitCtx.Done():
			}

			continue
		case err != nil && flapsutil.IsTransientFlapsError(err):
			// A transient Get failure (typically a 5xx or a 408 from flaps'
			// call to flyd) shouldn't abort the whole wait loop — we're
			// polling by design. Sleep and try again until the wait context
			// expires.
			select {
			case <-time.After(lm.nextRetryDelay(b)):
			case <-waitCtx.Done():
			}

			continue
		case err != nil:
			tracing.RecordErrorEvent(waitCtx, span, err)

			return fmt.Errorf("error getting machine %s from api: %w", lm.Machine().ID, err)
		}

		notFoundErr = nil
		seen = seen || (machine != nil && machine.ID == target.ID && (version == "" || updateVersion(machine) == version))
		observed = started(machine)
		restart, err := history.checkExit(target, machine)
		if err != nil {
			tracing.RecordErrorEvent(waitCtx, span, err)

			return err
		}
		if startedAt, err := machine.MostRecentStartTimeAfterLaunch(); err == nil && time.Since(startedAt) > smokeWindow && machine.ID == target.ID && (version == "" || observed) {
			return nil
		}
		if restart != nil && !extended && (!observed || !recoveredSmokeRestart(machine, restart)) {
			// Shutdown and restart can delay the second exit event beyond
			// the original deadline. Allow at most one extra window.
			var stop context.CancelFunc
			waitCtx, stop = context.WithDeadlineCause(ctx, deadline.Add(smokeWindow), timeout)
			defer stop()
			deadline, _ = waitCtx.Deadline()
			readCtx, stopReads = context.WithCancel(waitCtx)
			defer stopReads()
			extended, finalRead = true, false
		}
		if finalRead {
			// Preserve the observation window without drawing a shorter delay.
			<-waitCtx.Done()
			if errors.Is(waitCtx.Err(), context.Canceled) {
				return waitCtx.Err()
			}

			return nil
		}
		select {
		case <-time.After(lm.nextRetryDelay(b)):
		case <-waitCtx.Done():
		}
	}
}

func isNotFoundErr(err error) bool {
	var flapsErr *flaps.FlapsError
	return errors.As(err, &flapsErr) && flapsErr.ResponseStatusCode == http.StatusNotFound
}

func (lm *leasableMachine) WaitForHealthchecksToPass(ctx context.Context, timeout time.Duration) (waitErr error) {
	// Count configured checks from the machine config, not the runtime status field.
	// Machine.Checks (runtime status) is empty for freshly-launched machines and
	// would cause us to skip health checking entirely if used as the gate.
	// Use GetConfig() to safely handle a nil Config field.
	target := lm.Machine()
	configuredChecks := 0
	if cfg := target.GetConfig(); cfg != nil {
		configuredChecks = len(cfg.Checks)
		for _, svc := range cfg.Services {
			configuredChecks += len(svc.Checks)
		}
	}
	ctx, span := tracing.GetTracer().Start(ctx, "wait_for_healthchecks", trace.WithAttributes(attribute.Int("num_checks", configuredChecks), attribute.Int64("timeout_ms", timeout.Milliseconds())))
	defer span.End()
	diagnostics := healthPollDiagnostics{}
	defer func() { diagnostics.record(ctx, span, waitErr, configuredChecks) }()
	if configuredChecks == 0 {
		return nil
	}
	waitCtx, cancel := ctrlc.HookCancelableContext(context.WithTimeoutCause(ctx, timeout, fmt.Errorf("waiting for machine health checks: %w", context.DeadlineExceeded)))
	defer cancel()

	b := &backoff.Backoff{
		Min:    1 * time.Second,
		Max:    2 * time.Second,
		Jitter: true,
	}

	printedFirst := false
	version := updateVersion(target)
	canRecheck := version != ""
	var observedThrough int64
	unhealthy := make(map[string]bool)
	for {
		active := waitCtx.Err() == nil
		updateMachine, err := lm.flapsClient.Get(waitCtx, lm.appName, target.ID)
		// A read after a canceled backoff never had a live request budget.
		if cause := waitCtx.Err(); cause != nil && errors.Is(err, cause) {
			diagnostics.interrupted = active
		} else {
			diagnostics.observeRead(err)
		}
		var apiErr *flaps.FlapsError
		switch {
		case errors.Is(waitCtx.Err(), context.Canceled):
			diagnostics.waitContextStopped = true
			tracing.RecordErrorEvent(waitCtx, span, waitCtx.Err())

			return waitCtx.Err()
		case errors.Is(waitCtx.Err(), context.DeadlineExceeded):
			diagnostics.waitContextStopped = true
			tracing.RecordErrorEvent(waitCtx, span, waitCtx.Err())

			return fmt.Errorf("timeout reached waiting for health checks to pass for machine %s: %w", target.ID, waitCtx.Err())
		case canRecheck && errors.As(err, &apiErr) &&
			apiErr.ResponseStatusCode == http.StatusNotFound && apiErr.Error() == "machine not found":
			// A Flaps replica can miss a Machine that already started. Allow
			// one more health poll for the same version within this wait.
			canRecheck = false
			diagnostics.transientErrors++
			select {
			case <-time.After(lm.nextRetryDelay(b)):
				continue
			case <-waitCtx.Done():
				diagnostics.waitContextStopped = true
				tracing.RecordErrorEvent(waitCtx, span, waitCtx.Err())

				return fmt.Errorf("waiting for health checks on machine %s (%v): %w", target.ID, apiErr, waitCtx.Err())
			}
		case err != nil && (errors.Is(err, syscall.EADDRNOTAVAIL) || flapsutil.IsTransientFlapsError(err)):
			diagnostics.transientErrors++
			// A transient Get during health polling is common (flaps' 408 when
			// its call to flyd times out, brief 5xx blips). Sleep and try
			// again — the outer waitCtx will cap total time.
			select {
			case <-time.After(lm.nextRetryDelay(b)):
			case <-waitCtx.Done():
			}

			continue
		case err != nil:
			tracing.RecordErrorEvent(waitCtx, span, err)

			return fmt.Errorf("error getting machine %s from api: %w", target.ID, err)
		}
		currentVersion := updateVersion(updateMachine)
		starting := updateMachine.State == "starting"
		if updateMachine.ID != target.ID || (version != "" && currentVersion != version) ||
			(updateMachine.State != fly.MachineStateStarted && !starting) {
			diagnostics.targetChanged = true
			stopped := inspectStoppedHealth(target, updateMachine)
			span.SetAttributes(stopped.attributes()...)
			err := fmt.Errorf("cannot verify health of machine %s at version %q: got machine %s at version %q in state %q",
				target.ID, version, updateMachine.ID, currentVersion, updateMachine.State)
			tracing.RecordErrorEvent(waitCtx, span, err)
			// The app exiting with an error is its own failure, as in smoke
			// checks, not a flyctl bug.
			if appFailed(stopped.confirmedExit(target, updateMachine, observedThrough)) {
				err = flyerr.Expected(err)
			}

			return flyerr.WithSuggestion(err, stopped.suggestion(lm.appName, target, updateMachine, observedThrough))
		}
		checkStatus := updateMachine.AllHealthChecks()
		// A partial response can omit a failing check. Wait until that check
		// reports a pass, even if the other checks are already passing.
		for _, check := range updateMachine.Checks {
			if check.Status != fly.Passing {
				unhealthy[check.Name] = true
			} else if !starting {
				delete(unhealthy, check.Name)
			}
		}
		diagnostics.observed = true
		diagnostics.total, diagnostics.passing = checkStatus.Total, checkStatus.Passing
		diagnostics.starting, diagnostics.pending = starting, len(unhealthy)
		if starting || checkStatus.Total == 0 || !checkStatus.AllPassing() || len(unhealthy) > 0 {
			// A later poll can return an older snapshot of the same version.
			for _, event := range updateMachine.Events {
				if event != nil {
					observedThrough = max(observedThrough, event.Timestamp)
				}
			}
			// A partial or starting response can look fully green while we still need to wait.
			if lm.showLogs && !checkStatus.AllPassing() && (!printedFirst || lm.io.IsInteractive()) {
				lm.logHealthCheckStatus(ctx, checkStatus)
				printedFirst = true
			}
			select {
			case <-time.After(lm.nextRetryDelay(b)):
			case <-waitCtx.Done():
			}

			continue
		}
		if lm.showLogs {
			lm.logHealthCheckStatus(ctx, checkStatus)
		}

		return nil
	}
}

func (lm *leasableMachine) WaitForEventType(ctx context.Context, eventType string, timeout time.Duration, allowInfinite bool) (*fly.MachineEvent, error) {
	waitCtx, cancel, _ := ResolveWaitTimeoutContext(ctx, timeout, allowInfinite)
	waitCtx, cancel = ctrlc.HookCancelableContext(waitCtx, cancel)
	defer cancel()
	b := &backoff.Backoff{
		Min:    500 * time.Millisecond,
		Max:    2 * time.Second,
		Factor: 2,
		Jitter: true,
	}
	if lm.showLogs {
		statuslogger.Logf(ctx, "Waiting for %s to get %s event", lm.colorize.Bold(lm.FormattedMachineId()), lm.colorize.Yellow(eventType))
	}
	for {
		updateMachine, err := lm.flapsClient.Get(waitCtx, lm.appName, lm.Machine().ID)
		switch {
		case errors.Is(waitCtx.Err(), context.Canceled):
			return nil, err
		case errors.Is(waitCtx.Err(), context.DeadlineExceeded):
			return nil, fmt.Errorf("timeout reached waiting for health checks to pass for machine %s: %w", lm.Machine().ID, err)
		case err != nil && flapsutil.IsTransientFlapsError(err):
			// Poll loop — transient Get errors are expected and should never
			// abort the wait. Sleep and try again.
			select {
			case <-time.After(lm.nextRetryDelay(b)):
			case <-waitCtx.Done():
			}

			continue
		case err != nil:
			return nil, fmt.Errorf("error getting machine %s from api: %w", lm.Machine().ID, err)
		}

		exitEvent := updateMachine.GetLatestEventOfType(eventType)
		if exitEvent != nil {
			return exitEvent, nil
		} else {
			select {
			case <-time.After(lm.nextRetryDelay(b)):
			case <-waitCtx.Done():
			}
		}
	}
}

// waits for an eventType1 type event to show up after we see a eventType2 event, and returns it
func (lm *leasableMachine) WaitForEventTypeAfterType(ctx context.Context, eventType1, eventType2 string, timeout time.Duration, allowInfinite bool) (*fly.MachineEvent, error) {
	waitCtx, cancel, _ := ResolveWaitTimeoutContext(ctx, timeout, allowInfinite)
	waitCtx, cancel = ctrlc.HookCancelableContext(waitCtx, cancel)
	defer cancel()
	b := &backoff.Backoff{
		Min:    500 * time.Millisecond,
		Max:    2 * time.Second,
		Factor: 2,
		Jitter: true,
	}
	statuslogger.Logf(ctx, "Waiting for %s to get %s event", lm.colorize.Bold(lm.FormattedMachineId()), lm.colorize.Yellow(eventType1))
	for {
		readCtx, cancelRead := context.WithTimeout(waitCtx, exitEventReadTimeout)
		updateMachine, err := lm.flapsClient.Get(readCtx, lm.appName, lm.Machine().ID)
		readTimedOut := errors.Is(readCtx.Err(), context.DeadlineExceeded)
		cancelRead()
		switch {
		case errors.Is(waitCtx.Err(), context.Canceled):
			return nil, waitCtx.Err()
		case errors.Is(waitCtx.Err(), context.DeadlineExceeded):
			return nil, fmt.Errorf("timeout waiting for %s event after %s for machine %s: %w", eventType1, eventType2, lm.Machine().ID, waitCtx.Err())
		case err != nil && (readTimedOut || flapsutil.IsTransientFlapsError(err)):
			select {
			case <-time.After(lm.nextRetryDelay(b)):
			case <-waitCtx.Done():
			}

			continue
		case err != nil:
			return nil, fmt.Errorf("error getting machine %s from api: %w", lm.Machine().ID, err)
		}
		exitEvent := updateMachine.GetLatestEventOfTypeAfterType(eventType1, eventType2)
		if exitEvent != nil {
			return exitEvent, nil
		} else {
			select {
			case <-time.After(lm.nextRetryDelay(b)):
			case <-waitCtx.Done():
			}
		}
	}
}

func (lm *leasableMachine) Machine() *fly.Machine {
	return lm.machine
}

func (lm *leasableMachine) HasLease() bool {
	return lm.leaseNonce != ""
}

// OwnsLease compares a live lease without adopting its nonce. Background
// refresh only reads the nonce between acquisition and release.
func (lm *leasableMachine) OwnsLease(nonce string) bool {
	return nonce != "" && lm.leaseNonce == nonce
}

func (lm *leasableMachine) IsDestroyed() bool {
	return lm.destroyed.Load()
}

func (lm *leasableMachine) AcquireLease(ctx context.Context, duration time.Duration) error {
	if lm.HasLease() {
		return nil
	}
	seconds := int(duration.Seconds())
	lease, err := lm.flapsClient.AcquireLease(ctx, lm.appName, lm.machine.ID, &seconds)
	if err != nil {
		return err
	}
	if lease.Status != "success" {
		return fmt.Errorf("did not acquire lease for machine %s status: %s code: %s message: %s", lm.machine.ID, lease.Status, lease.Code, lease.Message)
	}
	if lease.Data == nil {
		return fmt.Errorf("missing data from lease response for machine %s, assuming not successful", lm.machine.ID)
	}
	terminal.Debugf("got lease on machine %s: %v\n", lm.machine.ID, lease)
	lm.mu.Lock()
	lm.leaseNonce = lease.Data.Nonce
	lm.leaseExpiresAt = time.Unix(lease.Data.ExpiresAt, 0)
	lm.mu.Unlock()

	return nil
}

// VerifyLease checks that this wrapper still holds the lease on the same
// Machine version and returns the observed expiry in Unix seconds.
func (lm *leasableMachine) VerifyLease(ctx context.Context) (int64, error) {
	lease, err := lm.flapsClient.FindLease(ctx, lm.appName, lm.machine.ID)
	if err != nil {
		return 0, fmt.Errorf("could not verify lease on machine %s: %w", lm.machine.ID, err)
	}

	// Like Stop and Destroy, this runs before ReleaseLease. Background
	// refreshes never change the nonce and may be blocked on network I/O.
	if lm.IsDestroyed() || lm.leaseNonce == "" || lm.machine.Version == "" ||
		lease == nil || lease.Status != "success" || lease.Data == nil ||
		lease.Data.Nonce != lm.leaseNonce || lease.Data.Version != lm.machine.Version {
		return 0, fmt.Errorf("lease or version changed on machine %s", lm.machine.ID)
	}

	return lease.Data.ExpiresAt, ctx.Err()
}

func (lm *leasableMachine) RefreshLease(ctx context.Context, duration time.Duration) error {
	lm.mu.Lock()
	defer lm.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	seconds := int(duration.Seconds())
	refreshedLease, err := lm.flapsClient.RefreshLease(ctx, lm.appName, lm.machineID, &seconds, lm.leaseNonce)
	if err != nil {
		return err
	}
	if refreshedLease.Status != "success" {
		return fmt.Errorf("did not acquire lease for machine %s status: %s code: %s message: %s", lm.machineID, refreshedLease.Status, refreshedLease.Code, refreshedLease.Message)
	} else if refreshedLease.Data == nil {
		return fmt.Errorf("missing data from lease response for machine %s, assuming not successful", lm.machineID)
	} else if refreshedLease.Data.Nonce != lm.leaseNonce {
		return fmt.Errorf("unexpectedly received a new nonce when trying to refresh lease on machine %s", lm.machineID)
	}
	lm.leaseExpiresAt = time.Unix(refreshedLease.Data.ExpiresAt, 0)
	terminal.Debugf("got lease on machine %s: %v\n", lm.machineID, refreshedLease)

	return nil
}

func (lm *leasableMachine) StartBackgroundLeaseRefresh(ctx context.Context, leaseDuration time.Duration, delayBetween time.Duration) {
	ctx, cancel := context.WithCancelCause(ctx)
	lm.leaseRefreshCancelFunc = func() {
		cancel(fmt.Errorf("background lease refresh stopped: %w", context.Canceled))
	}
	go lm.refreshLeaseUntilCanceled(ctx, leaseDuration, delayBetween)
}

// Use the grant's remaining lifetime on the local monotonic clock. A
// missing expiry or one more than a full TTL away needs a local estimate.
func (lm *leasableMachine) leaseDeadline(ttl time.Duration) time.Time {
	lm.mu.Lock()
	expiry := lm.leaseExpiresAt
	lm.mu.Unlock()
	now := time.Now()
	left := expiry.Sub(now)
	if expiry.Unix() <= 0 || left > ttl {
		return time.Time{}
	}

	return now.Add(left)
}

func (lm *leasableMachine) refreshLeaseUntilCanceled(ctx context.Context, duration time.Duration, delayBetween time.Duration) {
	b := &backoff.Backoff{
		Min:    delayBetween - 20*time.Millisecond,
		Max:    delayBetween + 20*time.Millisecond,
		Jitter: true,
	}
	// Retry a failed refresh soon, while the lease still has time left.
	retry := &backoff.Backoff{
		Min:    leaseRefreshRetryDelay,
		Max:    delayBetween,
		Factor: 2,
	}
	// Use half the whole-second TTL sent to the API so a stalled background
	// refresh leaves time for a retry. Direct refreshes use the caller's deadline.
	ttl := duration.Truncate(time.Second)
	timeout := min(LeaseRequestTimeout, max(time.Second, ttl/2))

	// Only estimates need to account for rounding to whole Unix seconds.
	window := ttl - time.Second
	delay := lm.nextRetryDelay(b)
	renewBy := lm.leaseDeadline(ttl)
	if renewBy.IsZero() {
		// A launch lease can be shorter than the renewal TTL.
		renewBy = time.Now().Add(min(window, 3*delayBetween))
	} else {
		// Batch acquisition and setup can consume the first interval.
		// Keep one normal interval in reserve, even if we must start now.
		delay = min(delay, max(0, time.Until(renewBy)-delayBetween))
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if lm.IsDestroyed() {
			return
		}

		started := time.Now()
		refreshCtx, cancel := context.WithTimeoutCause(ctx, timeout, fmt.Errorf("refreshing machine lease: %w", context.DeadlineExceeded))
		// The loop already retries failures. Avoid a burst of HTTP retries while holding mu.
		// A deploy does this every few seconds for each Machine, so trace only the failures.
		err := lm.RefreshLease(tracing.WithFailuresOnly(fly.WithoutHTTPRetries(refreshCtx)), duration)
		cancel()
		switch {
		case err == nil:
			renewBy = lm.leaseDeadline(ttl)
			// A fresh grant cannot predate the request, even if the
			// client clock is ahead of the server's.
			if earliest := started.Add(window); renewBy.Before(earliest) {
				renewBy = earliest
			}
			retry.Reset()
			delay = lm.nextRetryDelay(b)
			// A slow success can consume most of a short grant. Only skip
			// the next wait if the request itself took a retry interval.
			if time.Until(renewBy) <= delay && time.Since(started) >= leaseRefreshRetryDelay {
				delay = 0
			}
		case ctx.Err() != nil || errors.Is(err, context.Canceled):
			return
		case strings.Contains(err.Error(), "machine not found"):
			// machine is gone, no need to refresh its lease
			return
		default:
			terminal.Warnf("error refreshing lease for machine %s: %v\n", lm.machineID, err)
			delay = lm.nextRetryDelay(retry)
			// Reserve a retry interval for the request when possible. Once
			// the minimum wait won't fit, keep the normal outage backoff.
			if left := time.Until(renewBy); left > leaseRefreshRetryDelay {
				delay = min(delay, max(leaseRefreshRetryDelay, left-leaseRefreshRetryDelay))
			}
		}
	}
}

// ReleaseLease releases the lease on this machine.
func (lm *leasableMachine) ReleaseLease(ctx context.Context) error {
	stopRefresh := lm.leaseRefreshCancelFunc
	if stopRefresh == nil {
		stopRefresh = func() {}
	}
	if lm.IsDestroyed() {
		stopRefresh()
	}

	// A refresh holds mu across its HTTP request. The server may still process
	// a canceled refresh after the release and recreate the lease, so let it
	// finish. Cancel it only if it stalls or the caller gives up.
	graceCtx, cancelGrace := context.WithTimeout(ctx, leaseRefreshGracePeriod)
	defer cancelGrace()
	disarm := context.AfterFunc(graceCtx, stopRefresh)

	lm.mu.Lock()
	defer lm.mu.Unlock()
	disarm()
	stopRefresh()

	nonce := lm.leaseNonce
	lm.leaseNonce = ""
	lm.leaseExpiresAt = time.Time{}
	if nonce == "" || lm.IsDestroyed() {
		return nil
	}

	timeout := LeaseRequestTimeout
	if errors.Is(ctx.Err(), context.Canceled) {
		ctx = context.WithoutCancel(ctx)
		timeout = 500 * time.Millisecond
		terminal.Infof("detected canceled context and allowing %s to release machine %s lease\n", timeout, lm.FormattedMachineId())
	}
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, fmt.Errorf("releasing machine lease: %w", context.DeadlineExceeded))
	defer cancel()

	return lm.flapsClient.ReleaseLease(ctx, lm.appName, lm.machine.ID, nonce)
}

func (lm *leasableMachine) GetMinIntervalAndMinGracePeriod() (time.Duration, time.Duration) {
	minInterval := 60 * time.Second
	minGracePeriod := time.Second

	for _, c := range lm.Machine().Config.Checks {
		if c.Interval != nil && c.Interval.Duration < minInterval {
			minInterval = c.Interval.Duration
		}

		if c.GracePeriod != nil && c.GracePeriod.Duration < minGracePeriod {
			minGracePeriod = c.GracePeriod.Duration
		}
	}
	for _, s := range lm.Machine().Config.Services {
		for _, c := range s.Checks {
			if c.Interval != nil && c.Interval.Duration < minInterval {
				minInterval = c.Interval.Duration
			}

			if c.GracePeriod != nil && c.GracePeriod.Duration < minGracePeriod {
				minGracePeriod = c.GracePeriod.Duration
			}
		}
	}

	return minInterval, minGracePeriod
}

func (lm *leasableMachine) GetMetadata(ctx context.Context) (map[string]string, error) {
	return lm.flapsClient.GetMetadata(ctx, lm.appName, lm.machine.ID)
}

func (lm *leasableMachine) SetMetadata(ctx context.Context, k, v string) error {
	return lm.flapsClient.SetMetadata(ctx, lm.appName, lm.machine.ID, k, v)
}
