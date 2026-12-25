package deploy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/ctrlc"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	mach "github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/statuslogger"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/iostreams"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
)

const (
	STOPPED_MACHINES_POOL_SIZE = 30
)

type MachineLogger struct {
	store map[string]statuslogger.StatusLine
	sl    statuslogger.StatusLogger
}

func NewMachineLogger(store map[string]statuslogger.StatusLine, sl statuslogger.StatusLogger) *MachineLogger {
	return &MachineLogger{
		store: store,
		sl:    sl,
	}
}

func (m *MachineLogger) initFromMachinePairs(mp []machinePairing) {
	for idx, machPair := range mp {
		if machPair.oldMachine != nil {
			m.store[machPair.oldMachine.ID] = m.sl.Line(idx)
		} else if machPair.newMachine != nil {
			m.store[machPair.newMachine.ID] = m.sl.Line(idx)
		}
	}
}

func (m *MachineLogger) getLoggerFromID(id string) statuslogger.StatusLine {
	return m.store[id]
}

type AppState struct {
	Machines []*fly.Machine
}

type machinePairing struct {
	// plannedID remains stable when the API assigns a replacement a new ID.
	plannedID string
	// plannedState keeps an accepted replacement in the lane its plan chose.
	plannedState string
	// originalMachine is this machine as read before the deploy began. It's not re-read on recovery retries.
	// nil for machines being created during the deploy.
	originalMachine *fly.Machine
	oldMachine      *fly.Machine
	newMachine      *fly.Machine
	leaseOwner      mach.LeasableMachine
}

// appState returns the app's state from Flaps.
func (md *machineDeployment) appState(ctx context.Context, existingAppState *AppState) (*AppState, error) {
	ctx, span := tracing.GetTracer().Start(ctx, "app_state")
	defer span.End()

	machines, err := md.flapsClient.List(ctx, md.app.Name, "")
	if err != nil {
		tracing.RecordErrorEvent(ctx, span, err)

		return nil, err
	}

	// Clear every reappearing target before a sibling can abort planning.
	for _, machine := range machines {
		md.updateProgress.CompareAndDelete(machine.ID, leaseNotFound)
	}
	if existingAppState != nil {
		for _, machine := range machines {
			if existingMachine, ok := lo.Find(existingAppState.Machines, func(m *fly.Machine) bool {
				return m.ID == machine.ID
			}); ok {
				machine.LeaseNonce = existingMachine.LeaseNonce
			}
		}
	}

	// TODO: could this be a list of machine id -> config?
	appState := &AppState{
		Machines: machines,
	}

	return appState, nil
}

type healthcheckResult struct {
	regularChecksPassed bool
	smokeChecksPassed   bool
	machineChecksPassed bool
}

var healthChecksPassed = sync.Map{}

type updateMachineSettings struct {
	pushForward      bool
	skipHealthChecks bool
	skipSmokeChecks  bool
	outerMachines    map[string]*fly.Machine
	verifyLeases     bool
	canaryPeers      []*fly.Machine
}

type updateOutcome int

const (
	leaseNotFound updateOutcome = iota
	targetRemoved
)

// A later update can copy the deploy tag. Keep the accepted version across
// canary phases and retries so a copied tag cannot stand in for our update.
type appliedUpdate struct {
	version string
}

func (md *machineDeployment) acceptedVersion(pair machinePairing) string {
	// A replacement already carries its accepted version in the recovered target.
	if pair.newMachine != nil && pair.newMachine.ID != pair.plannedID {
		return pair.newMachine.Version
	}
	progress, _ := md.updateProgress.Load(pair.plannedID)
	applied, _ := progress.(appliedUpdate)

	return applied.version
}

const rollingStrategyMaxConcurrentGroups = 16

// Each intended recovery-enabled update gets a fresh ID that its retries share.
const deployUpdateIDMetadataKey = "fly_flyctl_deploy_update_id"

