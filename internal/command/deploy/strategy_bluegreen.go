package deploy

import (
	"context"
	"fmt"
	"maps"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"errors"

	"github.com/avast/retry-go/v4"
	"github.com/hashicorp/go-multierror"
	"github.com/oklog/ulid/v2"
	"github.com/sourcegraph/conc/pool"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/tracing"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/ctrlc"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/iostreams"
)

// TODO(ali): Use statuslogger here

// The sentinels marked StepLabel are only ever joined onto the error from the
// step they name (see Deploy), so they say where a deploy failed, not why.
var (
	ErrTagForDeletion        = flyerr.StepLabel(errors.New("failed to mark as safe for deletion"))
	ErrAborted               = flyerr.Expected(errors.New("deployment aborted by user"))
	ErrWaitTimeout           = errors.New("wait timeout")
	ErrCreateGreenMachine    = flyerr.StepLabel(errors.New("failed to create green machines"))
	ErrWaitForStartedState   = flyerr.StepLabel(errors.New("could not get all green machines into started state"))
	ErrWaitForHealthy        = flyerr.StepLabel(errors.New("could not get all green machines to be healthy"))
	ErrMarkReadyForTraffic   = flyerr.StepLabel(errors.New("failed to mark green machines as ready"))
	ErrCordonBlueMachines    = flyerr.StepLabel(errors.New("failed to cordon blue machines"))
	ErrStopBlueMachines      = flyerr.StepLabel(errors.New("failed to stop blue machines"))
	ErrWaitForStoppedState   = flyerr.StepLabel(errors.New("could not get all blue machines into stopped state"))
	ErrDestroyBlueMachines   = flyerr.StepLabel(errors.New("failed to destroy previous deployment"))
	ErrResumeCleanup         = flyerr.StepLabel(errors.New("failed to resume previous deployment cleanup"))
	ErrValidationError       = errors.New("app not in valid state for bluegreen deployments")
	ErrMultipleImageVersions = errors.New("found multiple image versions")

	safeToDestroyValue = "safe_to_destroy"

	// flyctlBGLaunchIDMetadataKey is a per-launch idempotency tag that flyctl
	// writes into the machine config's metadata before calling flaps.Launch.
	// Each intended green machine gets a unique value. When Launch fails with
	// an ambiguous transient error (like a 408 propagated from flyd via flaps),
	// the retry loop looks the machine up by this key to detect a silent
	// success and avoid creating a duplicate machine. The key is intentionally
	// namespaced under "fly_flyctl_" so it can coexist with any user metadata.
	flyctlBGLaunchIDMetadataKey = "fly_flyctl_bluegreen_launch_id"
)

type RollbackLog struct {
	// this ensures that user invoked aborts after green machines are healthy
	// doesn't cause the greeen machines to be removed. eg. if someone aborts after cordoning blue machines
	canDeleteGreenMachines bool
	disableRollback        bool
}

type pendingGreenLaunch struct {
	input *fly.LaunchMachineInput
	// A lookup may return a Machine just as the request is canceled.
	observed *fly.Machine
}

type blueGreen struct {
	restartOnly         bool
	launchMu            sync.Mutex
	pendingLaunches     map[string]pendingGreenLaunch
	unsafeLaunches      []error
	greenMachines       machineUpdateEntries
	blueMachines        machineUpdateEntries
	flaps               flapsutil.FlapsClient
	io                  *iostreams.IOStreams
	colorize            *iostreams.ColorScheme
	clearLinesAbove     func(count int)
	timeout             time.Duration
	defaultWait         bool
	stopSignal          string
	aborted             chan struct{}
	healthLock          sync.RWMutex
	stateLock           sync.RWMutex
	ctrlcHook           ctrlc.Handle
	appConfig           *appconfig.Config
	hangingBlueMachines []string
	timestamp           string
	maxConcurrent       int
	app                 *flaps.App

	rollbackLog RollbackLog

	waitBeforeStop   time.Duration
	waitBeforeCordon time.Duration

	uncordonRetryAttempts uint
	uncordonRetryDelay    time.Duration

	// tagRetryAttempts / tagRetryDelay control the back-off used when
	// TagBlueMachinesAsSafeForDeletion writes the "safe_to_destroy" metadata
	// tag on blue machines. Flaps' metadata endpoint can return transient 408
	// (context.DeadlineExceeded talking to flyd) and we don't want a single
	// transient failure to strand blue and green versions serving traffic
	// side-by-side (see: the checkpointing step in Deploy).
	tagRetryAttempts uint
	tagRetryDelay    time.Duration

	// Bound retries of rejected launches and lookups after ambiguous launches.
	launchRetryAttempts uint
	launchRetryDelay    time.Duration
	launchLookupDelay   time.Duration
	launchTimedOut      atomic.Bool
	extendedLaunchWait  atomic.Bool

	// imageRefRetryAttempts / imageRefRetryDelay control the back-off used when
	// DetectMultipleImageVersions re-fetches a machine whose ImageRef came back
	// empty from the list API (e.g. due to a transient API error).
	imageRefRetryAttempts uint
	imageRefRetryDelay    time.Duration

	// teardownRetryAttempts / teardownRetryDelay control the back-off used when
	// CordonBlueMachines / StopBlueMachines / DestroyBlueMachines hit transient
	// flaps errors. A missing stop response is handled separately.
	teardownRetryAttempts uint
	teardownRetryDelay    time.Duration

	// Reset for each teardown, including cleanup resumed from an earlier deploy.
	stopErrors   map[string]error
	stopDeadline time.Time

	// hostStatusTimeout bounds each re-read of a blue Machine's host status
	// before teardown.
	hostStatusTimeout time.Duration
}

// hostIsOk reports whether the machine's host is confirmed healthy. Anything
// else — "unreachable", "unknown", or unset — means the host cannot be
// trusted to respond: such machines are excluded from image verification and
// from the cordon/stop stages, and are force-destroyed instead.
func hostIsOk(m *fly.Machine) bool {
	return m.HostStatus == fly.HostStatusOk
}

// machineHasConfiguredChecks returns true if the machine config has any health
// checks defined — either at the top-level or inside a service. This is
// intentionally based on the *configuration*, not on the runtime Machine.Checks
// status field, which is empty for freshly-launched machines.
func machineHasConfiguredChecks(cfg *fly.MachineConfig) bool {
	if len(cfg.Checks) > 0 {
		return true
	}
	for _, svc := range cfg.Services {
		if len(svc.Checks) > 0 {
			return true
		}
	}

	return false
}

func BlueGreenStrategy(md *machineDeployment, blueMachines []*machineUpdateEntry) *blueGreen {
	bg := &blueGreen{
		restartOnly:         md.restartOnly,
		greenMachines:       machineUpdateEntries{},
		blueMachines:        blueMachines,
		flaps:               md.flapsClient,
		appConfig:           md.appConfig,
		timeout:             md.waitTimeout,
		defaultWait:         md.defaultWait,
		stopSignal:          md.stopSignal,
		io:                  md.io,
		colorize:            md.colorize,
		clearLinesAbove:     md.logClearLinesAbove,
		aborted:             make(chan struct{}),
		healthLock:          sync.RWMutex{},
		stateLock:           sync.RWMutex{},
		hangingBlueMachines: []string{},
		timestamp:           fmt.Sprintf("%d", time.Now().Unix()),
		maxConcurrent:       md.maxConcurrent,
		app:                 md.app,
		rollbackLog:         RollbackLog{canDeleteGreenMachines: true, disableRollback: false},
	}

	bg.initialize()

	return bg
}

func (bg *blueGreen) initialize() {
	// Hook into Ctrl+C so that we can rollback the deployment when it's aborted.
	ctrlc.ClearHandlers()
	bg.ctrlcHook = ctrlc.Hook(sync.OnceFunc(func() {
		close(bg.aborted)
	}))

	bg.waitBeforeStop = 10 * time.Second
	bg.waitBeforeCordon = 10 * time.Second

	bg.uncordonRetryAttempts = 5
	bg.uncordonRetryDelay = 500 * time.Millisecond

	bg.tagRetryAttempts = 5
	bg.tagRetryDelay = 500 * time.Millisecond

	bg.launchRetryAttempts = 3
	bg.launchRetryDelay = 500 * time.Millisecond
	bg.launchLookupDelay = 500 * time.Millisecond

	bg.imageRefRetryAttempts = 3
	bg.imageRefRetryDelay = 1 * time.Second

	bg.teardownRetryAttempts = 5
	bg.teardownRetryDelay = 500 * time.Millisecond

	bg.hostStatusTimeout = 10 * time.Second
}

func (bg *blueGreen) isAborted() bool {
	select {
	case <-bg.aborted:
		return true
	default:
		return false
	}
}

func (bg *blueGreen) sleepAbortable(d time.Duration) bool {
	select {
	case <-time.After(d):
		return false
	case <-bg.aborted:
		return true
	}
}

// forceStartRepresentatives returns the set of blue-machine indices whose
// green replacements must be launched with SkipLaunch=false so that each
// process group with configured health checks has at least one machine that
// starts and can be health-verified.
//
// Rule: for each process group with any configured health check, ensure a
// representative will start. Machines whose blue counterpart is already going
// to start naturally (SkipLaunch=false — e.g. it was running when the deploy
// began) satisfy the invariant for free. If no machine in the group would
// naturally start (e.g. auto_stop_machines turned them all off), promote the
// first machine in the group.
//
// Machines outside the returned set inherit their blue's SkipLaunch value,
// so a stopped blue produces a stopped green — mirroring the app's
// pre-deploy state rather than unnecessarily waking up idle workers.
func (bg *blueGreen) forceStartRepresentatives() map[int]bool {
	groupHasChecks := map[string]bool{}
	groupWillStart := map[string]bool{}
	groupFirstStopped := map[string]int{} // process group -> lowest index of a machine that would stay stopped

	for i, mach := range bg.blueMachines {
		cfg := mach.launchInput.Config
		pg := cfg.ProcessGroup()

		if machineHasConfiguredChecks(cfg) {
			groupHasChecks[pg] = true
		}
		if !mach.launchInput.SkipLaunch {
			groupWillStart[pg] = true
		} else if _, seen := groupFirstStopped[pg]; !seen {
			groupFirstStopped[pg] = i
		}
	}

	forceStart := map[int]bool{}
	for pg := range groupHasChecks {
		if groupWillStart[pg] {
			continue
		}
		if idx, ok := groupFirstStopped[pg]; ok {
			forceStart[idx] = true
		}
	}

	return forceStart
}

func (bg *blueGreen) launchTimeout() time.Duration {
	if bg.timeout > 0 {
		return bg.timeout
	}
	return DefaultWaitTimeout
}