func (md *machineDeployment) updateMachinesWRecovery(ctx context.Context, originalAppState, oldAppState, newAppState *AppState, statusLogger statuslogger.StatusLogger, settings updateMachineSettings) error {
	ctx, span := tracing.GetTracer().Start(
		ctx, "update_machines_w_recovery",
		trace.WithAttributes(attribute.Bool("push_forward", settings.pushForward)),
		trace.WithAttributes(attribute.Bool("skip_health_checks", settings.skipHealthChecks)),
		trace.WithAttributes(attribute.Bool("skip_smoke_checks", settings.skipSmokeChecks)),
	)
	defer span.End()
	ctx, cancelCause := context.WithCancelCause(ctx)
	cancel := func() { cancelCause(fmt.Errorf("machine updates finished: %w", context.Canceled)) }
	ctx, cancel = ctrlc.HookCancelableContext(ctx, cancel)
	defer cancel()

	originalMachines := make(map[string]*fly.Machine)
	if originalAppState != nil {
		for _, machine := range originalAppState.Machines {
			originalMachines[machine.ID] = machine
		}
	}
	oldMachines := make(map[string]*fly.Machine)
	for _, machine := range oldAppState.Machines {
		oldMachines[machine.ID] = machine
	}
	confirmOmissions := md.strategy == "rolling" || md.strategy == "immediate"
	machineTuples := make([]machinePairing, 0, len(newAppState.Machines))
	for _, planned := range newAppState.Machines {
		target := planned
		if planned.Config != nil {
			tag := planned.Config.Metadata[deployUpdateIDMetadataKey]
			if cause, pending := md.pendingLaunches.Load(tag); pending {
				var found *fly.Machine
				for _, live := range oldAppState.Machines {
					if live.ID == planned.ID || live.State == "destroyed" || live.Config == nil || live.Config.Metadata[deployUpdateIDMetadataKey] != tag {
						continue
					}
					if found != nil {
						return fmt.Errorf("multiple Machines found for launch %s", tag)
					}
					found = live
				}
				if found == nil {
					return cause.(error)
				}
				accepted := *found
				accepted.LeaseNonce = ""
				if staged, ok := md.stagedReplacements.Load(planned.ID); ok {
					staged.(*stagedReplacement).machine = &accepted
				} else {
					md.recoveryMachines.Store(planned.ID, &accepted)
				}
				md.pendingLaunches.Delete(tag)
			}
		}
		if accepted, ok := md.recoveryMachines.Load(planned.ID); ok {
			target = accepted.(*fly.Machine)
			if oldMachines[target.ID] == nil {
				// A phase refresh can omit a recently created replacement.
				current, err := md.flapsClient.Get(ctx, md.app.Name, target.ID)
				if err != nil {
					return fmt.Errorf("refresh accepted Machine %s for %s: %w", target.ID, planned.ID, err)
				}
				if current == nil || current.ID != target.ID {
					return fmt.Errorf("could not confirm accepted Machine %s for %s", target.ID, planned.ID)
				}
				// A GET confirms identity but does not grant a lease to this attempt.
				refreshed := *current
				refreshed.LeaseNonce = ""
				oldMachines[target.ID] = &refreshed
			}
		}
		// LIST can replay an earlier version, including our own deploy tag.
		// Check before reusing the outer lease or counting a regional peer.
		if current := oldMachines[target.ID]; current != nil && target.ID == planned.ID {
			if err := md.checkRelistedMachine(ctx, current); err != nil {
				return err
			}
		}
		// A lease 404 and a partial list can both miss a live Machine.
		// Look it up before filtering leases so a live target is leased
		// just like one that reappeared in the list.
		if confirmOmissions && settings.outerMachines != nil && oldMachines[target.ID] == nil {
			if progress, _ := md.updateProgress.Load(target.ID); progress == leaseNotFound {
				current, err := md.lookupOmittedTarget(ctx, target, "")
				if err != nil {
					return &unrecoverableError{err: err}
				}
				if current != nil {
					md.updateProgress.CompareAndDelete(target.ID, leaseNotFound)
					oldMachines[target.ID] = current
				}
			}
		}
		// A list or GET never grants a lease. A second refresh after waiting for
		// replacements can also lose a lease carried by the first refresh.
		if current := oldMachines[target.ID]; current != nil {
			outer := settings.outerMachines[target.ID]
			if outer != nil && (confirmOmissions || target != planned) {
				current.LeaseNonce = outer.LeaseNonce
			} else if confirmOmissions {
				current.LeaseNonce = ""
			}
		} else if confirmOmissions {
			target.LeaseNonce = ""
		}
		if confirmOmissions && settings.outerMachines != nil && originalMachines[planned.ID] == nil && originalAppState != nil {
			// A lease 404 can be followed by a successful refresh. Preserve
			// that first snapshot for skip_launch, including on later retries.
			if current := oldMachines[planned.ID]; current != nil {
				snapshot := *current
				snapshot.LeaseNonce = ""
				originalMachines[planned.ID] = &snapshot
				originalAppState.Machines = append(originalAppState.Machines, &snapshot)
			}
		}
		if md.strategy == "canary" {
			progress, _ := md.updateProgress.Load(planned.ID)
			_, applied := progress.(appliedUpdate)
			current := oldMachines[target.ID]
			switch {
			case current == nil:
				// A list omission alone must never turn an update into a launch.
				// A staged cutover already has its own replacement and delete protocol.
				if stage, staged := md.stagedReplacements.Load(planned.ID); staged {
					if outer := settings.outerMachines[target.ID]; !stage.(*stagedReplacement).destroyed && outer != nil && outer.LeaseNonce != "" {
						oldMachines[target.ID] = outer
					}
				} else if progress != leaseNotFound && progress != targetRemoved {
					return fmt.Errorf("planned Machine %s missing after canary refresh", planned.ID)
				}
			case !current.IsActive() || current.State == fly.MachineStateArchived:
				return fmt.Errorf("Machine %s is no longer active during canary deployment", target.ID)
			case applied:
				if !hasDeployUpdate(current.Config, target.Config) && !compareConfigs(ctx, current.Config, target.Config) {
					return fmt.Errorf("cannot confirm applied canary update on Machine %s", target.ID)
				}
			}
		}
		healthChecksPassed.LoadOrStore(planned.ID, &healthcheckResult{
			regularChecksPassed: settings.skipHealthChecks,
			smokeChecksPassed:   settings.skipSmokeChecks,
			machineChecksPassed: settings.skipHealthChecks,
		})
		machineTuples = append(machineTuples, machinePairing{
			plannedID:       planned.ID,
			plannedState:    planned.State,
			originalMachine: originalMachines[planned.ID],
			oldMachine:      oldMachines[target.ID],
			newMachine:      target,
		})
	}

	var sl statuslogger.StatusLogger
	if statusLogger != nil {
		sl = statusLogger
	} else {
		sl = statuslogger.Create(ctx, len(machineTuples), true)
		defer sl.Destroy(false)
	}

	machineLogger := NewMachineLogger(
		map[string]statuslogger.StatusLine{},
		sl,
	)

	machineLogger.initFromMachinePairs(machineTuples)

	poolSize := md.getPoolSize(len(machineTuples))
	var updateErr error

	leaseTuples := machineTuples
	if settings.outerMachines != nil {
		// Machines with leases from the outer attempt retain them. Replacements
		// and refreshed Machines whose lease acquisition failed need leases here.
		leaseTuples = lo.Filter(machineTuples, func(pair machinePairing, _ int) bool {
			return pair.oldMachine != nil && pair.oldMachine.LeaseNonce == ""
		})
	}
	if len(leaseTuples) > 0 {
		attempts := 0

		defer func() {
			span.SetAttributes(attribute.Int("lease_attempts", attempts))
		}()

		defer func() {
			// Release waits for in-flight refreshes. Cancel a stuck refresh
			// after one lease duration without canceling the DELETE requests.
			timer := time.AfterFunc(md.leaseTimeout, func() { cancelCause(context.DeadlineExceeded) })
			defer timer.Stop()
			err := md.releaseLeases(ctx, leaseTuples, machineLogger)
			if err != nil {
				fmt.Fprintln(md.io.ErrOut, "Failed to release leases:", err)
				tracing.RecordErrorEvent(ctx, span, err)
			}
		}()

		first := -1
		if md.strategy == "rolling" && settings.outerMachines == nil && settings.pushForward {
			first = firstRollingLease(leaseTuples)
			settings.verifyLeases = first >= 0
		}
		for {
			err := md.acquireLeases(ctx, leaseTuples, poolSize, machineLogger, first)
			if err == nil {
				break
			}
			attempts += 1
			var missingTargetErr *missingLeaseTargetError
			if settings.pushForward && errors.As(err, &missingTargetErr) && ctx.Err() == nil {
				updateErr = fmt.Errorf("failed to acquire leases: %w", err)

				break
			}

			var unrecoverableErr *unrecoverableError
			if attempts > md.deployRetries || errors.As(err, &unrecoverableErr) || errors.Is(err, context.Canceled) {
				tracing.RecordErrorEvent(ctx, span, err)

				return fmt.Errorf("failed to acquire leases: %w", err)
			}
		}
	}

	if confirmOmissions {
		for i := range machineTuples {
			pair := &machineTuples[i]
			if pair.oldMachine != nil {
				continue
			}
			planned := pair.newMachine
			// A list omission alone never permits a create. Keep recovery
			// for a lease 404 or an original we deleted during replacement.
			progress, _ := md.updateProgress.Load(planned.ID)
			if progress == leaseNotFound || progress == targetRemoved {
				continue
			}
			if stage, ok := md.stagedReplacements.Load(planned.ID); ok {
				// The original may already be gone after a lost DELETE
				// reply. Resume the staged cutover with its original lease.
				if outer := settings.outerMachines[planned.ID]; !stage.(*stagedReplacement).destroyed && outer != nil && outer.LeaseNonce != "" {
					pair.oldMachine = outer
				}
				continue
			}
			nonce := planned.LeaseNonce
			if outer := settings.outerMachines[planned.ID]; outer != nil {
				nonce = outer.LeaseNonce
			}
			if nonce == "" {
				return fmt.Errorf("no lease for missing update target %s", planned.ID)
			}
			current, err := md.lookupOmittedTarget(ctx, planned, nonce)
			if err != nil {
				return err
			}
			if _, applied := progress.(appliedUpdate); applied && !hasDeployUpdate(current.Config, planned.Config) && !compareConfigs(ctx, current.Config, planned.Config) {
				return fmt.Errorf("cannot confirm applied update on Machine %s", planned.ID)
			}
			pair.oldMachine = current
			if settings.outerMachines == nil {
				// The outer attempt owns the lease and the pre-deploy snapshot.
				planned.LeaseNonce = ""
				pair.originalMachine = current
				oldMachines[planned.ID] = current
				oldAppState.Machines = append(oldAppState.Machines, current)
			}
		}
	}

	machPairByProcessGroup := lo.GroupBy(machineTuples, func(machPair machinePairing) string {
		if machPair.oldMachine != nil {
			return machPair.oldMachine.ProcessGroup()
		} else if machPair.newMachine != nil {
			return machPair.newMachine.ProcessGroup()
		} else {
			return ""
		}
	})

	if updateErr == nil {
		// Check the refreshed plan before starting sibling updates.
		for _, pair := range machineTuples {
			current := pair.oldMachine
			expected := md.acceptedVersion(pair)
			if current == nil || expected == "" || current.Version == expected {
				continue
			}
			// Only guard reuse. An update that rolled back to its old config
			// still needs to be retried.
			if hasDeployUpdate(current.Config, pair.newMachine.Config) || compareConfigs(ctx, current.Config, pair.newMachine.Config) {
				return &unrecoverableError{err: fmt.Errorf("Machine %s update was superseded: expected version %s, found %s", current.ID, expected, current.Version)}
			}
		}
		if settings.verifyLeases {
			if err := md.verifyRollingLeases(ctx, machineTuples, poolSize); err != nil {
				return err
			}
		}
		// Rebuild before each parallel batch. A sibling may have disappeared
		// during recovery, or its refreshed config may now require detachment.
		md.beginReplacementBatch(oldMachines)
		for _, pair := range machineTuples {
			if stage, ok := md.stagedReplacements.Load(pair.plannedID); ok {
				// A previous attempt may already have deleted the original.
				md.replacements.peers.recordUnleased(stage.(*stagedReplacement).machine)
				continue
			}
			current := pair.oldMachine
			if current == nil || current.LeaseNonce == "" || pair.newMachine == nil {
				continue
			}
			if hasDeployUpdate(current.Config, pair.newMachine.Config) {
				// Every strategy reuses an applied update under its lease.
				md.replacements.peers.record(current)
			} else {
				md.recordCreateFirst(current, pair.newMachine.Config)
			}
		}
		// Phase one leaves its peers untouched but unleased. Confirm them
		// before a destructive fallback, even if the list included them.
		for _, peer := range settings.canaryPeers {
			if peer.ID != newAppState.Machines[0].ID {
				current := oldMachines[peer.ID]
				if current == nil {
					// A retry list can omit an untouched peer. Use the planned
					// ID only to request a live confirmation before deletion.
					current = peer
				}
				md.replacements.peers.recordUnleased(current)
			}
		}
		updateErr = md.updateMachineGroups(ctx, machPairByProcessGroup, machineLogger)
	}

	attempts := 0
	if updateErr != nil {
		var unrecoverableErr *unrecoverableError
		var missingTargetErr *missingLeaseTargetError
		if !settings.pushForward || errors.Is(updateErr, context.Canceled) ||
			(errors.As(updateErr, &unrecoverableErr) && !errors.As(updateErr, &missingTargetErr)) {
			tracing.RecordErrorEvent(ctx, span, updateErr)

			return updateErr
		}

		// if we fail to update the machines, we should push the state forward if possible
		for {
			defer func() {
				span.SetAttributes(attribute.Int("update_attempts", attempts))
			}()

			if attempts > md.deployRetries {
				fmt.Fprintln(md.io.ErrOut, "Failed to update machines:", updateErr)
				tracing.RecordErrorEvent(ctx, span, updateErr)

				return updateErr
			}

			currentState, err := md.appState(ctx, oldAppState)
			if err != nil {
				tracing.RecordErrorEvent(ctx, span, updateErr)

				return fmt.Errorf("failed to get current app state: %w", err)
			}
			if md.waitForReplacingMachinesToSettle(ctx, currentState, machineLogger) {
				currentState, err = md.appState(ctx, currentState)
				if err != nil {
					tracing.RecordErrorEvent(ctx, span, err)

					return fmt.Errorf("failed to refresh app state after waiting for replaces: %w", err)
				}
			}
			// sort machines by id so we always have the same order when retrying
			// This is needed for rolling deploys so we can start from the same machine
			sort.Slice(currentState.Machines, func(i, j int) bool {
				return currentState.Machines[i].ID < currentState.Machines[j].ID
			})
			err = md.updateMachinesWRecovery(ctx, originalAppState, currentState, newAppState, sl, updateMachineSettings{
				pushForward:      false,
				skipHealthChecks: settings.skipHealthChecks,
				skipSmokeChecks:  settings.skipSmokeChecks,
				outerMachines:    oldMachines,
				verifyLeases:     settings.verifyLeases,
				canaryPeers:      settings.canaryPeers,
			})
			if err == nil {
				break
			} else if ctx.Err() != nil {
				// A stored launch error may come from a canceled sibling. Only
				// cancellation of this deployment ends its recovery reads.
				tracing.RecordErrorEvent(ctx, span, updateErr)

				return context.Cause(ctx)
			} else {
				if errors.As(err, &unrecoverableErr) {
					tracing.RecordErrorEvent(ctx, span, updateErr)

					return err
				}
				fmt.Fprintln(md.io.ErrOut, "Failed to update machines:", err, "Retrying...")
			}
			attempts++
			if attempts <= md.deployRetries {
				backoff := retryBackoff(attempts)
				if md.deployRetryBackoff != nil {
					backoff = md.deployRetryBackoff(attempts)
				}
				select {
				case <-time.After(backoff):
				case <-ctx.Done():
					return context.Cause(ctx)
				}
			}
		}
	}

	return nil
}