func (bg *blueGreen) CreateGreenMachines(ctx context.Context) error {
	ctx, span := tracing.GetTracer().Start(ctx, "green_machines_create")
	defer span.End()

	// Interrupt in-flight requests too. Keep the caller's context live for rollback.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		select {
		case <-bg.aborted:
			cancel(ErrAborted)
		case <-ctx.Done():
		}
	}()

	// Limit launch concurrency to a third of the machines to launch.
	// It helps workaround a resource allocation race when multiple machines
	// are created at the same time.
	createConcurrency := int(math.Max(1, math.Min(
		math.Ceil(float64(len(bg.blueMachines))/3),
		float64(bg.maxConcurrent),
	)))

	// Decide upfront which green machines must be force-started so each
	// process group with health checks has at least one machine to poll.
	// Everything else inherits SkipLaunch from its blue counterpart.
	forceStart := bg.forceStartRepresentatives()

	p := pool.New().
		WithErrors().
		WithFirstError().
		WithMaxGoroutines(createConcurrency)
	for i, mach := range bg.blueMachines {
		p.Go(func() error {
			if bg.isAborted() {
				return ErrAborted
			}

			launchInput := mach.launchInput
			launchInput.SkipServiceRegistration = true
			if forceStart[i] {
				launchInput.SkipLaunch = false
			}
			launchInput.Config.Metadata[fly.MachineConfigMetadataKeyFlyctlBGTag] = bg.timestamp
			// Recover this specific green Machine if the launch response is lost.
			launchID := ulid.Make().String()
			launchInput.Config.Metadata[flyctlBGLaunchIDMetadataKey] = launchID

			newMachineRaw, err := bg.launchGreenMachineWithRetry(ctx, launchInput, launchID)
			if err != nil {
				tracing.RecordError(ctx, span, err, "failed to launch machine")

				return withMachineLimitAdvice(err, bluegreenLimitHint)
			}

			greenMachine := machine.NewLeasableMachine(bg.flaps, bg.io, bg.app.Name, newMachineRaw, true)
			releaseCtx, cancel := context.WithTimeout(ctx, bg.launchTimeout())
			defer cancel()
			defer releaseLease(releaseCtx, greenMachine)

			bg.launchMu.Lock()
			defer bg.launchMu.Unlock()

			bg.greenMachines = append(bg.greenMachines, &machineUpdateEntry{leasableMachine: greenMachine, launchInput: launchInput})

			fmt.Fprintf(bg.io.ErrOut, "  Created machine %s\n", bg.colorize.Bold(greenMachine.FormattedMachineId()))

			return nil
		})
	}

	if err := p.Wait(); err != nil {
		return err
	}

	return nil
}

func (bg *blueGreen) renderMachineStates(state map[string]string) func() {
	firstRun := true

	previousView := map[string]string{}

	return func() {
		currentView := map[string]string{}
		rows := []string{}
		bg.stateLock.RLock()
		for id, status := range state {
			currentView[id] = status
			rows = append(rows, fmt.Sprintf("  Machine %s - %s", bg.colorize.Bold(id), bg.colorize.Green(status)))
		}
		bg.stateLock.RUnlock()

		if !firstRun && bg.changeDetected(currentView, previousView) {
			bg.clearLinesAbove(len(rows))
		}

		sort.Strings(rows)

		if bg.changeDetected(currentView, previousView) {
			fmt.Fprintf(bg.io.ErrOut, "%s\n", strings.Join(rows, "\n"))
			previousView = currentView
		}

		firstRun = false
	}
}

func (bg *blueGreen) notStartedCount(stateMap map[string]string) int {
	started := 0
	bg.stateLock.RLock()
	defer bg.stateLock.RUnlock()
	for _, v := range stateMap {
		if v == "started" {
			started += 1
		}
	}

	return len(stateMap) - started
}

func blueGreenWaitOutcome(err error) string {
	var workerTimeout machine.WaitTimeoutErr
	switch {
	case err == nil:
		return "complete"
	case errors.Is(err, ErrAborted):
		return "aborted"
	case errors.Is(err, ErrWaitTimeout), errors.As(err, &workerTimeout):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	default:
		return "error"
	}
}

// Pending includes unconsumed results and waits interrupted by cancellation or timeout.
func recordBlueGreenWait(span trace.Span, timeout time.Duration, skipped, pending, failed int, outcome string) {
	span.SetAttributes(
		attribute.String("bluegreen.wait.outcome", outcome),
		attribute.Int64("bluegreen.wait.timeout_ms", timeout.Milliseconds()),
		attribute.Int("bluegreen.wait.skipped", skipped),
		attribute.Int("bluegreen.wait.pending", pending),
		attribute.Int("bluegreen.wait.failed", failed),
	)
}

func (bg *blueGreen) WaitForGreenMachinesToBeStarted(ctx context.Context) (retErr error) {
	ctx, span := tracing.GetTracer().Start(ctx, "green_machines_start_wait")
	defer span.End()

	wait := time.NewTicker(bg.timeout)
	machineIDToState := map[string]string{}
	for _, gm := range bg.greenMachines.machines() {
		machineIDToState[gm.FormattedMachineId()] = "created"
	}

	render := bg.renderMachineStates(machineIDToState)
	errChan := make(chan error)
	skipped := 0
	defer func() {
		if span.IsRecording() {
			// A worker may report its own timeout before the coordinator observes the ticker.
			outcome := blueGreenWaitOutcome(retErr)
			failed := 0
			if outcome == "error" {
				failed = 1
			}
			pending := bg.notStartedCount(machineIDToState) - failed
			recordBlueGreenWait(span, bg.timeout, skipped, pending, failed, outcome)
		}
	}()

	for _, gm := range bg.greenMachines {
		id := gm.leasableMachine.FormattedMachineId()

		if gm.launchInput.SkipLaunch {
			skipped++
			bg.stateLock.Lock()
			machineIDToState[id] = "started"
			bg.stateLock.Unlock()

			continue
		}

		go func(lm machine.LeasableMachine) {
			err := machine.WaitForStartOrStop(ctx, bg.app.Name, lm.Machine(), "start", bg.timeout)
			if err != nil {
				errChan <- err

				return
			}

			bg.stateLock.Lock()
			machineIDToState[id] = "started"
			bg.stateLock.Unlock()
		}(gm.leasableMachine)
	}

	for {
		if bg.notStartedCount(machineIDToState) == 0 {
			render()

			return nil
		}

		if bg.isAborted() {
			return ErrAborted
		}

		select {
		case <-wait.C:
			return ErrWaitTimeout
		case err := <-errChan:
			return err
		default:
			time.Sleep(90 * time.Millisecond)
			render()
		}
	}
}

func (bg *blueGreen) changeDetected(a, b map[string]string) bool {
	for key := range a {
		if a[key] != b[key] {
			return true
		}
	}

	return false
}

func (bg *blueGreen) renderMachineHealthchecks(state map[string]*fly.HealthCheckStatus) func() {
	firstRun := true

	previousView := map[string]string{}

	return func() {
		currentView := map[string]string{}
		rows := []string{}
		bg.healthLock.RLock()
		for id, value := range state {
			status := "unchecked"
			if value.Total != 0 {
				status = fmt.Sprintf("%d/%d passing", value.Passing, value.Total)
			}

			currentView[id] = status
			rows = append(rows, fmt.Sprintf("  Machine %s - %s", bg.colorize.Bold(id), bg.colorize.Green(status)))
		}
		bg.healthLock.RUnlock()

		if !firstRun && bg.changeDetected(currentView, previousView) {
			bg.clearLinesAbove(len(rows))
		}

		sort.Strings(rows)

		if bg.changeDetected(currentView, previousView) {
			fmt.Fprintf(bg.io.ErrOut, "%s\n", strings.Join(rows, "\n"))
			previousView = currentView
		}

		firstRun = false
	}
}

// Protected by healthLock. A normal poll can finish its worker with less
// evidence than we need to move the whole deployment forward early.
type greenHealthResults struct {
	checks         map[string]*fly.HealthCheckStatus
	earlyUntil     map[string]time.Time
	unverifiedPass bool
}

func (bg *blueGreen) allMachinesHealthy(results *greenHealthResults) bool {
	bg.healthLock.RLock()
	defer bg.healthLock.RUnlock()
	for _, until := range results.earlyUntil {
		if results.unverifiedPass || !time.Now().Before(until) {
			return false
		}
	}
	for _, status := range results.checks {
		if status.Total == 0 || !status.AllPassing() {
			return false
		}
	}

	return true
}

func (bg *blueGreen) WaitForGreenMachinesToBeHealthy(ctx context.Context) (waitErr error) {
	ctx, span := tracing.GetTracer().Start(ctx, "green_machines_health_wait")
	defer span.End()
	diagnostics := &blueGreenHealthDiagnostics{statuses: map[string]*fly.HealthCheckStatus{}}

	waitCtx, cancel := context.WithTimeoutCause(ctx, bg.timeout, fmt.Errorf("waiting for green machine health: %w", context.DeadlineExceeded))
	defer cancel()
	// Snapshot outstanding reads before cleanup cancels the remaining workers.
	defer func() { diagnostics.record(ctx, span, waitErr) }()
	defer func() { tracing.RecordCancellation(waitCtx, span) }()

	// Keep the lookup cause if the health deadline expires before the retry.
	missing := make(map[string]error) // protected by healthLock

	results := &greenHealthResults{
		checks:     make(map[string]*fly.HealthCheckStatus),
		earlyUntil: make(map[string]time.Time),
	}
	errChan := make(chan error, len(bg.greenMachines))
	render := bg.renderMachineHealthchecks(results.checks)

	for _, gm := range bg.greenMachines {
		if gm.launchInput.SkipLaunch {
			diagnostics.skipped++
			results.checks[gm.leasableMachine.FormattedMachineId()] = &fly.HealthCheckStatus{Total: 1, Passing: 1}

			continue
		}

		// in some cases, not all processes have healthchecks setup
		// eg. processes that run background workers, etc.
		// there's no point checking for health, a started state is enough
		if !machineHasConfiguredChecks(gm.launchInput.Config) {
			diagnostics.skipped++
			continue
		}

		results.checks[gm.leasableMachine.FormattedMachineId()] = &fly.HealthCheckStatus{}
		diagnostics.statuses[gm.leasableMachine.FormattedMachineId()] = nil
	}

	for _, gm := range bg.greenMachines {
		if gm.launchInput.SkipLaunch {
			continue
		}

		// in some cases, not all processes have healthchecks setup
		// eg. processes that run background workers, etc.
		// there's no point checking for health, a started state is enough
		if !machineHasConfiguredChecks(gm.launchInput.Config) {
			continue
		}

		go func(gm *machineUpdateEntry) {
			m := gm.leasableMachine
			id := m.Machine().ID
			interval, delay := m.GetMinIntervalAndMinGracePeriod()
			checks := configuredGreenChecks(gm.launchInput.Config)
			grace := delay
			diagnostics.graceStarted(grace)
			// Only this deployment's newly created greens get extra reads on 404.
			const maxNotFoundRetries = 2
			notFoundRetries := maxNotFoundRetries
			for firstPoll := true; ; firstPoll = false {
				select {
				case <-waitCtx.Done():
					return
				case <-time.After(delay):
				}
				if firstPoll {
					diagnostics.graceFinished(grace)
				}
				if waitCtx.Err() != nil {
					return
				}

				diagnostics.pollStarted()
				updateMachine, err := bg.flaps.Get(waitCtx, bg.app.Name, id)
				// Keep reads interrupted by the wait outstanding in the snapshot,
				// whichever goroutine observes cancellation first.
				if waitCtx.Err() != nil {
					return
				}
				diagnostics.pollFinished(err)
				delay = interval
				switch {
				case errors.Is(err, flaps.ErrFlapsNotFound):
					err = fmt.Errorf("green Machine %s not found during health check: %w", id, err)
					bg.healthLock.Lock()
					missing[id] = err
					bg.healthLock.Unlock()
					if notFoundRetries == 0 {
						errChan <- err
						return
					}
					notFoundRetries--
					delay = 500 * time.Millisecond

					continue
				case flapsutil.IsTransientFlapsError(err):
					diagnostics.retried()
					continue
				case err != nil:
					errChan <- err
					return
				}

				// A successful GET clears the miss even if a history read times out.
				if notFoundRetries < maxNotFoundRetries {
					bg.healthLock.Lock()
					delete(missing, id)
					bg.healthLock.Unlock()
				}
				next := time.Now().Add(interval)
				status, verified := checks.status(m.Machine(), updateMachine, func() []*fly.MachineEvent {
					return bg.greenHistory(waitCtx, updateMachine, diagnostics)
				})
				if waitCtx.Err() != nil {
					return
				}
				passing := status.Total > 0 && status.AllPassing()
				key := m.FormattedMachineId()
				diagnostics.observeChecks(key, status)
				bg.healthLock.Lock()
				delete(results.earlyUntil, key)
				results.checks[key] = status
				results.unverifiedPass = results.unverifiedPass || (passing && !verified)
				bg.healthLock.Unlock()

				if passing {
					return
				}

				// Allow one second to wait and one to read, without moving the next
				// regular poll. Keep that poll if other greens still aren't ready.
				if firstPoll && len(updateMachine.Checks) == 0 && interval > 2*time.Second {
					if early := bg.recheckGreenHealth(waitCtx, m.Machine(), &checks, diagnostics); early != nil {
						diagnostics.observeChecks(key, early)
						bg.healthLock.Lock()
						results.checks[key] = early
						results.earlyUntil[key] = next
						bg.healthLock.Unlock()
					}
				}
				delay = time.Until(next)
			}
		}(gm)
	}

	tick := time.NewTicker(90 * time.Millisecond)
	defer tick.Stop()
	for {
		waitErr := waitCtx.Err()
		if waitErr == context.Canceled {
			return waitErr
		}
		if ctx.Err() == nil && bg.allMachinesHealthy(results) {
			render()
			return nil
		}
		if waitErr != nil {
			if ctx.Err() == nil {
				waitErr = ErrWaitTimeout
			}
			bg.healthLock.RLock()
			defer bg.healthLock.RUnlock()
			for _, err := range missing {
				waitErr = errors.Join(waitErr, err)
			}

			return waitErr
		}

		select {
		case <-bg.aborted:
			return ErrAborted
		case err := <-errChan:
			return err
		case <-waitCtx.Done():
		case <-tick.C:
			render()
		}
	}
}