func (md *machineDeployment) updateMachineGroups(ctx context.Context, machPairByProcessGroup map[string][]machinePairing, machineLogger *MachineLogger) error {
	pgroup := errgroup.Group{}
	pgroup.SetLimit(rollingStrategyMaxConcurrentGroups)

	for _, machineTuples := range machPairByProcessGroup {
		pgroup.Go(func() error {
			eg, ctx := errgroup.WithContext(ctx)
			isWarm := func(e machinePairing, _ int) bool {
				return e.plannedState == "started" || e.plannedState == "replacing" ||
					e.oldMachine != nil && (e.oldMachine.State == "started" || e.oldMachine.State == "replacing") ||
					e.newMachine != nil && (e.newMachine.State == "started" || e.newMachine.State == "replacing")
			}
			warmMachines := lo.Filter(machineTuples, isWarm)
			coldMachines := lo.Reject(machineTuples, isWarm)

			eg.Go(func() error {
				if len(coldMachines) == 0 {
					return nil
				}

				return md.updateProcessGroup(ctx, coldMachines, machineLogger, min(len(coldMachines), STOPPED_MACHINES_POOL_SIZE))
			})
			eg.Go(func() error {
				if len(warmMachines) == 0 {
					return nil
				}

				return md.updateProcessGroup(ctx, warmMachines, machineLogger, md.getPoolSize(len(warmMachines)))
			})

			err := eg.Wait()
			if err != nil {
				tracing.RecordErrorEvent(ctx, trace.SpanFromContext(ctx), err)
			}
			if err != nil && strings.Contains(err.Error(), "lease currently held by") {
				return &unrecoverableError{err: err}
			}

			return err
		})
	}

	return pgroup.Wait()
}

func isMissingLeaseTarget(err error) bool {
	var apiErr *flaps.FlapsError

	return errors.As(err, &apiErr) && apiErr.ResponseStatusCode == http.StatusNotFound
}

type missingLeaseTargetError struct {
	err error
}

func (e *missingLeaseTargetError) Error() string {
	return e.err.Error()
}

func (e *missingLeaseTargetError) Unwrap() error {
	return e.err
}

func (md *machineDeployment) updateProcessGroup(ctx context.Context, machineTuples []machinePairing, machineLogger *MachineLogger, poolSize int) error {
	ctx, span := tracing.GetTracer().Start(ctx, "update_process_group")
	defer span.End()

	if poolSize == 1 && len(machineTuples) > 1 {
		peers := make(regionalPeers)
		for _, pair := range machineTuples {
			if _, staged := md.stagedReplacements.Load(pair.plannedID); staged {
				continue
			}
			if m := pair.oldMachine; m != nil && m.LeaseNonce != "" && pair.newMachine != nil {
				peers.record(m)
			}
		}
		ctx = context.WithValue(ctx, serialPeersKey{}, peers)
	}

	group, gCtx := errgroup.WithContext(ctx)
	group.SetLimit(poolSize)

	for _, machPair := range machineTuples {
		originalMachine := machPair.originalMachine
		oldMachine := machPair.oldMachine
		newMachine := machPair.newMachine

		group.Go(func() error {
			// if both old and new machines are nil, we don't need to update anything
			if oldMachine == nil && newMachine == nil {
				span.AddEvent("Both old and new machines are nil")

				return nil
			}

			// Determine if the machine should be started after deployment. This is based
			// on the state of originalMachine, which was captured pre-deploy and won't
			// change during deploy recovery retries.
			skipLaunch := false
			if newMachine != nil {
				skipLaunch = shouldSkipLaunch(originalMachine, newMachine.Config)
			}

			// Use that same snapshot to judge a stopped update. If it was
			// missing, keep using the state from the latest read.
			var launchBasisState string
			switch {
			case originalMachine != nil:
				launchBasisState = originalMachine.State
			case oldMachine != nil:
				launchBasisState = oldMachine.State
			}

			var machineID string
			if oldMachine != nil {
				machineID = oldMachine.ID
			} else {
				machineID = newMachine.ID
			}

			sl := machineLogger.getLoggerFromID(machineID)

			if err := gCtx.Err(); err != nil {
				sl.LogStatus(statuslogger.StatusFailure, "skipping machine update due to earlier failure")

				return err
			}

			checkResult, ok := healthChecksPassed.Load(machPair.plannedID)
			// this shouldn't happen, we ensure that the machine is in the map but just in case
			if !ok {
				err := fmt.Errorf("no health checks stored for machine")
				sl.LogStatus(statuslogger.StatusFailure, err.Error())
				tracing.RecordErrorEvent(gCtx, span, err)

				return fmt.Errorf("failed to update machine %s: %w", machineID, err)
			}
			machineCheckResult := checkResult.(*healthcheckResult)

			err := md.updateMachineWChecks(gCtx, oldMachine, newMachine, skipLaunch, launchBasisState, sl, md.io, machineCheckResult, machPair.plannedID)
			if err != nil {
				sl.LogStatus(statuslogger.StatusFailure, err.Error())
				tracing.RecordErrorEvent(gCtx, span, err)

				return fmt.Errorf("failed to update machine %s: %w", machineID, err)
			}

			return nil
		})
	}

	if err := group.Wait(); err != nil {
		tracing.RecordErrorEvent(gCtx, span, err)

		return err
	}

	return nil
}

func (md *machineDeployment) checkRelistedMachine(ctx context.Context, current *fly.Machine) error {
	if progress, _ := md.updateProgress.Load(current.ID); progress == targetRemoved {
		return fmt.Errorf("removed Machine %s still listed during %s deployment", current.ID, md.strategy)
	}
	if _, uncertain := md.unconfirmedDeletes.Load(current.ID); !uncertain {
		return nil
	}

	lookup, cancel := context.WithTimeout(fly.WithoutHTTPRetries(ctx), 2*time.Second)
	defer cancel()
	live, err := md.flapsClient.Get(lookup, md.app.Name, current.ID)
	if err != nil {
		return fmt.Errorf("checking Machine %s after failed deletion: %w", current.ID, err)
	}
	if !persistentMachine(live) || live.ID != current.ID || live.Region != current.Region ||
		live.Version == "" || live.Version != current.Version {
		return fmt.Errorf("cannot confirm Machine %s after failed deletion", current.ID)
	}

	return lookup.Err()
}

func (md *machineDeployment) lookupOmittedTarget(ctx context.Context, planned *fly.Machine, nonce string) (*fly.Machine, error) {
	ctx, cancel := context.WithTimeout(ctx, md.waitTimeout)
	defer cancel()
	current, err := md.flapsClient.Get(ctx, md.app.Name, planned.ID)
	// Only recovery after a lease miss can fall back to creation. A
	// successful lease always requires a matching live Machine.
	if nonce == "" && (errors.Is(err, flaps.ErrFlapsNotFound) ||
		(err == nil && current != nil && current.ID == planned.ID && current.State == fly.MachineStateDestroyed)) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("refresh omitted Machine %s: %w", planned.ID, err)
	}
	if current == nil || current.ID != planned.ID || current.Version == "" ||
		(current.Version != planned.Version && !hasDeployUpdate(current.Config, planned.Config)) ||
		current.Region != planned.Region || current.HostStatus != fly.HostStatusOk || current.Config == nil ||
		!current.IsFlyAppsPlatform() || current.IsReleaseCommandMachine() || current.IsFlyAppsConsole() ||
		md.machineProcessGroup(current) != md.machineProcessGroup(planned) || planned.State == "replacing" ||
		(current.State != fly.MachineStateStarted && current.State != fly.MachineStateStopped && current.State != fly.MachineStateSuspended) {
		return nil, fmt.Errorf("could not confirm omitted Machine %s at version %s", planned.ID, planned.Version)
	}

	restored := *current
	restored.LeaseNonce = nonce

	return &restored, nil
}