// Green launch leases are released as each create finishes. A sibling's
// delayed launch can leave time for another deploy to change this Machine.
func (bg *blueGreen) verifyGreen(ctx context.Context, entry *machineUpdateEntry) error {
	want := entry.leasableMachine.Machine()
	current, err := bg.flaps.Get(ctx, bg.app.Name, want.ID)
	if err != nil {
		return fmt.Errorf("could not verify green machine %s: %w", want.ID, err)
	}
	launchID := entry.launchInput.Config.Metadata[flyctlBGLaunchIDMetadataKey]
	if current == nil || current.ID != want.ID || !current.IsActive() || current.State == fly.MachineStateArchived || current.Config == nil ||
		want.Version == "" || current.Version != want.Version || !want.Cordoned || !current.Cordoned ||
		launchID == "" || current.Config.Metadata[flyctlBGLaunchIDMetadataKey] != launchID ||
		current.Config.Metadata[fly.MachineConfigMetadataKeyFlyctlBGTag] != bg.timestamp {
		return fmt.Errorf("green machine %s changed during deployment", want.ID)
	}

	return ctx.Err()
}

func (bg *blueGreen) MarkGreenMachinesAsReadyForTraffic(ctx context.Context) error {
	ctx, span := tracing.GetTracer().Start(ctx, "mark_green_machines_for_traffic")
	defer span.End()

	// The extra launch lookups can outlast the original blue leases.
	// A failed background refresh only warns. Check every blue before
	// putting any green in service, without acquiring or renewing a lease.
	if bg.extendedLaunchWait.Load() {
		checkCtx, cancel := context.WithTimeout(ctx, min(bg.timeout, time.Minute))
		defer cancel()
		checks := pool.New().WithMaxGoroutines(bg.maxConcurrent).WithContext(checkCtx).WithFailFast()
		for _, green := range bg.greenMachines {
			checks.Go(func(ctx context.Context) error {
				if bg.isAborted() {
					return ErrAborted
				}

				return bg.verifyGreen(ctx, green)
			})
		}
		expires := make([]int64, len(bg.blueMachines))
		for i, blue := range bg.blueMachines {
			checks.Go(func(ctx context.Context) error {
				if bg.isAborted() {
					return ErrAborted
				}
				var err error
				expires[i], err = blue.leasableMachine.VerifyLease(ctx)

				return err
			})
		}
		if err := checks.Wait(); err != nil {
			return err
		}
		// An early lease read may have expired while the others were pending.
		for i, expiry := range expires {
			if expiry <= time.Now().Unix() {
				return fmt.Errorf("could not confirm a current lease on machine %s", bg.blueMachines[i].leasableMachine.Machine().ID)
			}
		}
	}

	p := pool.New().
		WithErrors().
		WithFirstError().
		WithMaxGoroutines(bg.maxConcurrent)
	for _, gm := range bg.greenMachines.machines() {
		p.Go(func() error {
			if bg.isAborted() {
				return ErrAborted
			}
			err := retry.Do(
				func() error {
					return bg.flaps.Uncordon(ctx, bg.app.Name, gm.Machine().ID, "")
				},
				retry.Context(ctx),
				retry.Attempts(bg.uncordonRetryAttempts),
				retry.Delay(bg.uncordonRetryDelay),
				retry.MaxDelay(30*time.Second),
				retry.DelayType(retry.BackOffDelay),
				retry.OnRetry(func(n uint, err error) {
					fmt.Fprintf(bg.io.ErrOut, "  Retrying uncordon for machine %s (attempt %d/%d): %v\n",
						bg.colorize.Bold(gm.FormattedMachineId()), n+2, bg.uncordonRetryAttempts, err)
				}),
			)
			if err != nil {
				return err
			}

			if bg.launchTimedOut.Load() {
				// Rollback can still run if another uncordon fails.
				gm.Machine().Cordoned = false
			}
			fmt.Fprintf(bg.io.ErrOut, "  Machine %s now ready\n", bg.colorize.Bold(gm.FormattedMachineId()))

			return nil
		})
	}

	return p.Wait()
}

func (bg *blueGreen) CordonBlueMachines(ctx context.Context) error {
	ctx, span := tracing.GetTracer().Start(ctx, "cordon_blue_machines")
	defer span.End()

	p := pool.New().
		WithErrors().
		WithFirstError().
		WithMaxGoroutines(bg.maxConcurrent)
	for _, gm := range bg.blueMachines {
		// A machine on a non-ok host can't respond to a cordon; it gets
		// force-destroyed at the end of the deployment instead.
		if !hostIsOk(gm.leasableMachine.Machine()) {
			continue
		}
		p.Go(func() error {
			if bg.isAborted() {
				return ErrAborted
			}
			// Cordon is idempotent: writing cordon=true twice is a no-op, so
			// we can retry transient failures freely. Without retries a single
			// 408 leaves the machine uncordoned, which prolongs the window
			// where blue is still taking traffic after green went ready.
			err := retry.Do(
				func() error { return bg.writeBlue(ctx, gm, gm.leasableMachine.Cordon) },
				retry.Context(ctx),
				retry.Attempts(bg.teardownRetryAttempts),
				retry.Delay(bg.teardownRetryDelay),
				retry.MaxDelay(10*time.Second),
				retry.DelayType(retry.BackOffDelay),
				retry.RetryIf(retryBlueWrite),
				retry.LastErrorOnly(true),
				retry.OnRetry(func(n uint, err error) {
					fmt.Fprintf(bg.io.ErrOut, "  Retrying cordon for machine %s (attempt %d/%d): %v\n",
						bg.colorize.Bold(gm.leasableMachine.FormattedMachineId()), n+2, bg.teardownRetryAttempts, err)
				}),
			)
			if err != nil {
				// Non-fatal: the machine will still be stopped and destroyed
				// below. Warn the user so they can correlate an unusually long
				// "two versions live" window with a flaps hiccup.
				tracing.RecordError(ctx, span, err, "failed to cordon blue machine")
				fmt.Fprintf(bg.io.ErrOut, "  [warn] Failed to cordon machine %s after %d attempts: %v\n",
					bg.colorize.Bold(gm.leasableMachine.FormattedMachineId()), bg.teardownRetryAttempts, err)

				return nil
			}

			fmt.Fprintf(bg.io.ErrOut, "  Machine %s cordoned\n", bg.colorize.Bold(gm.leasableMachine.FormattedMachineId()))

			return nil
		})
	}

	return p.Wait()
}

func (bg *blueGreen) StopBlueMachines(ctx context.Context) error {
	ctx, span := tracing.GetTracer().Start(ctx, "stop_blue_machines")
	defer span.End()

	bg.stopErrors = make(map[string]error)
	var mu sync.Mutex
	p := pool.New().
		WithErrors().
		WithFirstError().
		WithMaxGoroutines(bg.maxConcurrent)
	for _, gm := range bg.blueMachines {
		// A machine on a non-ok host can't react to a stop signal; it gets
		// force-destroyed at the end of the deployment instead.
		if !hostIsOk(gm.leasableMachine.Machine()) {
			continue
		}
		p.Go(func() error {
			if bg.isAborted() {
				return ErrAborted
			}
			// Do not replay a POST with no response. The generic network
			// substring check can even match "eof" in the app's URL.
			lm := gm.leasableMachine
			attempts := 0
			var miss error
			err := retry.Do(
				func() error {
					attempts++
					return bg.writeBlue(fly.WithoutHTTPRetries(ctx), gm, func(ctx context.Context) error {
						return lm.Stop(ctx, bg.stopSignal)
					})
				},
				retry.Context(ctx),
				retry.Attempts(bg.teardownRetryAttempts),
				retry.Delay(bg.teardownRetryDelay),
				retry.MaxDelay(10*time.Second),
				retry.DelayType(retry.BackOffDelay),
				retry.RetryIf(func(err error) bool {
					var response *flaps.FlapsError
					if miss != nil || !retry.IsRecoverable(err) || !errors.As(err, &response) || response.ResponseStatusCode == 0 {
						return false
					}
					if response.ResponseStatusCode == http.StatusNotFound {
						if attempts != 1 || !lm.HasLease() || lm.Machine().State != fly.MachineStateStarted {
							return false
						}
						miss = err

						return true
					}

					return flapsutil.IsTransientFlapsError(err)
				}),
				retry.LastErrorOnly(true),
				retry.OnRetry(func(n uint, err error) {
					fmt.Fprintf(bg.io.ErrOut, "  Retrying stop for machine %s (attempt %d/%d): %v\n",
						bg.colorize.Bold(lm.FormattedMachineId()), n+2, bg.teardownRetryAttempts, err)
				}),
			)
			if err != nil {
				id := lm.Machine().ID
				tracing.RecordError(ctx, span, err, "failed to stop blue machine")
				if miss != nil && attempts > 1 {
					err = fmt.Errorf("%w (stop retry: %w)", miss, err)
				}
				cause := fmt.Errorf("failed to stop machine %s: %w", id, err)
				mu.Lock()
				bg.stopErrors[id] = cause
				mu.Unlock()
				if bg.isAborted() {
					return ErrAborted
				}
				fmt.Fprintf(bg.io.ErrOut, "  [warn] %v\n  Inspect with: fly machine status -a %s %s\n", cause, bg.app.Name, id)
			}

			return nil
		})
	}

	if err := p.Wait(); err != nil {
		return withUnconfirmedStops(err, bg.stopErrors)
	}

	return nil
}