// The lease response can reflect a version read before the grant. Check
// the version and nonce under the leases before any group starts writing.
// A missing lease here is not evidence that the Machine was deleted.
func (md *machineDeployment) verifyRollingLeases(ctx context.Context, pairs []machinePairing, poolSize int) error {
	var firstTransient sync.Once
	var transientErr error
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(poolSize)
	for _, pair := range pairs {
		m := pair.oldMachine
		if m == nil || m.ID != pair.plannedID {
			continue // Recovery is creating or has already accepted a replacement.
		}
		// A Machine that became unreachable during recovery can still
		// hold a lease from the outer attempt.
		original := pair.originalMachine
		if m.HostStatus == fly.HostStatusUnreachable && original != nil && original.HostStatus == fly.HostStatusUnreachable {
			continue
		}
		group.Go(func() error {
			readCtx, cancel := context.WithTimeout(ctx, md.leaseTimeout)
			defer cancel()
			lease, err := md.flapsClient.FindLease(readCtx, md.app.Name, m.ID)
			if err != nil {
				// A lost DELETE reply can leave a staged replacement waiting for
				// acknowledgement. Only a confirmed destroyed original can resume
				// without a lease. Cutover still requires a successful DELETE.
				stage, staged := md.stagedReplacements.Load(m.ID)
				if staged && stage.(*stagedReplacement).ready && m.LeaseNonce != "" && isMissingLeaseTarget(err) {
					current, getErr := md.flapsClient.Get(readCtx, md.app.Name, m.ID)
					if getErr == nil && current != nil && current.ID == m.ID && current.State == fly.MachineStateDestroyed {
						return nil
					}
				}

				checkErr := fmt.Errorf("checking lease for Machine %s: %w", m.ID, err)
				if !isMissingLeaseTarget(err) && flapsutil.IsTransientFlapsError(err) {
					// Let sibling checks finish so a lost lease or changed version
					// takes precedence over retrying a transient read.
					firstTransient.Do(func() { transientErr = checkErr })

					return nil
				}

				return checkErr
			}
			if lease == nil || lease.Data == nil || m.LeaseNonce == "" || lease.Data.Nonce != m.LeaseNonce {
				return fmt.Errorf("lost lease for Machine %s, rerun the deploy", m.ID)
			}
			if lease.Data.Version != m.Version || (m.Version != pair.newMachine.Version && !hasDeployUpdate(m.Config, pair.newMachine.Config)) {
				return fmt.Errorf("Machine %s changed while acquiring leases, rerun the deploy", m.ID)
			}

			return nil
		})
	}

	if err := group.Wait(); err != nil {
		return &unrecoverableError{err: err}
	}

	// Only an existing recovery loop can retry. Never write on a failed check.
	return transientErr
}

// Rolling deploys of the same set must agree on one lease before acquiring
// the rest in parallel. Otherwise each can renew leases the other needs.
func firstRollingLease(pairs []machinePairing) int {
	first, eligible := -1, 0
	for i, pair := range pairs {
		m := pair.oldMachine
		if m != nil && m.HostStatus == fly.HostStatusUnreachable {
			continue // acquireLeases skips this Machine.
		}
		if m == nil || pair.newMachine == nil || pair.newMachine.ID != m.ID || m.ID == "" || m.Version == "" || m.HostStatus != fly.HostStatusOk || m.LeaseNonce != "" {
			return -1
		}
		eligible++
		if first < 0 || m.ID < pairs[first].oldMachine.ID {
			first = i
		}
	}
	if eligible < 2 {
		return -1
	}

	return first
}

func (md *machineDeployment) acquireLeases(ctx context.Context, machineTuples []machinePairing, poolSize int, machToLogger *MachineLogger, first int) error {
	ctx, span := tracing.GetTracer().Start(ctx, "acquire_leases")
	defer span.End()

	var leaseErrorsMu sync.Mutex
	var missingTargetErr error
	var missingIDs []string
	var otherErr error
	if poolSize <= 0 {
		panic("pool size must be > 0")
	}

	acquire := func(machineTuple *machinePairing) error {
		var machine *fly.Machine
		if machineTuple.oldMachine != nil {
			machine = machineTuple.oldMachine
		} else if machineTuple.newMachine != nil {
			machine = machineTuple.newMachine
		} else {
			return nil
		}
		sl := machToLogger.getLoggerFromID(machine.ID)

		if machine.HostStatus == fly.HostStatusUnreachable {
			sl.LogStatus(statuslogger.StatusRunning, fmt.Sprintf("Skipped lease for unreachable machine %s", machine.ID))

			return nil
		}

		if machine.LeaseNonce != "" {
			sl.LogStatus(statuslogger.StatusRunning, fmt.Sprintf("Already have lease for %s", machine.ID))

			return nil
		}

		sl.LogStatus(statuslogger.StatusRunning, fmt.Sprintf("Acquiring lease for %s", machine.ID))

		// A nested lease retry supersedes the previous result, even on conflict.
		md.updateProgress.CompareAndDelete(machine.ID, leaseNotFound)
		lease, err := md.acquireMachineLease(ctx, machine.ID)
		if err != nil {
			sl.LogStatus(statuslogger.StatusFailure, fmt.Sprintf("Failed to acquire lease for %s: %v", machine.ID, err))
			leaseErrorsMu.Lock()
			if isMissingLeaseTarget(err) {
				missingIDs = append(missingIDs, machine.ID)
				missingTargetErr = errors.Join(missingTargetErr, err)
			} else {
				otherErr = errors.Join(otherErr, err)
			}
			leaseErrorsMu.Unlock()

			return nil
		}

		machine.LeaseNonce = lease.Data.Nonce
		if first >= 0 && (lease.Data.Version != machine.Version || machineTuple.newMachine.Version != machine.Version) {
			return &unrecoverableError{err: fmt.Errorf("Machine %s changed while acquiring leases, rerun the deploy", machine.ID)}
		}
		lm := mach.NewLeasableMachineWithExpiry(md.flapsClient, md.io, md.app.Name, machine, false, time.Unix(lease.Data.ExpiresAt, 0))
		machineTuple.leaseOwner = lm
		lm.StartBackgroundLeaseRefresh(ctx, md.leaseTimeout, md.leaseDelayBetween)
		// Phase one released its lease. Check the version under the new lease
		// before reusing a canary's checks, even if the list still matched.
		if md.strategy == "canary" && machine.Version != "" && machine.Version == md.acceptedVersion(*machineTuple) {
			readCtx, cancel := context.WithTimeout(ctx, md.leaseTimeout)
			defer cancel()
			if _, err := lm.VerifyLease(readCtx); err != nil {
				return &unrecoverableError{err: err}
			}
		}
		sl.LogStatus(statuslogger.StatusRunning, fmt.Sprintf("Acquired lease for %s", machine.ID))

		return nil
	}

	if first >= 0 {
		if err := acquire(&machineTuples[first]); err != nil {
			return err
		}
	}
	// A missing target still needs the other results for recovery. A hard
	// failure on the first lease must not leave us holding any other leases.
	if otherErr == nil {
		var leaseGroup errgroup.Group
		leaseGroup.SetLimit(poolSize)
		for i := range machineTuples {
			if i != first {
				leaseGroup.Go(func() error { return acquire(&machineTuples[i]) })
			}
		}
		if err := leaseGroup.Wait(); err != nil {
			return err
		}
	}
	if otherErr != nil {
		tracing.RecordError(ctx, span, otherErr, "failed to acquire leases")

		return otherErr
	}
	if missingTargetErr != nil {
		// Only a pure missing-target failure enables recovery. Don't
		// overwrite an applied update if a later lease fails.
		for _, id := range missingIDs {
			md.updateProgress.LoadOrStore(id, leaseNotFound)
		}
		err := &missingLeaseTargetError{err: missingTargetErr}
		tracing.RecordError(ctx, span, err, "lease targets disappeared")

		return err
	}

	return nil
}

func (md *machineDeployment) releaseLeases(ctx context.Context, machineTuples []machinePairing, machToLogger *MachineLogger) error {
	ctx = context.WithoutCancel(ctx)
	ctx, span := tracing.GetTracer().Start(ctx, "release_leases")
	defer span.End()

	leaseGroup := errgroup.Group{}
	leaseGroup.SetLimit(len(machineTuples))

	for _, machineTuple := range machineTuples {

		leaseGroup.Go(func() error {

			var machine *fly.Machine
			if machineTuple.oldMachine != nil {
				machine = machineTuple.oldMachine
			} else if machineTuple.newMachine != nil {
				machine = machineTuple.newMachine
			} else {
				return nil
			}

			if machine.LeaseNonce == "" {
				return nil
			}
			sl := machToLogger.getLoggerFromID(machine.ID)
			sl.LogStatus(statuslogger.StatusRunning, fmt.Sprintf("Clearing lease for %s", machine.ID))
			err := md.clearMachineLease(ctx, machine.ID, machine.LeaseNonce, machineTuple.leaseOwner)
			if err != nil {
				sl.LogStatus(statuslogger.StatusFailure, fmt.Sprintf("Failed to clear lease for %s: %v", machine.ID, err))

				return err
			}
			machine.LeaseNonce = ""

			sl.LogStatus(statuslogger.StatusSuccess, fmt.Sprintf("Cleared lease for %s", machine.ID))

			return nil
		})
	}

	if err := leaseGroup.Wait(); err != nil {
		tracing.RecordErrorEvent(ctx, span, err)

		return err
	}

	return nil
}

type unrecoverableError struct {
	err error
}

func (e *unrecoverableError) Error() string {
	return fmt.Sprintf("Unrecoverable error: %s", e.err)
}

func (e *unrecoverableError) Unwrap() error {
	return e.err
}

func compareConfigs(ctx context.Context, oldConfig, newConfig *fly.MachineConfig) bool {
	_, span := tracing.GetTracer().Start(ctx, "compare_configs")
	defer span.End()

	opt := cmp.Options{
		cmp.FilterPath(func(p cmp.Path) bool {
			switch p.Last().String() {
			case `["fly_flyctl_version"]`, `["` + deployUpdateIDMetadataKey + `"]`:
				return true
			default:
				return false
			}
		}, cmp.Ignore()),
		// Treat nil slices and empty slices as equal to avoid spurious diffs
		// from JSON roundtripping (e.g. API returns [] where flyctl sent nil).
		cmp.FilterValues(func(x, y interface{}) bool {
			return isEmptyOrNilSlice(x) && isEmptyOrNilSlice(y)
		}, cmp.Ignore()),
	}

	isEqual := cmp.Equal(oldConfig, newConfig, opt)
	span.SetAttributes(attribute.Bool("configs_equal", isEqual))

	return isEqual
}

func isEmptyOrNilSlice(v interface{}) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)

	return rv.Kind() == reflect.Slice && rv.Len() == 0
}

func (md *machineDeployment) updateMachineWChecks(ctx context.Context, oldMachine, newMachine *fly.Machine, skipLaunch bool, launchBasisState string, sl statuslogger.StatusLine, io *iostreams.IOStreams, healthcheckResult *healthcheckResult, plannedID string) error {
	ctx, span := tracing.GetTracer().Start(ctx, "update_machine_w_checks", trace.WithAttributes(
		attribute.Bool("smoke_checks", healthcheckResult.smokeChecksPassed),
		attribute.Bool("machine_checks", healthcheckResult.machineChecksPassed),
		attribute.Bool("regular_checks", healthcheckResult.regularChecksPassed),
	))
	defer span.End()

	var machine *fly.Machine
	var lease *fly.MachineLease

	var err error

	if staged, ok := md.stagedReplacements.Load(plannedID); ok && newMachine != nil {
		sl.LogStatus(statuslogger.StatusRunning, fmt.Sprintf("Resuming replacement for %s", plannedID))
		var original mach.LeasableMachine
		if oldMachine != nil {
			original = mach.NewLeasableMachine(md.flapsClient, md.io, md.app.Name, oldMachine, false)
		}
		machine, err = md.replaceMachineCreateFirst(ctx, plannedID, original, staged.(*stagedReplacement).input)
	} else {
		machine, lease, err = md.updateOrCreateMachine(ctx, oldMachine, newMachine, skipLaunch, sl)
	}
	if machine != nil && machine.ID != plannedID && (err == nil || oldMachine == nil) {
		// Keep the accepted identity and server-resolved config even if readiness
		// fails next. The old ID and unresolved volume selection cannot be reused.
		accepted := *machine
		// Replacement leases are released by updateMachineByReplace. Recovery
		// must acquire its own lease instead of carrying a nonce to another ID.
		accepted.LeaseNonce = ""
		md.recoveryMachines.Store(plannedID, &accepted)
	}

	// if machine is nil and the lease is nil, it means we don't need to check on this machine
	if err != nil || (machine == nil && lease == nil) {
		tracing.RecordErrorEvent(ctx, span, err)

		return err
	}

	md.updateProgress.Store(plannedID, appliedUpdate{version: machine.Version})
	checkErr := md.checkUpdatedMachine(ctx, oldMachine, machine, skipLaunch, launchBasisState, sl, io, healthcheckResult)
	if lease != nil {
		// A fallback create owns this lease only for its readiness checks.
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mach.LeaseRequestTimeout)
		defer cancel()
		if releaseErr := md.flapsClient.ReleaseLease(releaseCtx, md.app.Name, machine.ID, lease.Data.Nonce); releaseErr != nil && !strings.Contains(releaseErr.Error(), "lease not found") {
			fmt.Fprintf(md.io.ErrOut, "Failed to release create lease on %s: %v\n", machine.ID, releaseErr)
		}
	}

	if checkErr == nil {
		md.replacements.completed(ctx, oldMachine, machine, oldMachine != nil && oldMachine.LeaseNonce != "")
	}

	return checkErr
}