// The tag, cordon and stop phases run in order, with one worker per entry.
// Once a lookup misses, the ID alone cannot identify the original run.
func (bg *blueGreen) writeBlue(ctx context.Context, entry *machineUpdateEntry, write func(context.Context) error) error {
	if entry.blueLookupErr != nil {
		lm := entry.leasableMachine
		if !hostIsOk(lm.Machine()) {
			return retry.Unrecoverable(errors.New("cannot verify the original host"))
		}

		return bg.verifiedBlueWrite(ctx, lm, sameListedBlueRun, write)
	}
	err := write(ctx)
	if isFlapsNotFound(err) {
		entry.blueLookupErr = err
	}

	return err
}

func retryBlueWrite(err error) bool {
	return retry.IsRecoverable(err) && (isFlapsNotFound(err) || flapsutil.IsTransientFlapsError(err))
}

// Recheck after any backoff. A failed read is not a failed write and must
// never itself authorize a retry.
func (bg *blueGreen) verifiedBlueWrite(ctx context.Context, lm machine.LeasableMachine, check func(*fly.Machine, *fly.Machine) bool, write func(context.Context) error) error {
	if !lm.HasLease() {
		return retry.Unrecoverable(errors.New("cannot verify the original machine and lease"))
	}
	ctx, cancel := context.WithCancel(fly.WithoutHTTPRetries(ctx))
	defer cancel()
	go bg.cancelOnAbort(ctx, cancel)
	expires, err := bg.verifyBlueState(ctx, lm, check)
	if bg.isAborted() {
		return retry.Unrecoverable(ErrAborted)
	}
	if err != nil {
		return retry.Unrecoverable(fmt.Errorf("could not verify machine %s: %w", lm.Machine().ID, err))
	}
	// An expired nonce does not prevent a write. Leave a second of margin.
	bounded, done := context.WithDeadline(ctx, expires.Add(-time.Second))
	defer done()
	if err := bounded.Err(); err != nil {
		return retry.Unrecoverable(err)
	}

	err = write(bounded)
	if err != nil && bg.isAborted() {
		return retry.Unrecoverable(errors.Join(ErrAborted, err))
	}

	return err
}

func withUnconfirmedStops(err error, pending map[string]error) error {
	for _, cause := range pending {
		err = errors.Join(err, cause)
	}

	return err
}

// Older responses use instance_id for the version. Never accept a
// conflicting pair as evidence for cleanup.
func blueStopVersion(m *fly.Machine) string {
	if m.Version == "" {
		return m.InstanceID
	}
	if m.InstanceID != "" && m.InstanceID != m.Version {
		return ""
	}

	return m.Version
}

// The API can return an exit directly or inside a monitor event.
// Conflicting payloads and scheduled restarts both preclude cleanup.
func blueExit(req *fly.MachineRequest) (*fly.MachineExitEvent, bool) {
	if req == nil {
		return nil, true
	}
	exit := req.ExitEvent
	if monitor := req.MonitorEvent; monitor != nil && monitor.ExitEvent != nil {
		if exit != nil {
			return nil, false
		}
		exit = monitor.ExitEvent
	}

	return exit, exit == nil || !exit.Restarting
}

func sameBlueVersion(want, current *fly.Machine) bool {
	version := blueStopVersion(want)

	return current != nil && want.ID != "" && current.ID == want.ID && version != "" && blueStopVersion(current) == version
}

// Unreachable hosts return a Machine snapshot without event history.
func sameUnreachableBlue(want, current *fly.Machine) bool {
	return sameBlueVersion(want, current) && want.HostStatus == fly.HostStatusUnreachable &&
		current.HostStatus == fly.HostStatusUnreachable && sameListedBlueState(want, current)
}

func sameListedBlueState(want, current *fly.Machine) bool {
	switch want.State {
	case fly.MachineStateStarted, fly.MachineStateStopped, fly.MachineStateSuspended:
		return current.State == want.State
	}

	return false
}

func sameListedBlueRun(want, current *fly.Machine) bool {
	return sameBlueRun(want, current) && sameListedBlueState(want, current)
}

func stoppedBlueRun(want, current *fly.Machine) bool {
	return sameBlueRun(want, current) && current.State == fly.MachineStateStopped
}

// An already stopped Machine normally records no new event on stop. Check
// the listed history since tag and cordon can push its stop out of the GET.
func listedBlueStop(listed, fresh []*fly.MachineEvent) bool {
	state := fly.MachineStateStopped
	for i, event := range listed {
		if event == nil || event.ID == "" || event.Status != state {
			return false
		}
		// Use older history only where the two snapshots agree.
		if i < len(fresh) {
			now := fresh[i]
			if now == nil || now.ID != event.ID || now.Type != event.Type || now.Status != state {
				return false
			}
			if _, ok := blueExit(now.Request); !ok {
				return false
			}
		}
		switch event.Type {
		case "metadata_update", "cordon", "uncordon":
			continue
		case "update":
			return state == fly.MachineStateStopped && event.Source == "flyd"
		case "exit", "crash":
			if _, ok := blueExit(event.Request); !ok || state != fly.MachineStateStopped {
				return false
			}
			// A requested exit can also be part of a restart.
			state = "stopping"
		case "stop":
			return true
		default:
			return false
		}
	}

	return false
}

// A version can restart. Require the original event in the newest-first
// history. Tagging and cordoning preserve state. A natural exit without a
// stop can still be followed by an automatic restart.
func sameBlueRun(want, current *fly.Machine) bool {
	if !sameBlueVersion(want, current) || !hostIsOk(current) ||
		len(want.Events) == 0 || want.Events[0] == nil || want.Events[0].ID == "" ||
		len(current.Events) == 0 || current.Events[0] == nil || current.Events[0].Status != current.State {
		return false
	}
	// Even the listed Machine can be stopped during restart backoff.
	var sawStop, sawExit bool
	for i, event := range current.Events {
		if event == nil || event.ID == "" {
			return false
		}
		unchanged := !sawStop && !sawExit
		switch event.Type {
		case "stop":
			if event.Status != "stopping" && event.Status != fly.MachineStateStopped {
				return false
			}
			sawStop = true
		case "exit", "crash":
			// An exit must be the last transition of this run.
			exit, ok := blueExit(event.Request)
			if !ok || sawExit || sawStop || event.Status != fly.MachineStateStopped {
				return false
			}
			sawExit = true
			// A restart in progress can also mark its exit as requested.
			// Only use an exit alone for a run we saw started.
			if exit != nil && exit.RequestedStop && event.Type == "exit" &&
				want.State == fly.MachineStateStarted && current.State == fly.MachineStateStopped {
				sawStop = true
			}
		}
		if event.ID == want.Events[0].ID {
			if event.Type != want.Events[0].Type || event.Status != want.State {
				return false
			}
			if current.State == fly.MachineStateStarted || current.State == fly.MachineStateSuspended {
				return want.State == current.State && !sawStop && !sawExit
			}
			if unchanged && want.State == fly.MachineStateStopped && current.State == want.State {
				return listedBlueStop(want.Events, current.Events[i:])
			}

			return sawStop
		}
		switch event.Type {
		case "metadata_update", "cordon":
			// These events preserve state. A change here implies a missing
			// transition, even if the Machine has since stopped again.
			if i+1 == len(current.Events) || current.Events[i+1] == nil || current.Events[i+1].Status != event.Status {
				return false
			}
		case "exit", "crash", "stop":
		default:
			return false
		}
	}

	return false
}

// A failed POST may still have taken effect. Give it a short window to
// become visible, then allow a progressing shutdown the full shared budget.
func (bg *blueGreen) observeBlueStop(ctx context.Context, m *fly.Machine) error {
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	progressing := false
	for delay := time.Second; ; delay = min(2*delay, 5*time.Second) {
		fresh, err := bg.flaps.Get(probe, bg.app.Name, m.ID)
		if err != nil {
			return err
		}
		if err := probe.Err(); err != nil {
			return err
		}
		if !sameBlueRun(m, fresh) {
			return errors.New("could not verify machine version and shutdown history")
		}
		if fresh.State == fly.MachineStateStopped {
			return nil
		}
		switch fresh.State {
		case "stopping":
			progressing = true
			probe = ctx
		case fly.MachineStateStarted:
			if progressing {
				return errors.New("machine started again")
			}
		default:
			return fmt.Errorf("unexpected state %q", fresh.State)
		}
		select {
		case <-probe.Done():
			return fmt.Errorf("last state %s: %w", fresh.State, probe.Err())
		case <-time.After(delay):
		}
	}
}

// A Machine can spend the entire default wait shutting down. Leave room
// to observe its exit, but keep the original deadline for unconfirmed stops.
func (bg *blueGreen) stopWaitTimeout(waitable machineUpdateEntries) time.Duration {
	timeout := bg.timeout
	if !bg.defaultWait || len(bg.stopErrors) != 0 {
		return timeout
	}
	for _, entry := range waitable {
		cfg := entry.leasableMachine.Machine().Config
		if cfg == nil || cfg.StopConfig == nil || cfg.StopConfig.Timeout == nil {
			continue
		}
		if grace := cfg.StopConfig.Timeout.Duration; grace > 0 && grace <= 5*time.Minute {
			timeout = max(timeout, grace+15*time.Second)
		}
	}

	return timeout
}