func (md *machineDeployment) checkUpdatedMachine(ctx context.Context, oldMachine, machine *fly.Machine, skipLaunch bool, launchBasisState string, sl statuslogger.StatusLine, io *iostreams.IOStreams, healthcheckResult *healthcheckResult) (err error) {
	ctx, span := tracing.GetTracer().Start(ctx, "deployment_readiness", trace.WithAttributes(
		attribute.String("machine.ID", machine.ID),
		attribute.Bool("deployment.skip_health_checks", md.skipHealthChecks),
		attribute.Bool("deployment.skip_smoke_checks", md.skipSmokeChecks),
	))
	defer func() {
		tracing.RecordError(ctx, span, err, "machine readiness failed")
		span.End()
	}()

	lm := mach.NewLeasableMachine(md.flapsClient, io, md.app.Name, machine, false)

	span.SetAttributes(attribute.Bool("should_start", !skipLaunch))

	inPlaceUpdate := oldMachine != nil && oldMachine.ID == machine.ID && oldMachine.Version != machine.Version
	readinessCtx := ctx
	waitTimeout := md.waitTimeout
	if inPlaceUpdate {
		var cancel context.CancelFunc
		readinessCtx, cancel, waitTimeout = mach.ResolveWaitTimeoutContext(ctx, waitTimeout, false)
		defer cancel()
	}
	checkReadiness := !healthcheckResult.machineChecksPassed || !healthcheckResult.smokeChecksPassed
	if inPlaceUpdate && (skipLaunch || !checkReadiness) {
		waitErr := lm.WaitForState(readinessCtx, "settled", waitTimeout, mach.WithVersion(machine.Version))
		if _, err := mach.VerifyUpdateApplied(readinessCtx, md.flapsClient, md.app.Name, oldMachine, machine, waitErr); err != nil {
			return err
		}
	} else if checkReadiness {
		sl.LogStatus(statuslogger.StatusRunning, fmt.Sprintf("Waiting for machine %s to reach a good state", machine.ID))
		var waitOpts []mach.WaitOption
		if oldMachine != nil && oldMachine.ID == machine.ID {
			waitOpts = append(waitOpts, mach.WithVersion(machine.Version))
		}
		state, err := waitForMachineState(readinessCtx, lm, []string{"stopped", "started", "suspended"}, waitTimeout, sl, waitOpts...)
		if inPlaceUpdate {
			_, err = mach.VerifyUpdateApplied(readinessCtx, md.flapsClient, md.app.Name, oldMachine, machine, err)
		}
		if err != nil {
			tracing.RecordErrorEvent(ctx, span, err)

			return err
		}
		if state == fly.MachineStateStopped && oldMachine != nil && machine.Version != "" &&
			supportsPreservedStoppedUpdate(md.strategy, launchBasisState) &&
			md.readPreservedStoppedUpdate(ctx, machine.ID, machine.Version) {
			sl.LogStatus(statuslogger.StatusSuccess, fmt.Sprintf("Machine %s was updated and left stopped", machine.ID))

			return nil
		}
	}

	if skipLaunch {
		sl.LogStatus(statuslogger.StatusSuccess, fmt.Sprintf("Machine %s is now in a good state", machine.ID))

		return nil
	}

	md.warnAboutIncorrectListenAddress(ctx, lm)

	if !healthcheckResult.smokeChecksPassed {
		sl.LogStatus(statuslogger.StatusRunning, fmt.Sprintf("Running smoke checks on machine %s", machine.ID))
		err = md.doSmokeChecks(ctx, lm, false)
		if err != nil {
			tracing.RecordErrorEvent(ctx, span, err)

			return &unrecoverableError{err: err}
		}
		healthcheckResult.smokeChecksPassed = true
	}

	if !healthcheckResult.machineChecksPassed {
		sl.LogStatus(statuslogger.StatusRunning, fmt.Sprintf("Running machine checks on machine %s", machine.ID))
		err = md.runTestMachines(ctx, machine, sl)
		if err != nil {
			err := &unrecoverableError{err: err}
			tracing.RecordErrorEvent(ctx, span, err)

			return err
		}
		healthcheckResult.machineChecksPassed = true
	}

	if !healthcheckResult.regularChecksPassed {
		sl.LogStatus(statuslogger.StatusRunning, fmt.Sprintf("Checking health of machine %s", machine.ID))
		err = lm.WaitForHealthchecksToPass(ctx, md.waitTimeout)
		if err != nil {
			err := &unrecoverableError{err: err}
			tracing.RecordErrorEvent(ctx, span, err)

			return err
		}
		healthcheckResult.regularChecksPassed = true
	}

	sl.LogStatus(statuslogger.StatusSuccess, fmt.Sprintf("Machine %s is now in a good state", machine.ID))

	return nil
}

func (md *machineDeployment) updateOrCreateMachine(ctx context.Context, oldMachine, newMachine *fly.Machine, skipLaunch bool, sl statuslogger.StatusLine) (*fly.Machine, *fly.MachineLease, error) {
	ctx, span := tracing.GetTracer().Start(ctx, "update_or_create_machine")
	defer span.End()

	if oldMachine != nil {
		span.AddEvent("Old machine exists")
		if newMachine == nil {
			span.AddEvent("Destroying old machine")
			sl.LogStatus(statuslogger.StatusRunning, fmt.Sprintf("Destroying machine %s", oldMachine.ID))

			err := md.destroyMachine(ctx, oldMachine.ID, oldMachine.LeaseNonce)
			tracing.RecordErrorEvent(ctx, span, err)

			sl.LogStatus(statuslogger.StatusRunning, fmt.Sprintf("Destroyed machine %s", oldMachine.ID))

			return nil, nil, err
		} else {
			span.AddEvent("Updating old machine")
			sl.LogStatus(statuslogger.StatusRunning, fmt.Sprintf("Updating machine config for %s", oldMachine.ID))
			machine, err := md.updateMachineConfig(ctx, oldMachine, newMachine.Config, sl, newMachine.State == "replacing", skipLaunch)
			if err != nil {
				tracing.RecordErrorEvent(ctx, span, err)

				return oldMachine, nil, err
			}
			sl.LogStatus(statuslogger.StatusRunning, fmt.Sprintf("Updated machine config for %s", oldMachine.ID))

			return machine, nil, nil
		}
	} else if newMachine != nil {
		span.AddEvent("Creating a new machine")
		sl.LogStatus(statuslogger.StatusRunning, fmt.Sprintf("Creating machine for %s", newMachine.ID))
		machine, err := md.createMachine(ctx, newMachine.Config, newMachine.Region, skipLaunch)
		if err != nil {
			tracing.RecordErrorEvent(ctx, span, err)

			return nil, nil, err
		}

		sl.LogStatus(statuslogger.StatusRunning, fmt.Sprintf("Acquiring lease for %s", newMachine.ID))
		lease, err := md.acquireMachineLease(ctx, machine.ID)
		if err != nil {
			tracing.RecordErrorEvent(ctx, span, err)

			// Launch succeeded. Recovery still needs its ID when leasing fails.
			return machine, nil, err
		}
		sl.LogStatus(statuslogger.StatusRunning, fmt.Sprintf("Acquired lease for %s", newMachine.ID))

		return machine, lease, nil
	} else {
		// both old and new machines are nil, so just a noop
		return nil, nil, nil
	}
}

func (md *machineDeployment) destroyMachine(ctx context.Context, machineID string, lease string) error {
	err := md.flapsClient.Destroy(ctx, md.app.Name, fly.RemoveMachineInput{
		ID:   machineID,
		Kill: true,
	}, lease)
	if err != nil {
		return err
	}

	return nil
}

func (md *machineDeployment) clearMachineLease(ctx context.Context, machID, leaseNonce string, owner mach.LeasableMachine) error {
	// TODO: remove this when the flaps retry work is done
	attempts := 0
	for {
		var err error
		if attempts == 0 && owner != nil {
			// Serialize release with the refresher. A late refresh can recreate a cleared lease.
			err = owner.ReleaseLease(ctx)
		} else {
			// Cleanup runs without the deploy deadline. Bound each direct DELETE.
			attemptCtx, cancel := context.WithTimeout(ctx, mach.LeaseRequestTimeout)
			err = md.flapsClient.ReleaseLease(attemptCtx, md.app.Name, machID, leaseNonce)
			cancel()
		}
		if err == nil {
			return nil
		}
		attempts += 1
		if attempts > 5 {
			return err
		}
		time.Sleep(1 * time.Second)
	}
}

// returns when the machine is in one of the possible states, or after passing the timeout threshold
func waitForMachineState(ctx context.Context, lm mach.LeasableMachine, possibleStates []string, timeout time.Duration, sl statuslogger.StatusLine, waitOpts ...mach.WaitOption) (string, error) {
	ctx, span := tracing.GetTracer().Start(ctx, "wait_for_machine_state", trace.WithAttributes(
		attribute.StringSlice("possible_states", possibleStates),
	))
	defer span.End()

	ctx, cancel := context.WithTimeoutCause(ctx, timeout, fmt.Errorf("waiting for deployment machine state: %w", context.DeadlineExceeded))
	defer cancel()

	var mutex sync.Mutex

	var waitErr error
	numCompleted := 0
	var successfulState string

	for _, state := range possibleStates {
		go func() {
			err := lm.WaitForState(ctx, state, timeout, waitOpts...)
			mutex.Lock()
			defer func() {
				numCompleted += 1
				mutex.Unlock()
			}()

			if successfulState != "" {
				return
			}
			if err != nil {
				waitErr = err
			} else {
				sl.LogStatus(statuslogger.StatusRunning, fmt.Sprintf("Machine %s reached %s state", lm.Machine().ID, state))
				successfulState = state
			}
		}()
	}

	// TODO(billy): i'm sure we can use channels here
	for {
		mutex.Lock()
		if successfulState != "" || numCompleted == len(possibleStates) {
			defer mutex.Unlock()
			if successfulState != "" {
				span.SetAttributes(attribute.String("state", successfulState))

				return successfulState, nil
			}

			if waitErr != nil {
				tracing.RecordErrorEvent(ctx, span, waitErr)
			}

			return successfulState, waitErr
		}
		mutex.Unlock()

		time.Sleep(1 * time.Second)
	}
}

// waitForReplacingMachinesToSettle gives in-flight updates up to waitTimeout to
// finish. It reports whether the caller should refresh its Machine snapshot.
// The next update attempt handles Machines that are still replacing.
func (md *machineDeployment) waitForReplacingMachinesToSettle(ctx context.Context, state *AppState, machineLogger *MachineLogger) bool {
	stableStates := []string{fly.MachineStateStarted, fly.MachineStateStopped, fly.MachineStateSuspended}
	var wg sync.WaitGroup
	waited := false
	for _, m := range state.Machines {
		if m.State != "replacing" {
			continue
		}
		sl := machineLogger.getLoggerFromID(m.ID)
		if sl == nil {
			// Not a machine we're tracking in this deploy; nothing to log against.
			continue
		}

		waited = true
		wg.Go(func() {
			sl.LogStatus(statuslogger.StatusRunning, fmt.Sprintf("Waiting for in-flight replace of %s to settle", m.ID))
			lm := mach.NewLeasableMachine(md.flapsClient, md.io, md.app.Name, m, false)
			_, _ = waitForMachineState(ctx, lm, stableStates, md.waitTimeout, sl)
		})
	}
	wg.Wait()

	return waited
}

// retryBackoff returns the delay before the Nth (1-based) recovery retry. It grows
// exponentially and is capped so a run of retries can't stall a deploy indefinitely.
func retryBackoff(attempt int) time.Duration {
	const base = 1 * time.Second
	const maxBackoff = 15 * time.Second

	if attempt < 1 {
		attempt = 1
	}

	return min(base<<min(attempt-1, 4), maxBackoff)
}

func (md *machineDeployment) acquireMachineLease(ctx context.Context, machID string) (*fly.MachineLease, error) {
	leaseTimeout := int(md.leaseTimeout.Seconds())
	lease, err := md.flapsClient.AcquireLease(ctx, md.app.Name, machID, &leaseTimeout)
	if err != nil {
		// TODO: tell users how to manually clear the lease
		// TODO: have a flag to automatically clear the lease
		if strings.Contains(err.Error(), "failed to get lease") {
			return nil, &unrecoverableError{err: err}
		} else {
			return nil, err
		}
	}

	if lease == nil || lease.Data == nil || lease.Data.Nonce == "" {
		return nil, &unrecoverableError{err: fmt.Errorf("missing lease nonce for Machine %s", machID)}
	}

	return lease, nil
}

func hasDeployUpdate(current, desired *fly.MachineConfig) bool {
	if current == nil || desired == nil {
		return false
	}
	id := desired.Metadata[deployUpdateIDMetadataKey]
	return id != "" && current.Metadata[deployUpdateIDMetadataKey] == id
}

func (md *machineDeployment) updateMachineConfig(ctx context.Context, oldMachine *fly.Machine, newMachineConfig *fly.MachineConfig, sl statuslogger.StatusLine, shouldReplace bool, skipLaunch bool) (*fly.Machine, error) {
	ctx, span := tracing.GetTracer().Start(ctx, "update_machine_config")
	defer span.End()
	if hasDeployUpdate(oldMachine.Config, newMachineConfig) {
		sl.LogStatus(statuslogger.StatusRunning, fmt.Sprintf("Found previously applied update for %s", oldMachine.ID))

		return oldMachine, nil
	}
	if compareConfigs(ctx, oldMachine.Config, newMachineConfig) {
		return oldMachine, nil
	}

	input, err := md.launchInputForUpdate(oldMachine)
	if err != nil {
		return nil, err
	}
	input.Config = newMachineConfig
	input.ImagePins = md.imagePins(newMachineConfig)
	input.RequiresReplacement = input.RequiresReplacement || shouldReplace
	input.SkipLaunch = skipLaunch

	lm := mach.NewLeasableMachine(md.flapsClient, md.io, md.app.Name, oldMachine, false)
	entry := &machineUpdateEntry{
		leasableMachine: lm,
		launchInput:     input,
	}
	err = md.updateMachine(ctx, entry, sl)
	if err != nil {
		return nil, err
	}

	return entry.leasableMachine.Machine(), nil
}

func (md *machineDeployment) createMachine(ctx context.Context, machConfig *fly.MachineConfig, region string, skipLaunch bool) (*fly.Machine, error) {
	machine, err := md.launchPlannedMachine(ctx, fly.LaunchMachineInput{
		ImagePins:  md.imagePins(machConfig),
		Config:     machConfig,
		Region:     region,
		SkipLaunch: skipLaunch,
	})
	if err != nil {
		return nil, err
	}

	return machine, nil
}

// A failed dial never sent the request. A response timeout, read failure, or
// cancellation can arrive after the server has committed the change.
func failedBeforeSend(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

func machineWriteOutcomeUnknown(err error) bool {
	var response *flaps.FlapsError
	if errors.As(err, &response) && response.ResponseStatusCode >= 400 && response.ResponseStatusCode < 500 {
		return response.ResponseStatusCode == 408
	}
	return err != nil && !failedBeforeSend(err)
}

func (md *machineDeployment) launchPlannedMachine(ctx context.Context, input fly.LaunchMachineInput) (*fly.Machine, error) {
	m, err := md.flapsClient.Launch(fly.WithoutHTTPRetries(ctx), md.app.Name, input)
	if machineWriteOutcomeUnknown(err) && input.Config != nil {
		if tag := input.Config.Metadata[deployUpdateIDMetadataKey]; tag != "" {
			err = fmt.Errorf("could not confirm Machine for launch %s: %w", tag, err)
			md.pendingLaunches.Store(tag, err)
		}
	}

	if !md.restartOnly && isRegionRefusal(ctx, err) {
		return m, &unrecoverableError{err: flyerr.WithSuggestion(err, replacementRegionAdvice)}
	}

	return m, withMachineLimitAdvice(err, orgWideLimitNote)
}