func (bg *blueGreen) WaitForBlueMachinesToBeStopped(ctx context.Context) (retErr error) {
	ctx, span := tracing.GetTracer().Start(ctx, "blue_machines_stop_wait")
	defer span.End()

	// Machines on non-ok hosts were never stopped — waiting on them would only
	// burn the timeout; they get force-destroyed instead.
	waitable := machineUpdateEntries{}
	for _, gm := range bg.blueMachines {
		if hostIsOk(gm.leasableMachine.Machine()) {
			waitable = append(waitable, gm)
		}
	}

	timeout := bg.stopWaitTimeout(waitable)
	start := time.Now()
	deadline := start.Add(timeout)
	bg.stopDeadline = deadline
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	// Each worker reports once, even if the caller has timed out or aborted.
	type stopResult struct {
		id, display string
		err         error
	}
	results := make(chan stopResult, len(waitable))
	machineIDToState := map[string]string{}
	pending := make(map[string]error)
	maps.Copy(pending, bg.stopErrors)
	for _, entry := range waitable {
		lm := entry.leasableMachine
		id, m := lm.FormattedMachineId(), lm.Machine()
		machineIDToState[id] = m.State
		// A recovered lookup still requires evidence that this run stopped.
		if pending[m.ID] == nil && entry.blueLookupErr != nil {
			pending[m.ID] = fmt.Errorf("machine %s: %w", m.ID, entry.blueLookupErr)
		}
		guarded := pending[m.ID] != nil
		go func() {
			var err error
			if guarded {
				err = bg.observeBlueStop(waitCtx, m)
			} else {
				err = machine.WaitForStartOrStop(waitCtx, bg.app.Name, m, "stop", timeout)
			}
			results <- stopResult{m.ID, id, err}
		}()
	}

	render := bg.renderMachineStates(machineIDToState)
	refresh := time.NewTicker(90 * time.Millisecond)
	defer refresh.Stop()
	var merr *multierror.Error
	remaining := len(waitable)
	interrupted, failed := 0, 0
	defer func() {
		if len(pending) != 0 {
			retErr = errors.Join(withUnconfirmedStops(retErr, pending), ErrStopBlueMachines)
		}
		recordBlueGreenWait(span, timeout, len(bg.blueMachines)-len(waitable), remaining+interrupted, failed, blueGreenWaitOutcome(retErr))
	}()
	for {
		// Cancellation and the shared deadline must never become nonfatal
		// per-Machine errors that let teardown proceed.
		if bg.isAborted() {
			return ErrAborted
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// A result can arrive at either deadline before its timer runs.
		now := time.Now()
		if parent, ok := ctx.Deadline(); ok && !now.Before(parent) {
			return context.DeadlineExceeded
		}
		// Ordinary wait failures allow forced cleanup. Once the original
		// wait expires, proceed only if every stop was confirmed.
		if !now.Before(deadline) || (merr != nil && now.Sub(start) >= bg.timeout) {
			return ErrWaitTimeout
		}
		if remaining == 0 {
			render()
			return merr.ErrorOrNil()
		}

		select {
		case <-bg.aborted:
		case <-waitCtx.Done():
		case result := <-results:
			remaining--
			if result.err != nil {
				if blueGreenWaitOutcome(result.err) == "error" {
					failed++
				} else {
					interrupted++
				}
				if cause := pending[result.id]; cause != nil {
					pending[result.id] = fmt.Errorf("%w (stop unconfirmed: %v)", cause, result.err)
				} else {
					merr = multierror.Append(merr, fmt.Errorf("failed to stop machine %s: %v", result.display, result.err))
				}
			} else {
				delete(pending, result.id)
				machineIDToState[result.display] = "stopped"
			}
		case <-refresh.C:
			render()
		}
	}
}

// A DELETE and the next GET can both hit a stale replica. Neither a
// missing record nor a Machine stuck in destroying proves removal.
func (bg *blueGreen) blueGone(ctx context.Context, m *fly.Machine) (bool, error) {
	ctx, cancel := context.WithCancel(fly.WithoutHTTPRetries(ctx))
	defer cancel()
	go bg.cancelOnAbort(ctx, cancel)
	for range 2 {
		read, done := context.WithTimeout(ctx, bg.hostStatusTimeout)
		current, err := bg.flaps.Get(read, bg.app.Name, m.ID)
		readErr := read.Err()
		done()
		if bg.isAborted() {
			return false, ErrAborted
		}
		if readErr != nil {
			return false, readErr
		}
		if isFlapsNotFound(err) || errors.Is(err, flaps.ErrFlapsNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		if !sameBlueVersion(m, current) {
			return false, errors.New("could not confirm machine identity")
		}
		switch current.State {
		case fly.MachineStateDestroyed:
			return true, nil
		case fly.MachineStateDestroying:
			continue
		case fly.MachineStateStopped:
			if sameBlueRun(m, current) {
				return false, nil
			}
		}

		return false, errors.New("could not confirm the original stopped machine")
	}

	return false, errors.New("could not confirm machine removal")
}

// Check the same lease, version and run before writing again.
func (bg *blueGreen) verifyBlueState(ctx context.Context, lm machine.LeasableMachine, check func(*fly.Machine, *fly.Machine) bool) (time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := ctx.Err(); err != nil {
		return time.Time{}, err
	}
	// VerifyLease requires a populated Version. Check the live lease
	// against the same version used for observation, including legacy reads.
	m := lm.Machine()
	lease, err := bg.flaps.FindLease(ctx, bg.app.Name, m.ID)
	if err != nil {
		return time.Time{}, err
	}
	if lease == nil || lease.Status != "success" || lease.Data == nil || !lm.OwnsLease(lease.Data.Nonce) ||
		lease.Data.Version == "" || lease.Data.Version != blueStopVersion(m) {
		return time.Time{}, errors.New("lease or machine version changed")
	}
	current, err := bg.flaps.Get(ctx, bg.app.Name, m.ID)
	if err != nil {
		return time.Time{}, err
	}
	if deadline, _ := ctx.Deadline(); !time.Now().Before(deadline) {
		return time.Time{}, context.DeadlineExceeded
	}
	if !check(m, current) || lease.Data.ExpiresAt <= time.Now().Unix() {
		return time.Time{}, errors.New("could not confirm machine state under the original lease")
	}

	return time.Unix(lease.Data.ExpiresAt, 0), ctx.Err()
}

func (bg *blueGreen) DestroyBlueMachines(ctx context.Context) error {
	ctx, span := tracing.GetTracer().Start(ctx, "destroy_blue_machines")
	defer span.End()

	p := pool.New().
		WithErrors().
		WithMaxGoroutines(bg.maxConcurrent)

	// Workers read stopErrors and remove only confirmed deletions from pending.
	pending := make(map[string]error)
	maps.Copy(pending, bg.stopErrors)
	var mu sync.Mutex
	for _, gm := range bg.blueMachines {
		p.Go(func() error {
			if bg.isAborted() {
				return ErrAborted
			}

			lm := gm.leasableMachine
			id := lm.Machine().ID
			cause := bg.stopErrors[id]
			// A lost stop response still allows only a single non-forced delete.
			// After any 404, never fall back to an unleased or forced retry.
			destroyOp := func() error {
				if cause != nil || gm.blueLookupErr != nil {
					cleanup := ctx
					if !bg.stopDeadline.IsZero() {
						var cancel context.CancelFunc
						cleanup, cancel = context.WithDeadline(ctx, bg.stopDeadline)
						defer cancel()
					}

					// A tag miss can precede the first delete on an unreachable
					// host. Recheck ownership and reachability. Never repeat a kill.
					if cause == nil && gm.blueStillUnreachable {
						gm.blueStillUnreachable = false

						return bg.verifiedBlueWrite(cleanup, lm, sameUnreachableBlue, func(ctx context.Context) error {
							return lm.Destroy(ctx, true)
						})
					}

					return bg.verifiedBlueWrite(cleanup, lm, stoppedBlueRun, func(ctx context.Context) error {
						return lm.Destroy(ctx, false)
					})
				}
				forceDestroy := func() error {
					// The exact call behind `fly machine destroy --force`:
					// kill=true and no nonce.
					return bg.flaps.Destroy(ctx, bg.app.Name, fly.RemoveMachineInput{
						ID:   lm.Machine().ID,
						Kill: true,
					}, "")
				}
				var err error
				switch {
				case hostIsOk(lm.Machine()):
					err = lm.Destroy(ctx, true)
				case lm.HasLease():
					// The host status comes from the deploy's machine list, but
					// the deploy leases every listed Machine. A host that was
					// briefly down at list time can grant this deploy's lease,
					// and flaps then rejects a destroy without its nonce. Use
					// the lease first, and drop it only if flaps refuses it
					// (for example a stale nonce on a host that is still down).
					// A transient error goes back to the retry loop with the
					// lease: the unleased call would turn it into a 409 while
					// the lease is held.
					err = lm.Destroy(ctx, true)
					if err != nil && !isFlapsNotFound(err) && !flapsutil.IsTransientFlapsError(err) {
						err = forceDestroy()
					}
				default:
					err = forceDestroy()
				}
				if err != nil {
					return err
				}

				lm.MarkDestroyed()

				return nil
			}

			err := retry.Do(
				func() error {
					err := destroyOp()
					if !retry.IsRecoverable(err) || !isFlapsNotFound(err) {
						return err
					}
					gm.blueLookupErr = err
					gone, checkErr := bg.blueGone(ctx, lm.Machine())
					if checkErr != nil {
						return retry.Unrecoverable(checkErr)
					}
					if !gone {
						return err
					}
					lm.MarkDestroyed()

					return nil
				},
				retry.Context(ctx),
				retry.Attempts(bg.teardownRetryAttempts),
				retry.Delay(bg.teardownRetryDelay),
				retry.MaxDelay(10*time.Second),
				retry.DelayType(retry.BackOffDelay),
				retry.RetryIf(func(err error) bool {
					if cause != nil || !retry.IsRecoverable(err) {
						return false
					}
					if gm.blueLookupErr != nil {
						return isFlapsNotFound(err)
					}

					return flapsutil.IsTransientFlapsError(err)
				}),
				retry.LastErrorOnly(true),
				retry.OnRetry(func(n uint, err error) {
					fmt.Fprintf(bg.io.ErrOut, "  Retrying destroy for machine %s (attempt %d/%d): %v\n",
						bg.colorize.Bold(gm.leasableMachine.FormattedMachineId()), n+2, bg.teardownRetryAttempts, err)
				}),
			)

			mu.Lock()
			defer mu.Unlock()

			if err != nil {
				tracing.RecordError(ctx, span, err, "failed to destroy blue machine")
				if cause != nil {
					return fmt.Errorf("%w (cleanup skipped: %w)", cause, err)
				}
				if gm.blueLookupErr != nil {
					pending[lm.Machine().ID] = err

					return fmt.Errorf("could not confirm removal of machine %s: %w", lm.Machine().ID, err)
				}
				bg.hangingBlueMachines = append(bg.hangingBlueMachines, lm.Machine().ID)

				return nil
			}

			delete(pending, id)
			fmt.Fprintf(bg.io.ErrOut, "  Machine %s destroyed\n", bg.colorize.Bold(gm.leasableMachine.FormattedMachineId()))

			return nil
		})
	}

	err := p.Wait()
	bg.stopErrors = pending

	// A Machine left on the old image keeps running it, and the next bluegreen
	// deploy refuses to start, so fail this one instead of exiting 0.
	if len(bg.hangingBlueMachines) > 0 {
		fmt.Fprintf(bg.io.ErrOut, "\n  Failed to destroy %d machine(s). Remove them manually with:\n\n    %s\n\n",
			len(bg.hangingBlueMachines), formatDestroyCommand(bg.appConfig.AppName, bg.hangingBlueMachines))

		err = errors.Join(err, fmt.Errorf("%d blue machine(s) were not destroyed: %s",
			len(bg.hangingBlueMachines), strings.Join(bg.hangingBlueMachines, ", ")))
	}

	return err
}

func isFlapsNotFound(err error) bool {
	var flapsErr *flaps.FlapsError

	return errors.As(err, &flapsErr) && flapsErr.ResponseStatusCode == http.StatusNotFound
}

func (bg *blueGreen) Deploy(ctx context.Context) error {
	ctx, span := tracing.GetTracer().Start(ctx, "bluegreen")
	defer span.End()

	defer bg.ctrlcHook.Done()

	if bg.isAborted() {
		return ErrAborted
	}

	fmt.Fprintf(bg.io.ErrOut, "\nVerifying if app can be safely deployed \n")

	if err := bg.resumePreviousCleanup(ctx); err != nil {
		return err
	}

	err := bg.DetectMultipleImageVersions(ctx)
	if err != nil {
		tracing.RecordError(ctx, span, ErrMultipleImageVersions, "failed to deploy, multiple_versions")

		return err
	}

	totalMachinesWithChecks := 0
	for _, entry := range bg.blueMachines {
		machineChecks := len(entry.launchInput.Config.Checks)

		// Also count service-level checks
		for _, service := range entry.launchInput.Config.Services {
			machineChecks += len(service.Checks)
		}

		if machineChecks == 0 {
			fmt.Fprintf(bg.io.ErrOut, "\n[WARN] Machine %s doesn't have healthchecks setup. We won't check its health.", entry.leasableMachine.FormattedMachineId())

			continue
		}

		totalMachinesWithChecks++
	}

	if totalMachinesWithChecks == 0 && len(bg.blueMachines) != 0 {
		fmt.Fprintf(bg.io.ErrOut, "\n\nYou need to define at least 1 check in order to use blue-green deployments. Refer to https://docs.fly.io/reference/configuration#services-tcp_checks\n")

		return ErrValidationError
	}

	fmt.Fprintf(bg.io.ErrOut, "\nCreating green machines\n")
	if err := bg.CreateGreenMachines(ctx); err != nil {
		return errors.Join(err, ErrCreateGreenMachine)
	}

	if bg.isAborted() {
		return ErrAborted
	}

	// because computers are too fast and everyone deserves a break sometimes
	time.Sleep(300 * time.Millisecond)

	fmt.Fprintf(bg.io.ErrOut, "\nWaiting for all green machines to start\n")
	if err := bg.WaitForGreenMachinesToBeStarted(ctx); err != nil {
		tracing.RecordError(ctx, span, err, "failed to wait for start")

		return errors.Join(err, ErrWaitForStartedState)
	}

	if bg.isAborted() {
		return ErrAborted
	}

	fmt.Fprintf(bg.io.ErrOut, "\nWaiting for all green machines to be healthy\n")
	if err := bg.WaitForGreenMachinesToBeHealthy(ctx); err != nil {
		tracing.RecordError(ctx, span, err, "failed to wait for health")

		return errors.Join(err, ErrWaitForHealthy)
	}

	if bg.isAborted() {
		return ErrAborted
	}

	fmt.Fprintf(bg.io.ErrOut, "\nMarking green machines as ready\n")
	if err := bg.MarkGreenMachinesAsReadyForTraffic(ctx); err != nil {
		tracing.RecordError(ctx, span, err, "failed to mark as ready for traffic")

		return errors.Join(err, ErrMarkReadyForTraffic)
	}

	// after this point, a rollback should never delete green machines.
	bg.rollbackLog.canDeleteGreenMachines = false

	// Fly Proxy can discover all green Machines while we checkpoint the blue ones.
	cordonAfter := time.Now().Add(bg.waitBeforeCordon)

	if bg.isAborted() {
		return ErrAborted
	}

	fmt.Fprintf(bg.io.ErrOut, "\nCheckpointing deployment, this may take a few seconds...\n")
	if err := bg.TagBlueMachinesAsSafeForDeletion(ctx); err != nil {
		tracing.RecordError(ctx, span, err, "failed to mark as ready for traffic")

		return errors.Join(err, ErrTagForDeletion)
	}

	if bg.isAborted() {
		return ErrAborted
	}

	if err := bg.tearDownBlueMachines(ctx, time.Until(cordonAfter)); err != nil {
		return err
	}

	fmt.Fprintf(bg.io.ErrOut, "\nDeployment Complete\n")

	return nil
}

func (bg *blueGreen) tearDownBlueMachines(ctx context.Context, waitBeforeCordon time.Duration) error {
	span := trace.SpanFromContext(ctx)

	if waitBeforeCordon > 0 {
		fmt.Fprintf(bg.io.ErrOut, "\nWaiting before cordoning all blue machines\n")
		if bg.sleepAbortable(waitBeforeCordon) {
			return ErrAborted
		}
	}

	// Cordon, stop and destroy each pick their calls by host status, and the
	// listed status can be minutes old by now.
	bg.refreshBlueHostStatus(ctx)

	// Stop fly-proxy from sending new traffic to the old machines
	if err := bg.CordonBlueMachines(ctx); err != nil {
		tracing.RecordError(ctx, span, err, "failed to cordon blue machines")

		return errors.Join(err, ErrCordonBlueMachines)
	}

	if bg.isAborted() {
		return ErrAborted
	}

	// Wait a bit to let fly-proxy forget about the old machines
	fmt.Fprintf(bg.io.ErrOut, "\nWaiting before stopping all blue machines\n")
	if bg.sleepAbortable(bg.waitBeforeStop) {
		return ErrAborted
	}

	// Stop blue machine first to let the app react to SIGTERM and gracefully
	// terminate existing connections
	fmt.Fprintf(bg.io.ErrOut, "\nStopping all blue machines\n")
	if err := bg.StopBlueMachines(ctx); err != nil {
		tracing.RecordError(ctx, span, err, "failed to stop blue machines")

		return errors.Join(err, ErrStopBlueMachines)
	}

	fmt.Fprintf(bg.io.ErrOut, "\nWaiting for all blue machines to stop\n")
	if err := bg.WaitForBlueMachinesToBeStopped(ctx); err != nil {
		tracing.RecordError(ctx, span, err, "failed to wait for stop")
		var merr *multierror.Error
		// Only ordinary wait failures are nonfatal. An unresolved stop
		// can be joined with a sibling's wait error.
		if !errors.Is(err, ErrStopBlueMachines) && errors.As(err, &merr) {
			fmt.Fprintf(bg.io.ErrOut, "\nFailed to stop some machines:\n")
			for _, waitErr := range merr.Errors {
				fmt.Fprintf(bg.io.ErrOut, "  %v\n", waitErr)
			}
		} else {
			bg.printBlueInspection(nil)

			return errors.Join(err, ErrWaitForStoppedState)
		}
	}

	fmt.Fprintf(bg.io.ErrOut, "\nDestroying all blue machines\n")
	if err := bg.DestroyBlueMachines(ctx); err != nil {
		tracing.RecordError(ctx, span, err, "failed to destroy blue machines")

		return errors.Join(err, ErrDestroyBlueMachines)
	}

	return nil
}

func (bg *blueGreen) cancelOnAbort(ctx context.Context, cancel context.CancelFunc) {
	select {
	case <-bg.aborted:
		cancel()
	case <-ctx.Done():
	}
}

// refreshBlueHostStatus re-reads each blue Machine's host status, which
// otherwise comes from the list taken when the deploy started. A host that was
// briefly down then would have its Machine skipped by cordon and stop and
// destroyed without the deploy's lease, and one that went down since would get
// leased calls that cannot reach it. A failed or slow read keeps the listed
// status.
func (bg *blueGreen) refreshBlueHostStatus(ctx context.Context) {
	// Ctrl+C must not wait out queued reads.
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	go bg.cancelOnAbort(ctx, stop)

	p := pool.New().WithMaxGoroutines(max(bg.maxConcurrent, 1))
	for _, gm := range bg.blueMachines {
		m := gm.leasableMachine.Machine()
		p.Go(func() {
			if ctx.Err() != nil {
				return
			}
			getCtx, cancel := context.WithTimeout(ctx, bg.hostStatusTimeout)
			defer cancel()
			fresh, err := bg.flaps.Get(getCtx, bg.app.Name, m.ID)
			// A host that went down after a failed verification must not
			// turn a guarded stop into a forced delete.
			gm.blueStillUnreachable = gm.blueLookupErr != nil && err == nil && sameUnreachableBlue(m, fresh)
			if err != nil || fresh == nil || fresh.ID != m.ID || fresh.HostStatus == "" || fresh.HostStatus == m.HostStatus {
				return
			}
			fmt.Fprintf(bg.io.ErrOut, "  Machine %s host status is now %s (was %s)\n",
				bg.colorize.Bold(gm.leasableMachine.FormattedMachineId()), fresh.HostStatus, m.HostStatus)
			m.HostStatus = fresh.HostStatus
		})
	}
	p.Wait()
}

func (bg *blueGreen) printBlueInspection(only map[string]error) {
	fmt.Fprintln(bg.io.ErrOut, "\nBlue machines may still need cleanup. Inspect their current state and version before removing anything:")
	for _, gm := range bg.blueMachines {
		id := gm.leasableMachine.Machine().ID
		if only == nil || only[id] != nil {
			fmt.Fprintf(bg.io.ErrOut, "\n  fly machine status -a %s %s", bg.appConfig.AppName, id)
		}
	}
	fmt.Fprintln(bg.io.ErrOut)
}

// Resume only a fully marked old image with a distinct surviving image. The
// list response is only a hint; confirm current ownership while leases are held.
// Missing or changed metadata leaves the normal preflight in charge.
func (bg *blueGreen) resumePreviousCleanup(ctx context.Context) error {
	var listedOldImage, listedSurvivingImage string
	var listedOld, listedSurvivors int
	for _, entry := range bg.blueMachines {
		m := entry.leasableMachine.Machine()
		if !hostIsOk(m) || imageRefIsEmpty(m) || m.Config == nil {
			return nil
		}
		image := m.ImageRefWithVersion()
		if m.Config.Metadata[fly.MachineConfigMetadataKeyFlyctlBGTag] == safeToDestroyValue {
			if listedOldImage != "" && listedOldImage != image {
				return nil
			}
			listedOldImage = image
			listedOld++
		} else {
			if listedSurvivingImage != "" && listedSurvivingImage != image {
				return nil
			}
			listedSurvivingImage = image
			listedSurvivors++
		}
	}
	if listedOld == 0 || listedSurvivors == 0 || listedOldImage == listedSurvivingImage {
		return nil
	}

	var old, survivors []*machineUpdateEntry
	var oldImage, survivingImage string
	oldGroups := map[string]string{}
	survivingGroups := map[string]bool{}
	for _, entry := range bg.blueMachines {
		if !entry.leasableMachine.HasLease() {
			return nil
		}
		m, err := bg.flaps.Get(ctx, bg.app.Name, entry.leasableMachine.Machine().ID)
		if err != nil {
			// A failed lookup can't tell us which Machines are safe to remove.
			return errors.Join(err, ErrResumeCleanup)
		}
		if m.ID != entry.leasableMachine.Machine().ID {
			return nil
		}
		if !hostIsOk(m) || imageRefIsEmpty(m) || m.Config == nil {
			return nil
		}
		image := m.ImageRefWithVersion()
		if m.Config.Metadata[fly.MachineConfigMetadataKeyFlyctlBGTag] == safeToDestroyValue {
			if oldImage != "" && oldImage != image {
				return nil
			}
			oldImage = image
			old = append(old, entry)
			oldGroups[m.ID] = m.ProcessGroup()
		} else {
			if survivingImage != "" && survivingImage != image {
				return nil
			}
			survivingImage = image
			if !m.Cordoned {
				survivingGroups[m.ProcessGroup()] = true
			}
			survivors = append(survivors, entry)
		}
	}
	if len(old) == 0 || len(survivors) == 0 || oldImage == survivingImage {
		return nil
	}
	for _, entry := range old {
		if !survivingGroups[oldGroups[entry.leasableMachine.Machine().ID]] {
			return nil
		}
	}

	bg.blueMachines = old
	fmt.Fprintln(bg.io.ErrOut, "  Cleaning up Machines marked safe to destroy by the previous deployment")
	// We don't know when the previous deploy uncordoned its last Machine.
	if err := bg.tearDownBlueMachines(ctx, bg.waitBeforeCordon); err != nil {
		if len(bg.hangingBlueMachines) > 0 {
			return errors.Join(err, ErrResumeCleanup)
		}

		return err
	}
	bg.blueMachines = survivors
	if bg.isAborted() {
		return ErrAborted
	}

	return ctx.Err()
}

func (bg *blueGreen) CanDestroyGreenMachines(err error) bool {
	validErrors := []error{
		ErrCreateGreenMachine,
		ErrWaitForStartedState,
		ErrWaitForHealthy,
		ErrMarkReadyForTraffic,
	}

	for _, validError := range validErrors {
		if errors.Is(err, validError) {
			return true
		}
	}

	// this ensures aborts after green machines are healthy don't delete green machines
	if errors.Is(err, ErrAborted) && bg.rollbackLog.canDeleteGreenMachines {
		return true
	}

	return false
}

func (bg *blueGreen) Rollback(ctx context.Context, err error) error {
	ctx, span := tracing.GetTracer().Start(ctx, "rollback", trace.WithAttributes(
		attribute.Bool("rollback_disabled", bg.rollbackLog.disableRollback),
		attribute.Bool("can_delete_green_machines", bg.rollbackLog.canDeleteGreenMachines),
		attribute.String("deployment_error", err.Error()),
	))
	defer span.End()

	if bg.rollbackLog.disableRollback {
		return nil
	}

	if errors.Is(err, ErrDestroyBlueMachines) {
		if len(bg.stopErrors) > 0 {
			bg.printBlueInspection(bg.stopErrors)

			return nil
		}
		fmt.Fprintf(bg.io.ErrOut, "\nFailed to destroy blue machines (%s)\n", strings.Join(bg.hangingBlueMachines, ","))
		fmt.Fprintf(bg.io.ErrOut, "\nYou can destroy them using `fly machines destroy --force <id>`")

		return nil
	}

	if bg.CanDestroyGreenMachines(err) {
		fmt.Fprintf(bg.io.ErrOut, "\nRolling back failed deployment\n")
		// An abort can race the last successful POST or its lease release.
		cleanupErrors := bg.unsafeLaunches
		verify := bg.launchTimedOut.Load() || bg.isAborted() || len(bg.pendingLaunches) > 0 || len(cleanupErrors) > 0
		for _, green := range bg.greenMachines {
			if err := bg.destroyGreen(ctx, green, verify); err != nil {
				cleanupErrors = append(cleanupErrors, err)
			}
		}
		if len(bg.pendingLaunches) > 0 {
			cleanupErrors = append(cleanupErrors, bg.rollbackPendingLaunches(ctx))
		}

		return errors.Join(cleanupErrors...)
	}

	return nil
}

func (bg *blueGreen) destroyGreen(ctx context.Context, green *machineUpdateEntry, verify bool) error {
	mach := green.leasableMachine
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("skipped green machine %s: %w", mach.Machine().ID, err)
	}
	if verify {
		if err := bg.verifyGreen(ctx, green); err != nil {
			return err
		}
	}
	if err := mach.Destroy(ctx, true); err != nil {
		err = fmt.Errorf("could not destroy green machine %s: %w", mach.Machine().ID, err)
		tracing.RecordError(ctx, trace.SpanFromContext(ctx), err, "failed to destroy green machine")

		return err
	}
	fmt.Fprintf(bg.io.ErrOut, "  Deleted machine %s\n", bg.colorize.Bold(mach.FormattedMachineId()))

	return nil
}

// The create context may already be canceled. Share a short rollback budget
// and one list per poll across all unresolved POSTs, respecting the caller.
func (bg *blueGreen) rollbackPendingLaunches(ctx context.Context) error {
	// Poll immediately, then after 0.5, 1, 2 and 4 seconds. After a timeout
	// the initial eight reads can finish in 49.5s. One more poll after 8s
	// covers visibility just beyond a minute without delaying Ctrl+C.
	polls, budget := 5, 10*time.Second
	if bg.launchTimedOut.Load() && !bg.isAborted() {
		polls, budget = 6, 20*time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, min(bg.launchTimeout(), budget))
	defer cancel()

	known := make(map[string]bool)
	for _, entries := range []machineUpdateEntries{bg.blueMachines, bg.greenMachines} {
		for _, entry := range entries {
			if entry.leasableMachine != nil {
				known[entry.leasableMachine.Machine().ID] = true
			}
		}
	}
	var errs []error
poll:
	for attempt := 0; attempt < polls && ctx.Err() == nil; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				break poll
			case <-time.After(bg.launchLookupDelay << (attempt - 1)):
			}
		}
		machines, err := bg.flaps.List(ctx, bg.app.Name, "")
		if err != nil {
			if flapsutil.IsTransientFlapsError(err) && attempt+1 < polls {
				continue
			}
			errs = append(errs, err)
			break
		}
		for id, pending := range bg.pendingLaunches {
			m, err := greenMachineByLaunchID(machines, id, true)
			if m == nil && err == nil {
				continue
			}
			delete(bg.pendingLaunches, id)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			first := pending.observed
			if known[m.ID] || m.Config.Metadata[fly.MachineConfigMetadataKeyFlyctlBGTag] != bg.timestamp ||
				(first != nil && (first.ID != m.ID || first.Version != m.Version || !first.Cordoned || !first.IsActive() ||
					first.State == fly.MachineStateArchived || first.Config.Metadata[fly.MachineConfigMetadataKeyFlyctlBGTag] != bg.timestamp)) {
				errs = append(errs, fmt.Errorf("could not verify green Machine for launch %s", id))
				continue
			}
			known[m.ID] = true
			entry := &machineUpdateEntry{launchInput: pending.input, leasableMachine: machine.NewLeasableMachine(bg.flaps, bg.io, bg.app.Name, m, true)}
			if err := bg.destroyGreen(ctx, entry, true); err != nil {
				errs = append(errs, err)
			}
		}
		if len(bg.pendingLaunches) == 0 {
			break
		}
	}
	if len(bg.pendingLaunches) > 0 && ctx.Err() != nil {
		errs = append(errs, ctx.Err())
	}
	for id := range bg.pendingLaunches {
		errs = append(errs, fmt.Errorf("green Machine for launch %s may still appear", id))
	}

	return errors.Join(errs...)
}

// imageRefIsEmpty reports whether a machine's ImageRef fields are both empty,
// which is how the API signals that full machine data is unavailable (e.g. the
// host is unreachable). ImageRefWithVersion() would return ":" in this case,
// which is not a real image identifier.
func imageRefIsEmpty(m *fly.Machine) bool {
	return m.ImageRef.Repository == "" && m.ImageRef.Tag == ""
}

// refreshMachineImageRef fetches fresh data for a single machine and retries
// on transient API errors using exponential backoff (circuit-break after
// imageRefRetryAttempts). A successful response that still carries an empty
// ImageRef is a stable platform signal (the host is unreachable) and is
// returned to the caller as-is — retrying won't change that outcome.
func (bg *blueGreen) refreshMachineImageRef(ctx context.Context, machineID string) (*fly.Machine, error) {
	var fresh *fly.Machine

	err := retry.Do(
		func() error {
			var apiErr error
			fresh, apiErr = bg.flaps.Get(ctx, bg.app.Name, machineID)

			return apiErr // only retry on hard API errors, not on empty-ImageRef responses
		},
		retry.Context(ctx),
		retry.Attempts(bg.imageRefRetryAttempts),
		retry.Delay(bg.imageRefRetryDelay),
		retry.MaxDelay(5*time.Second),
		retry.DelayType(retry.BackOffDelay),
		retry.OnRetry(func(n uint, err error) {
			fmt.Fprintf(bg.io.ErrOut, "  Retrying image lookup for machine %s (attempt %d/%d): %v\n",
				machineID, n+1, bg.imageRefRetryAttempts, err)
		}),
	)

	return fresh, err
}

// formatDestroyCommand returns a ready-to-run destroy command for one or more
// unreachable machines. When there are multiple IDs the command uses backslash
// continuation so users can copy-paste each ID individually or the whole block.
func formatDestroyCommand(appName string, machineIDs []string) string {
	base := fmt.Sprintf("fly machine destroy --force -a %s", appName)
	if len(machineIDs) == 1 {
		return base + " " + machineIDs[0]
	}
	lines := make([]string, len(machineIDs))
	for i, id := range machineIDs {
		lines[i] = "  " + id
	}

	return base + " \\\n" + strings.Join(lines, " \\\n")
}

func (bg *blueGreen) DetectMultipleImageVersions(ctx context.Context) error {
	imageToMachineIDs := map[string][]string{}
	var unreachableIDs []string // machines whose image could not be determined

	for _, mach := range bg.blueMachines {
		m := mach.leasableMachine.Machine()

		// The platform doesn't report this machine's host as ok: its image
		// cannot be verified and its config is incomplete. Leave it out of the
		// image tally — its green replacement runs the new image on a healthy
		// host regardless of what this machine was running.
		if !hostIsOk(m) {
			unreachableIDs = append(unreachableIDs, m.ID)

			continue
		}

		// If the list API returned incomplete data for this machine (empty ImageRef),
		// attempt a targeted re-fetch with exponential backoff before drawing any
		// conclusions. This recovers transient errors and avoids misidentifying a
		// lookup failure as an image-version conflict.
		if imageRefIsEmpty(m) {
			fmt.Fprintf(bg.io.ErrOut, "  Machine %s has no image data — retrying lookup...\n", m.ID)
			freshMachine, err := bg.refreshMachineImageRef(ctx, m.ID)

			if err != nil || !hostIsOk(freshMachine) || imageRefIsEmpty(freshMachine) {
				// Still no image data after retries: treat it like an
				// unreachable host and replace the machine.
				unreachableIDs = append(unreachableIDs, m.ID)

				continue
			}
			m = freshMachine
		}

		image := m.ImageRefWithVersion()
		imageToMachineIDs[image] = append(imageToMachineIDs[image], m.ID)
	}

	// Unreachable machines never block the deploy: warn and proceed. This is
	// the "080d92df225538 returned ':' " production scenario — pre-existing
	// behavior misreported it as an image-version conflict.
	if len(unreachableIDs) > 0 {
		bg.warnUnreachableMachines(unreachableIDs)
	}

	// Clean state: all reachable machines agree on a single image, or every
	// machine sits on an unreachable host (all get replaced). An app with no
	// machines at all still falls through to the error below, preserving
	// long-standing behavior.
	if len(imageToMachineIDs) == 1 || (len(imageToMachineIDs) == 0 && len(unreachableIDs) > 0) {
		return nil
	}

	// Genuine image-version conflict across reachable machines.
	fmt.Fprintf(bg.io.ErrOut, "\n  Found %d different images in your app (for bluegreen to work, all machines need to run a single image)\n", len(imageToMachineIDs))
	for image, ids := range imageToMachineIDs {
		fmt.Fprintf(bg.io.ErrOut, "    [x] %s - %v machine(s) (%s)\n", image, len(ids), strings.Join(ids, ","))
	}

	fmt.Fprintf(bg.io.ErrOut, "\n  Here's how to fix your app so deployments can go through:\n")
	fmt.Fprintf(bg.io.ErrOut, "    1. Find all the unwanted image versions from the list above.\n")
	fmt.Fprintf(bg.io.ErrOut, "       Use 'fly machines list' and 'fly releases --image' to help determine unwanted images.\n")
	fmt.Fprintf(bg.io.ErrOut, "    2. For each unwanted image version, run 'fly machines destroy --force --image=<image-version> --app <app-name>'\n")
	fmt.Fprintf(bg.io.ErrOut, "    3. Retry the deployment with 'fly deploy'\n")
	fmt.Fprintf(bg.io.ErrOut, "\n")

	return flyerr.Expected(ErrMultipleImageVersions)
}

// warnUnreachableMachines prints a standout warning when some machines could
// not be reached for image verification. The deployment proceeds: green
// machines are created on healthy hosts and the unreachable blues are
// destroyed, or reported as hanging when the platform cannot destroy them.
func (bg *blueGreen) warnUnreachableMachines(unreachableIDs []string) {
	sep := bg.colorize.Yellow(strings.Repeat("!", 70))
	fmt.Fprintf(bg.io.ErrOut, "\n%s\n", sep)
	fmt.Fprint(bg.io.ErrOut, bg.colorize.Yellow("  WARNING: some machines are on hosts that are not ok — skipping image check for them\n"))
	fmt.Fprintf(bg.io.ErrOut, "\n  %d machine(s) could not be reached to verify their running image:\n", len(unreachableIDs))
	for _, id := range unreachableIDs {
		fmt.Fprintf(bg.io.ErrOut, "    · %s\n", id)
	}
	fmt.Fprintf(bg.io.ErrOut, "\n  Deployment proceeding. These machines will be replaced on healthy hosts\n"+
		"  and force-destroyed at the end of the deployment.\n")
	fmt.Fprintf(bg.io.ErrOut, "%s\n\n", sep)
}

// This method tags blue-machines with a safe to destroy value.
// This way, a user can easily remove blue machines that are hanging around from deployment.
//
// The tag lets later deployments and operators identify hanging blue
// machines from a failed previous deployment. The subsequent cordon/stop/
// destroy stages of the deployment do NOT depend on the tag being set, so a
// failure here must not abort the deployment. If we returned an error we'd
// leave the green machines already accepting traffic while the blue machines
// remain live too — two versions serving traffic side-by-side, exactly what
// blue-green deploys are supposed to prevent.
//
// Every SetMetadata call is retried with exponential back-off on transient
// errors (408/timeouts from flyd via flaps, 5xx, common network hiccups).
// SetMetadata is idempotent — writing the same key/value twice is a no-op —
// so retrying is always safe. Any machine that still can't be tagged after
// all retries is reported to the user via a warning; the deploy carries on.
func (bg *blueGreen) TagBlueMachinesAsSafeForDeletion(ctx context.Context) error {
	ctx, span := tracing.GetTracer().Start(ctx, "tag_blue_machines")
	defer span.End()

	var (
		untaggedMu    sync.Mutex
		untagged      []string
		manualCleanup []string
		inspect       = make(map[string]error)
	)

	p := pool.New().WithMaxGoroutines(bg.maxConcurrent)
	for _, mach := range bg.blueMachines {
		p.Go(func() {
			err := retry.Do(
				func() error {
					return bg.writeBlue(ctx, mach, func(ctx context.Context) error {
						return mach.leasableMachine.SetMetadata(ctx, fly.MachineConfigMetadataKeyFlyctlBGTag, safeToDestroyValue)
					})
				},
				retry.Context(ctx),
				retry.Attempts(bg.tagRetryAttempts),
				retry.Delay(bg.tagRetryDelay),
				retry.MaxDelay(10*time.Second),
				retry.DelayType(retry.BackOffDelay),
				retry.RetryIf(retryBlueWrite),
				retry.LastErrorOnly(true),
				retry.OnRetry(func(n uint, err error) {
					fmt.Fprintf(bg.io.ErrOut, "  Retrying safe-for-deletion tag for machine %s (attempt %d/%d): %v\n",
						bg.colorize.Bold(mach.leasableMachine.FormattedMachineId()), n+2, bg.tagRetryAttempts, err)
				}),
			)
			if err == nil {
				return
			}

			// Failing to tag a machine is non-fatal — the deployment must proceed
			// so that green machines are the only ones serving traffic. We just
			// let the user know so they can manually clean up if a later step
			// also fails.
			tracing.RecordError(ctx, span, err, "failed to tag blue machine as safe for deletion")
			fmt.Fprintf(bg.io.ErrOut,
				"  [warn] Could not tag machine %s as safe-for-deletion after %d attempts: %v\n",
				bg.colorize.Bold(mach.leasableMachine.FormattedMachineId()), bg.tagRetryAttempts, err)

			untaggedMu.Lock()
			id := mach.leasableMachine.Machine().ID
			untagged = append(untagged, id)
			if mach.blueLookupErr != nil {
				// The original Machine or lease may already have changed.
				inspect[id] = err
			} else {
				manualCleanup = append(manualCleanup, id)
			}
			untaggedMu.Unlock()
		})
	}

	p.Wait()

	if len(untagged) > 0 {
		span.SetAttributes(attribute.Int("untagged_blue_machines", len(untagged)))
		span.SetAttributes(attribute.StringSlice("untagged_blue_machine_ids", untagged))
	}
	if len(inspect) > 0 {
		bg.printBlueInspection(inspect)
	}
	if len(manualCleanup) > 0 {
		fmt.Fprintf(bg.io.ErrOut,
			"  [warn] %d blue machine(s) could not be tagged safe-for-deletion. "+
				"The deployment will still proceed; if a later step fails you may need to remove them manually with:\n    %s\n",
			len(manualCleanup), formatDestroyCommand(bg.app.Name, manualCleanup))
	}

	return nil
}

// Retry a rejected launch, or reconcile an ambiguous launch using reads only.
func (bg *blueGreen) launchGreenMachineWithRetry(parent context.Context, launchInput *fly.LaunchMachineInput, launchID string) (*fly.Machine, error) {
	ctx := parent
	var launchErr error
	var observed *fly.Machine
	lookupOnly := false
	requestTimedOut := false
	attempts := max(bg.launchRetryAttempts, 1)
	delay, maxDelay := bg.launchRetryDelay, 5*time.Second
attemptsLoop:
	for attempt := uint(0); attempt < attempts && ctx.Err() == nil; attempt++ {
		if !lookupOnly {
			var created *fly.Machine
			postCtx, cancel := context.WithTimeout(ctx, bg.launchTimeout())
			created, launchErr = bg.flaps.Launch(fly.WithoutHTTPRetries(postCtx), bg.app.Name, *launchInput)
			localTimeout := postCtx.Err() == context.DeadlineExceeded
			cancel()
			if launchErr == nil {
				return created, nil
			}
			lookupOnly = machineWriteOutcomeUnknown(launchErr)
			if ctx.Err() != nil {
				break
			}
			if lookupOnly {
				// The Machine may still be appearing. Bound the reads separately
				// from the POST, under the same caller and abort signal.
				var stopLookup context.CancelFunc
				ctx, stopLookup = context.WithTimeoutCause(ctx, min(bg.launchTimeout(), time.Minute), launchErr)
				defer stopLookup()

				var response *flaps.FlapsError
				requestTimedOut = localTimeout || (errors.As(launchErr, &response) && response.ResponseStatusCode == http.StatusRequestTimeout)
			}
			if requestTimedOut {
				// Rollback must check siblings even if the first lookup fails.
				bg.launchTimedOut.Store(true)
				// The POST alone may have outlasted the original blue leases.
				if localTimeout {
					bg.extendedLaunchWait.Store(true)
				}
			}
			if requestTimedOut && bg.timeout > 0 {
				// Eight lookups span about 50 seconds at the default delays.
				attempts, delay, maxDelay = attempt+8, bg.launchRetryDelay, 15*time.Second
			}
			if !lookupOnly && !failedBeforeSend(launchErr) && !flapsutil.IsTransientFlapsError(launchErr) {
				if !bg.restartOnly && isRegionRefusal(parent, launchErr) {
					return nil, flyerr.WithSuggestion(launchErr, replacementRegionAdvice)
				}
				return nil, launchErr
			}
		}
		if lookupOnly {
			select {
			case <-time.After(bg.launchLookupDelay):
			case <-bg.aborted:
				launchErr = ErrAborted
				break attemptsLoop
			case <-ctx.Done():
				break attemptsLoop
			}
			if ctx.Err() != nil {
				break
			}
			machines, err := bg.flaps.List(ctx, bg.app.Name, "")
			if err == nil {
				observed, err = greenMachineByLaunchID(machines, launchID, requestTimedOut || ctx.Err() != nil)
				if err != nil {
					// Report unsafe matches even if a different worker failed first.
					// Rollback must verify siblings but never adopt these launches.
					bg.launchMu.Lock()
					bg.unsafeLaunches = append(bg.unsafeLaunches, err)
					bg.launchMu.Unlock()

					return nil, errors.Join(context.Cause(ctx), err)
				}
				if observed != nil && ctx.Err() == nil {
					return observed, nil
				}
			} else if ctx.Err() == nil {
				if requestTimedOut && bg.timeout > 0 && !flapsutil.IsTransientFlapsError(err) {
					launchErr = err
					break
				}
				fmt.Fprintf(bg.io.ErrOut, "  Failed to look up green Machine for launch %s: %v\n", launchID, err)
			}
			if ctx.Err() != nil {
				break
			}
		}
		if attempt+1 < attempts {
			// A slow lookup after a server timeout can also outlast the leases.
			if requestTimedOut && attempt+1 == max(bg.launchRetryAttempts, 1) {
				bg.extendedLaunchWait.Store(true)
			}
			select {
			case <-time.After(delay):
			case <-bg.aborted:
				launchErr = ErrAborted
				break attemptsLoop
			case <-ctx.Done():
				break attemptsLoop
			}
			delay = min(2*delay, maxDelay)
		}
	}
	if err := context.Cause(ctx); err != nil {
		launchErr = err
	}
	if lookupOnly {
		// The create pool may be canceled while the server is committing.
		// Keep every unresolved write for rollback, even if another worker
		// reported the first error.
		bg.launchMu.Lock()
		if bg.pendingLaunches == nil {
			bg.pendingLaunches = make(map[string]pendingGreenLaunch)
		}
		bg.pendingLaunches[launchID] = pendingGreenLaunch{input: launchInput, observed: observed}
		bg.launchMu.Unlock()

		// A stalled lookup can exhaust the read budget after any lost response.
		if ctx.Err() == context.DeadlineExceeded && parent.Err() == nil {
			bg.launchTimedOut.Store(true)
		}

		return nil, fmt.Errorf("could not confirm green Machine for launch %s: %w", launchID, launchErr)
	}

	return nil, launchErr
}

// Only a unique match can identify the intended create. A clone can copy
// the launch tag but normally takes traffic.
func greenMachineByLaunchID(machines []*fly.Machine, launchID string, requireCordoned bool) (*fly.Machine, error) {
	var match *fly.Machine
	for _, m := range machines {
		if m == nil || m.GetMetadataByKey(flyctlBGLaunchIDMetadataKey) != launchID {
			continue
		}
		if match != nil {
			return nil, fmt.Errorf("multiple green Machines have the same launch ID %s", launchID)
		}
		match = m
	}

	// Incomplete configs can reveal a duplicate, but do not establish ownership.
	if match == nil {
		return nil, nil
	}
	if match.Config == nil {
		return nil, fmt.Errorf("incomplete green Machine for launch %s", launchID)
	}
	if !requireCordoned {
		return match, nil
	}
	if !match.Cordoned || !match.IsActive() || match.State == fly.MachineStateArchived || match.ID == "" || match.Version == "" {
		return nil, fmt.Errorf("could not confirm green Machine for launch %s: expected a cordoned Machine", launchID)
	}
	// A List result is not a lease acquired by this deploy.
	found := *match
	found.LeaseNonce = ""

	return &found, nil
}

// This method tags blue-machines with a safe to destroy value.
