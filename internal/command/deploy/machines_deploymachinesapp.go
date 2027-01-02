package deploy

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/avast/retry-go/v4"
	"github.com/cenkalti/backoff/v5"
	"github.com/miekg/dns"
	"github.com/oklog/ulid/v2"
	"github.com/samber/lo"
	"github.com/sourcegraph/conc/pool"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/deploy/statics"
	machcmd "github.com/superfly/flyctl/internal/command/machine"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/requestauth"
	"github.com/superfly/flyctl/internal/statuslogger"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/terminal"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/net/http/httpproxy"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
)

type ProcessGroupsDiff struct {
	machinesToRemove      []machine.LeasableMachine
	groupsToRemove        map[string]int
	groupsNeedingMachines map[string]bool
}

func (md *machineDeployment) DeployMachinesApp(ctx context.Context) error {
	ctx = requestauth.WithOrganizations(ctx, uint64(md.app.Organization.InternalNumericID))
	ctx, span := tracing.GetTracer().Start(ctx, "deploy_machines")
	defer span.End()

	// Keep the deployment cause when ctx is replaced for interruption cleanup.
	deploymentCtx := ctx
	onInterruptContext := context.WithoutCancel(ctx)

	// TODO(allison): Ensure that if we *aren't* using tigris here, we remove the previously attached bucket from
	//                the app's services (if one exists).
	//
	// Restarts reuse each Machine's deployed statics without bucket access.
	if !md.restartOnly && md.staticsUseTigris(ctx) {
		fullOrg, err := md.uiexClient.GetOrganization(ctx, md.app.Organization.Slug)
		if err != nil {
			return command.WithLookupTimeout(ctx, "organization", err)
		}

		md.tigrisStatics = statics.Deployer(md.appConfig, md.app, fullOrg, md.releaseVersion)
		if err := md.tigrisStatics.Configure(ctx); err != nil {
			return err
		}
	}

	if err := md.updateReleaseInBackend(ctx, "running", nil); err != nil {
		tracing.RecordError(ctx, span, err, "failed to update release")

		return fmt.Errorf("failed to set release status to 'running': %w", err)
	}

	var err error
	if md.tigrisStatics != nil && !md.restartOnly {
		// Only consider paths from the Machines selected for this deployment.
		var previous []*fly.Static
		for _, m := range md.machineSet.GetMachines() {
			if cfg := m.Machine().Config; cfg != nil {
				previous = append(previous, cfg.Statics...)
			}
		}
		err = md.tigrisStatics.Push(ctx, previous...)
	}

	// A running release needs a terminal status even when the upload
	// fails before the first Machine can be updated.
	staticsFailed := err != nil
	if !staticsFailed {
		if md.restartOnly {
			err = md.restartMachinesApp(ctx)
		} else {
			err = md.deployMachinesApp(ctx)
		}
	}

	var status string
	metadata := &fly.ReleaseMetadata{
		PostDeploymentInfo: fly.PostDeploymentInfo{
			FlyctlVersion: buildinfo.Info().Version.String(),
		},
	}

	switch {
	case err == nil:
		status = "complete"
	case errors.Is(err, context.Canceled):
		// Provide an extra second to try to update the release status.
		status = "interrupted"
		var cancel func()
		ctx, cancel = context.WithTimeoutCause(onInterruptContext, time.Second, fmt.Errorf("updating deployment release after interruption: %w", context.DeadlineExceeded))
		defer cancel()
	case staticsFailed:
		status = "failed"
		// Keep local paths and storage errors out of release metadata.
		metadata.PostDeploymentInfo.Error = "failed to upload statics to Tigris"
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(onInterruptContext, 5*time.Second)
		defer cancel()
	default:
		metadata.PostDeploymentInfo.Error = err.Error()
		status = "failed"
	}

	finalizationCtx, finalizationSpan := tracing.GetTracer().Start(ctx, "finalize_deployment", trace.WithAttributes(
		attribute.Bool("deployment.skip_dns_checks", md.skipDNSChecks),
	))

	if updateErr := md.updateReleaseInBackend(finalizationCtx, status, metadata); updateErr != nil {
		tracing.RecordError(finalizationCtx, finalizationSpan, updateErr, "failed to finalize release")
		if err == nil {
			// Deployment succeeded, but we couldn't update the release status
			// This is not critical enough to fail the entire deployment
			terminal.Warnf("failed to set final release status after successful deployment: %v\n", updateErr)
		} else {
			terminal.Warnf("failed to set final release status after deployment failure: %v\n", updateErr)
		}
	}

	// no need to run dns checks if the deployment failed
	if !md.skipDNSChecks && err == nil {
		if err := md.checkDNS(finalizationCtx, "8.8.8.8:53"); err != nil {
			tracing.RecordError(finalizationCtx, finalizationSpan, err, "DNS checks failed")
			terminal.Warnf("DNS checks failed: %v\n", err)
		}
	}

	finalizationSpan.End()

	if len(md.secondMachineGroups) > 0 {
		fmt.Fprintln(md.io.Out, singleMachineHint(md.app.Name, lo.Uniq(md.secondMachineGroups), err != nil, md.colorize.Purple))
	}

	if err != nil {
		tracing.RecordError(deploymentCtx, span, err, "failed to deploy machines")
	}

	// When FLY_EMIT_RELEASE_JSON is set, emit a JSON line to stdout with the
	// release ID and version created for this deployment. This lets callers
	// (e.g. flyctl-deployer) reliably capture the exact release without a
	// separate API call that could race with concurrent deployments.
	if err == nil && os.Getenv("FLY_EMIT_RELEASE_JSON") != "" {
		type releaseJSON struct {
			ID       string `json:"id"`
			Version  int    `json:"version"`
			ImageRef string `json:"image_ref"`
		}
		if data, jsonErr := json.Marshal(releaseJSON{
			ID:       md.releaseId,
			Version:  md.releaseVersion,
			ImageRef: md.img,
		}); jsonErr == nil {
			fmt.Fprintf(md.io.Out, "%s\n", data)
		}
	}

	return withVolumePlacementCapacitySuggestion(err)
}

const volumePlacementCapacitySuggestion = "There isn't enough capacity on the hosts holding the available volumes to create one or more Machines. " +
	"Try again later, or use `fly volume create` to add a new, empty volume with the configured name in the affected region, then deploy again."

func withVolumePlacementCapacitySuggestion(err error) error {
	if flapsutil.HasErrorStatusCode(err, flapsutil.VolumePlacementCapacityStatus) {
		return flyerr.WithSuggestion(err, volumePlacementCapacitySuggestion)
	}

	return err
}

// isHostDeploysDisabled reports whether flyd refused the update because
// deploys to the Machine's host are disabled.
func isHostDeploysDisabled(err error) bool {
	return strings.Contains(err.Error(), "deploys to this host are temporarily disabled")
}

// stopRetryingRefusedUpdate marks err unrecoverable when the Machines API
// refused the update's config or image, or the organization's plan doesn't
// allow it. Sending the same update again gets the same answer.
func stopRetryingRefusedUpdate(err error) error {
	var apiErr *flaps.FlapsError
	if !errors.As(err, &apiErr) {
		return err
	}

	refused := apiErr.ResponseStatusCode == http.StatusUnprocessableEntity
	if apiErr.ResponseStatusCode == http.StatusBadRequest {
		// A 400 can also be a registry rate limit or a failed lookup, which
		// may pass. Only match the refusals that can't.
		msg := apiErr.Error()
		refused = strings.HasPrefix(msg, "invalid config.") ||
			strings.HasPrefix(msg, "unsupported image: image config is ") ||
			msg == "http: request body too large"
	}
	if !refused {
		return err
	}

	return &unrecoverableError{err: err}
}

func (md *machineDeployment) updateMachine(ctx context.Context, e *machineUpdateEntry, sl statuslogger.StatusLine) error {
	ctx, span := tracing.GetTracer().Start(ctx, "update_machine", trace.WithAttributes(
		attribute.String("id", e.launchInput.ID),
		attribute.Bool("requires_replacement", e.launchInput.RequiresReplacement),
	))
	defer span.End()

	fmtID := e.leasableMachine.FormattedMachineId()

	replaceMachine := func() error {
		sl.Logf("Replacing %s by new machine", fmtID)
		if err := md.updateMachineByReplace(ctx, e); err != nil {
			return err
		}
		sl.Logf("Created machine %s", fmtID)

		return nil
	}

	if e.launchInput.RequiresReplacement {
		return replaceMachine()
	}

	sl.Logf("Updating %s", fmtID)
	if err := md.updateMachineInPlace(ctx, e); err != nil {
		switch {
		case len(e.leasableMachine.Machine().Config.Mounts) > 0:
			// The attached volume pins the update and any replacement to this host.
			if flaps.CapacityScopeOf(err) == flaps.CapacityScopeHost {
				const suggestion = "An attached volume pins this Machine to its current host. " +
					"Retry when the host has capacity, or migrate the workload and its data to another host."
				return &unrecoverableError{err: flyerr.WithSuggestion(err, suggestion)}
			}
			if isHostDeploysDisabled(err) {
				// Deploys stay disabled for hours, so retrying the deploy
				// can't help; flyd's message explains how to move the Machine.
				return &unrecoverableError{err: err}
			}

			return stopRetryingRefusedUpdate(err)
		case strings.Contains(err.Error(), "could not reserve resource for machine"),
			isHostDeploysDisabled(err):
			err := replaceMachine()
			if err != nil {
				tracing.RecordErrorEvent(ctx, span, err)
			}

			return err
		default:
			tracing.RecordErrorEvent(ctx, span, err)

			return stopRetryingRefusedUpdate(err)
		}
	}

	return nil
}

func (md *machineDeployment) waitForMachine(ctx context.Context, e *machineUpdateEntry, launchBasisState string, sl statuslogger.StatusLine) (err error) {
	lm := e.leasableMachine
	target := lm.Machine()
	previous := e.previousMachine
	if previous != nil && (previous.ID != target.ID || previous.Version == target.Version) {
		previous = nil
	}
	ctx, span := tracing.GetTracer().Start(ctx, "deployment_readiness", trace.WithAttributes(
		attribute.String("machine.ID", lm.Machine().ID),
		attribute.Bool("deployment.skip_health_checks", md.skipHealthChecks),
		attribute.Bool("deployment.skip_smoke_checks", md.skipSmokeChecks),
	))
	defer func() {
		tracing.RecordError(ctx, span, err, "machine readiness failed")
		span.End()
	}()
	readinessCtx := ctx
	waitTimeout := md.waitTimeout
	if previous != nil {
		var cancel context.CancelFunc
		readinessCtx, cancel, waitTimeout = machine.ResolveWaitTimeoutContext(ctx, waitTimeout, false)
		defer cancel()
	}
	if previous != nil && (e.launchInput.SkipLaunch || md.skipHealthChecks) {
		waitErr := lm.WaitForState(readinessCtx, "settled", waitTimeout, machine.WithVersion(target.Version))
		if _, err := machine.VerifyUpdateApplied(readinessCtx, md.flapsClient, md.app.Name, previous, target, waitErr); err != nil {
			return suggestChangeWaitTimeout(err, "wait-timeout")
		}
	}
	if e.launchInput.SkipLaunch {
		return nil
	}

	if !md.skipHealthChecks {
		var waitOpts []machine.WaitOption
		if previous != nil {
			waitOpts = append(waitOpts, machine.WithVersion(target.Version))
		}
		preservedStopped, err := md.waitForStartedOrPreservedStoppedUpdate(readinessCtx, lm, launchBasisState, waitTimeout, previous, waitOpts...)
		if previous != nil && !preservedStopped {
			_, err = machine.VerifyUpdateApplied(readinessCtx, md.flapsClient, md.app.Name, previous, target, err)
		}
		if err != nil {
			err = suggestChangeWaitTimeout(err, "wait-timeout")

			return err
		}
		if preservedStopped {
			sl.LogStatus(statuslogger.StatusSuccess, fmt.Sprintf("Machine %s was updated and left stopped", lm.Machine().ID))

			return nil
		}

		if err := md.runTestMachines(ctx, e.leasableMachine.Machine(), sl); err != nil {
			return err
		}
	}

	if err := md.doSmokeChecks(ctx, lm, true); err != nil {
		return err
	}

	if !md.skipHealthChecks {
		// FIXME: combine this wait with the wait for start as one update line (or two per in noninteractive case)
		if err := lm.WaitForHealthchecksToPass(ctx, md.waitTimeout); err != nil {
			md.warnAboutIncorrectListenAddress(ctx, lm)
			err = suggestChangeWaitTimeout(err, "wait-timeout")

			return err
		}
	}

	md.warnAboutIncorrectListenAddress(ctx, lm)

	return nil
}

// restartMachinesApp only restarts existing machines but updates their release metadata
func (md *machineDeployment) restartMachinesApp(ctx context.Context) error {
	ctx, span := tracing.GetTracer().Start(ctx, "restart_machines")
	defer span.End()

	var jerr error
	machineUpdateEntries := lo.Map(md.machineSet.GetMachines(), func(lm machine.LeasableMachine, _ int) *machineUpdateEntry {
		launchInput, err := md.launchInputForRestart(lm.Machine())
		if err != nil {
			jerr = errors.Join(jerr, err)

			return nil
		}

		return &machineUpdateEntry{leasableMachine: lm, launchInput: launchInput}
	})
	if jerr != nil {
		return jerr
	}

	return md.updateExistingMachines(ctx, machineUpdateEntries)
}

func (md *machineDeployment) inferCanaryGuest(processGroup string) *fly.MachineGuest {
	canaryGuest := md.machineGuest
	for _, lm := range md.machineSet.GetMachines() {
		// Unreachable hosts can return only incomplete_config.
		cfg := lm.Machine().GetConfig()
		if cfg == nil || cfg.ProcessGroup() != processGroup || cfg.Guest == nil {
			continue
		}
		machineGuest := cfg.Guest
		if canaryGuest == nil || machineGuest.CPUKind != canaryGuest.CPUKind ||
			machineGuest.CPUs != canaryGuest.CPUs || machineGuest.MemoryMB != canaryGuest.MemoryMB {
			return machineGuest
		}
		canaryGuest = machineGuest
	}

	return canaryGuest
}

// deployCanaryMachines creates canary machines for each process group.
// The canary machines are destroyed before returning to the caller.
func (md *machineDeployment) deployCanaryMachines(ctx context.Context) (err error) {
	ctx, span := tracing.GetTracer().Start(ctx, "deploy_canary")
	defer span.End()

	groupsInConfig := md.ProcessNames()
	total := len(groupsInConfig)
	sl := statuslogger.Create(ctx, total, true)
	defer sl.Destroy(false)

	g, ctx := errgroup.WithContext(ctx)
	cleanupErrors := make([]error, total)

	for idx, name := range groupsInConfig {
		ctx := statuslogger.NewContext(ctx, sl.Line(idx))
		statuslogger.LogfStatus(ctx,
			statuslogger.StatusRunning,
			"Creating canary machine for group %s",
			md.colorize.Bold(name),
		)

		// variable name shadowing to make go-vet happy
		name := name
		idx := idx
		g.Go(func() error {
			lm, err := md.createGroupMachine(ctx, name,
				withMeta(metadata{key: "fly_canary", value: "true"}),
				withGuest(md.inferCanaryGuest(name)),
				withDns(&fly.DNSConfig{SkipRegistration: true}),
				withLimitAdvice(canaryLimitHint),
			)
			// An identified canary belongs to this deploy even when a check fails
			// or another group cancels the deployment.
			if lm != nil {
				defer func() {
					cleanupErrors[idx] = md.cleanupCanary(ctx, lm)
				}()
			}
			if err == nil {
				err = md.checkGroupMachine(ctx, lm)
			}
			if err != nil {
				tracing.RecordError(ctx, span, err, "failed to provision canary machine")
				firstLine, _, _ := strings.Cut(err.Error(), "\n")
				statuslogger.LogfStatus(ctx, statuslogger.StatusFailure, "Failed to create canary machine: %s", firstLine)

				// A sibling's failure can cancel us before we can lease a
				// confirmed canary. Keep its ID and the reason cleanup failed.
				if lm == nil && ctx.Err() != nil && !errors.Is(err, ctx.Err()) {
					cleanupErrors[idx] = err
					return ctx.Err()
				}

				return err
			}

			if err = md.runTestMachines(ctx, lm.Machine(), sl.Line(idx)); err != nil {
				tracing.RecordError(ctx, span, err, "failed to run test machine for canary machine")
				firstLine, _, _ := strings.Cut(err.Error(), "\n")
				statuslogger.LogfStatus(ctx, statuslogger.StatusFailure, "Failed to run test machine for canary machine: %s", firstLine)

				return err
			}

			return err
		})
	}

	// Retain cleanup failures even if a sibling failed first.
	err = g.Wait()

	return errors.Join(err, errors.Join(cleanupErrors...))
}

// Create machines for new process groups
func (md *machineDeployment) deployCreateMachinesForGroups(ctx context.Context, processGroupMachineDiff ProcessGroupsDiff) (err error) {
	groupsWithAutostopEnabled := make(map[string]bool)
	groupsWithAutosuspendEnabled := make(map[string]bool)
	groups := slices.Collect(maps.Keys(processGroupMachineDiff.groupsNeedingMachines))
	total := len(groups)
	slices.Sort(groups)

	sl := statuslogger.Create(ctx, total, true)
	defer sl.Destroy(false)

	// A service check can depend on another new group. Launch one Machine
	// per group before waiting, keeping each lease refreshed until checked.
	pending := make([]*groupMachine, total)
	defer func() {
		// A later launch or check can fail with other leases still held.
		for _, lm := range pending {
			if lm != nil {
				err = lm.finishLaunch(ctx, err)
			}
		}
	}()

	for idx, name := range groups {
		ctx := statuslogger.NewContext(ctx, sl.Line(idx))
		statuslogger.LogStatus(ctx, statuslogger.StatusRunning, "Launching new machine")
		fmt.Fprintf(md.io.Out, "No machines in group %s, launching a new machine\n", md.colorize.Bold(name))
		if md.stageGroupChange {
			pending[idx], err = md.stageGroup(ctx, name, processGroupMachineDiff.machinesToRemove[0].Machine())
		} else {
			pending[idx], err = md.createGroupMachine(ctx, name)
		}
		if err != nil {
			statuslogger.Failed(ctx, err)
			return err
		}
	}

	for idx, name := range groups {
		ctx := statuslogger.NewContext(ctx, sl.Line(idx))
		lm := pending[idx]
		checkErr := md.checkGroupMachine(ctx, lm)
		pending[idx] = nil
		if err := lm.finishLaunch(ctx, checkErr); err != nil {
			statuslogger.Failed(ctx, err)

			return err
		}

		groupConfig, err := md.appConfig.Flatten(name)
		if err != nil {
			statuslogger.Failed(ctx, err)

			return err
		}

		services := groupConfig.AllServices()
		if len(services) > 0 {
			// The proxy will use the most restrictive (which, in terms
			// of the fly.MachineAutostop type, is the least) autostop
			// setting across all of the group's services.
			autostopSettings := lo.Map(services, func(s appconfig.Service, _ int) fly.MachineAutostop {
				if s.AutoStopMachines != nil {
					return *s.AutoStopMachines
				} else {
					return fly.MachineAutostopOff
				}
			})
			switch slices.Min(autostopSettings) {
			case fly.MachineAutostopStop:
				groupsWithAutostopEnabled[name] = true
			case fly.MachineAutostopSuspend:
				groupsWithAutosuspendEnabled[name] = true
			}
		}

		// Create spare machines that increases availability unless --ha=false was used
		if !md.increasedAvailability {
			continue
		}

		// TODO(Ali): This overwrites the main machine's status log with the second machine's status log.

		// We strive to provide a HA setup according to:
		// - Create 2 machines for groups with services and no mounts
		// - Create only 1 machine for every other group: a second copy of
		//   a volume or of a worker without services changes how the app
		//   behaves, so that is left for the user to scale explicitly.
		if len(groupConfig.Mounts) > 0 || len(services) == 0 {
			continue
		}

		fmt.Fprintf(md.io.Out, "Creating a second machine for high availability and zero downtime deployments.\n")
		// Recorded before the attempt: a failed spawn can still leave
		// the machine behind (it's created before the health checks).
		md.secondMachineGroups = append(md.secondMachineGroups, name)
		if _, err := md.spawnMachineInGroup(ctx, name, withLimitAdvice(haLimitHint)); err != nil {
			statuslogger.Failed(ctx, err)

			return err
		}
	}

	if total > 0 {
		fmt.Fprintf(md.io.ErrOut, "Finished launching new machines\n")
	}

	if len(groupsWithAutostopEnabled) > 0 {
		groupNames := lo.Keys(groupsWithAutostopEnabled)
		slices.Sort(groupNames)
		fmt.Fprintf(md.io.Out,
			"\n\n%s\n\n",
			md.colorize.Yellow(fmt.Sprintf("NOTE: The machines for [%s] have services with 'auto_stop_machines = \"stop\"' that will be stopped when idling", strings.Join(groupNames, ","))),
		)
	}
	if len(groupsWithAutosuspendEnabled) > 0 {
		groupNames := lo.Keys(groupsWithAutosuspendEnabled)
		slices.Sort(groupNames)
		fmt.Fprintf(md.io.Out,
			"\n\n%s\n\n",
			md.colorize.Yellow(fmt.Sprintf("NOTE: The machines for [%s] have services with 'auto_stop_machines = \"suspend\"' that will be suspended when idling", strings.Join(groupNames, ","))),
		)
	}

	return nil
}

// singleMachineHint says how to go back to one machine in the groups that got
// a second one for high availability. min_machines_running doesn't do that: it
// only keeps machines running, and the second machine is created regardless.
//
// It's printed once the release is finished, because fly scale count refuses
// to run until the app has a complete release. The command sits on its own
// line so it can be copied without colour, has --yes so it also works without
// a terminal, and names the app since the deploy may not have used the
// fly.toml in the current directory.
func singleMachineHint(app string, groups []string, deployFailed bool, highlight func(string) string) string {
	counts := "1"
	if len(groups) != 1 || groups[0] != fly.MachineProcessGroupApp {
		counts = strings.Join(lo.Map(groups, func(g string, _ int) string { return g + "=1" }), " ")
	}

	intro := "A second machine was created for high availability. To run a single machine instead:"
	if deployFailed {
		intro = "A second machine may have been created for high availability. To run a single machine instead, run this after a successful deploy:"
	}

	return fmt.Sprintf("%s\n  %s", intro, highlight(fmt.Sprintf("fly scale count %s --yes -a %s", counts, app)))
}

// deployMachinesApp executes the following flow:
//   - Run release command
//   - Remove spare machines from removed groups
//   - Launch new machines on new groups
//   - Update existing machines
func (md *machineDeployment) deployMachinesApp(ctx context.Context) error {
	ctx, span := tracing.GetTracer().Start(ctx, "deploy_new_machines")
	defer span.End()

	if !md.skipReleaseCommand {
		if err := md.runReleaseCommands(ctx); err != nil {
			return fmt.Errorf("release command failed - aborting deployment. %w", err)
		}
	}

	processGroupMachineDiff := md.resolveProcessGroupChanges()
	md.warnAboutProcessGroupChanges(processGroupMachineDiff)

	if md.strategy == "canary" && !md.isFirstDeploy {
		if err := md.deployCanaryMachines(ctx); err != nil {
			return err
		}
	}
	if len(md.updateOnlySurvivors) > 0 && len(processGroupMachineDiff.machinesToRemove) > 0 {
		if err := md.removeWithSurvivor(ctx, processGroupMachineDiff.machinesToRemove); err != nil {
			return err
		}

		return md.updateRemainingMachines(ctx)
	}

	if err := md.changeProcessGroups(ctx, processGroupMachineDiff); err != nil {
		return err
	}

	return md.updateRemainingMachines(ctx)
}

func (md *machineDeployment) updateRemainingMachines(ctx context.Context) error {
	var machineUpdateEntries []*machineUpdateEntry
	for _, lm := range md.machineSet.GetMachines() {
		li, err := md.launchInputForUpdate(lm.Machine())
		if err != nil {
			return fmt.Errorf("failed to update machine configuration for %s: %w", lm.FormattedMachineId(), err)
		}
		machineUpdateEntries = append(machineUpdateEntries, &machineUpdateEntry{leasableMachine: lm, launchInput: li})
	}

	return md.updateExistingMachines(ctx, machineUpdateEntries)
}

// Release any regional peer before normal updates acquire their own leases.
func (md *machineDeployment) changeProcessGroups(ctx context.Context, diff ProcessGroupsDiff) (err error) {
	peer, err := md.checkGroupRemoval(ctx, diff)
	if err != nil {
		return err
	}
	var owner machine.LeasableMachine
	if peer != nil {
		defer func() {
			if owner != nil {
				err = errors.Join(err, releaseGroupLease(ctx, owner))
			} else {
				err = errors.Join(err, peer.release(ctx, md))
			}
		}()
	}
	if err := md.machineSet.RemoveMachines(ctx, diff.machinesToRemove); err != nil {
		return err
	}
	// A staged rename removes the old Machine only after the new one is ready.
	if !md.stageGroupChange {
		for _, mach := range diff.machinesToRemove {
			if peer != nil {
				err = peer.remove(ctx, md, mach.Machine())
			} else {
				err = machcmd.Destroy(ctx, md.app.Name, mach.Machine(), true)
			}
			if err != nil {
				return err
			}
		}
	}
	if md.updateOnly {
		return nil
	}
	if peer != nil {
		// Keep the verified grant through admission, including a slow
		// launch. No more destructive operations depend on its renewal.
		owner = md.keepRemovalLease(ctx, peer)
	}

	return md.deployCreateMachinesForGroups(ctx, diff)
}

func (md *machineDeployment) keepRemovalLease(ctx context.Context, peer *removalLease) machine.LeasableMachine {
	m := &fly.Machine{ID: peer.id, Version: peer.version, LeaseNonce: peer.nonce}
	owner := machine.NewLeasableMachineWithExpiry(md.flapsClient, md.io, md.app.Name, m, false, peer.until)
	owner.StartBackgroundLeaseRefresh(ctx, time.Minute, deploymentLeaseRefreshDelay(time.Minute))
	return owner
}

type machineUpdateEntry struct {
	previousMachine *fly.Machine
	leasableMachine machine.LeasableMachine
	launchInput     *fly.LaunchMachineInput

	// A bluegreen lookup miss requires fresh checks through the rest of teardown.
	blueLookupErr error
	// Set only when both the list and the pre-cordon refresh agree.
	blueStillUnreachable bool
}

type machineUpdateEntries []*machineUpdateEntry

func (m machineUpdateEntries) machines() []machine.LeasableMachine {
	return lo.Map(m, func(i *machineUpdateEntry, _ int) machine.LeasableMachine { return i.leasableMachine })
}

func errorIsTimeout(err error) bool {
	// Match an error against various known timeout conditions.
	// This is probably a sign that we need to standardize this better, but it works for now.

	var timeoutErr machine.WaitTimeoutErr
	if errors.As(err, &timeoutErr) {
		return true
	}

	if strings.Contains(err.Error(), "net/http: request canceled") {
		return true
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	if errors.Is(err, ErrWaitTimeout) {
		return true
	}

	return false
}

// suggestChangeWaitTimeout appends a suggestion to change the specified flag name
// if and only if the error is caused by a timeout.
// If the error is not a timeout, it's returned unchanged.
func suggestChangeWaitTimeout(err error, flagName string) error {
	if errorIsTimeout(err) {

		suggestIncreaseTimeout := fmt.Sprintf("increasing the timeout with the --%s flag", flagName)

		descript := ""
		suggest := ""

		// Both of these branches give the suggestion to change the timeout,
		// but we only suggest changing region on machine start.

		var timeoutErr machine.WaitTimeoutErr
		if errors.As(err, &timeoutErr) {
			if timeoutErr.DesiredState() == fly.MachineStateStarted {
				// If we timed out waiting for a machine to start, we want to suggest that there could be a region issue preventing
				// the machine from finishing its state transition. (e.g. slow image pulls, volume trouble, etc.)
				// We also suggest checking the Dockerfile since an immediate exit can appear as a timeout.
				descript = "Your machine was created, but never started or exited immediately. This could mean that your app is taking a long time to start,\nbut it could be indicative of a region issue.\n\nAlternatively, your app may have exited immediately due to a startup failure. Check your Dockerfile\nto ensure it specifies a valid start command (e.g., check that your 'CMD' or 'ENTRYPOINT' is correct).\nYou can also try running 'fly logs' to see what happened when the machine tried to start."
				suggest = fmt.Sprintf("You can try deploying to a different region,\nor you can try %s", suggestIncreaseTimeout)
			} else {
				// If we timed out waiting for a different state, we want to suggest that the timeout could be too short.
				// You can't really suggest changing regions in cases where you're not starting machines, so this is the
				// best advice we can give.
				descript = fmt.Sprintf("Your machine never reached the state \"%s\".", timeoutErr.DesiredState())
				suggest = fmt.Sprintf("You can try %s", suggestIncreaseTimeout)
			}
		}

		err = flyerr.GenericErr{
			Err:      err.Error(),
			Descript: descript,
			Suggest:  suggest,
		}
	}

	return err
}

func (md *machineDeployment) updateExistingMachines(ctx context.Context, updateEntries []*machineUpdateEntry) (err error) {
	ctx, span := tracing.GetTracer().Start(ctx, "update_machines", trace.WithAttributes(
		attribute.String("strategy", md.strategy),
		attribute.Int("deploy_retries", md.deployRetries),
	))
	defer func() {
		if err != nil {
			tracing.RecordError(ctx, span, err, "update failed")
		}
		span.End()
	}()

	if md.deployRetries > 0 {
		err := md.updateExistingMachinesWRecovery(ctx, updateEntries)
		if err != nil {
			tracing.RecordErrorEvent(ctx, span, err)
		}

		return err
	}

	if len(updateEntries) == 0 {
		return nil
	}

	if err := md.acquireExistingMachineLeases(ctx); err != nil {
		tracing.RecordError(ctx, span, err, "failed to acquire lease")

		return err
	}
	defer md.machineSet.ReleaseLeases(ctx) // skipcq: GO-S2307
	md.machineSet.StartBackgroundLeaseRefresh(ctx, md.leaseTimeout, md.leaseDelayBetween)

	fmt.Fprintf(md.io.Out, "Updating existing machines in '%s' with %s strategy\n", md.colorize.Bold(md.app.Name), md.strategy)

	switch md.strategy {
	case "bluegreen":
		// TODO(billy) do machine checks here
		err = md.updateUsingBlueGreenStrategy(ctx, updateEntries)
	case "immediate":
		err = md.updateUsingImmediateStrategy(ctx, updateEntries)
	case "canary", "rolling":
		fallthrough
	default:
		err = md.updateUsingRollingStrategy(ctx, updateEntries)
	}

	if err != nil {
		tracing.RecordErrorEvent(ctx, span, err)
	}

	return err
}

// updateExistingMachinesWRecovery updates existing machines.
// The code duplication is on purpose here. The plan is to completely move over to updateExistingMachinesWRecovery
func (md *machineDeployment) updateExistingMachinesWRecovery(ctx context.Context, updateEntries []*machineUpdateEntry) (err error) {
	ctx, span := tracing.GetTracer().Start(ctx, "update_existing_machines_w_recovery", trace.WithAttributes(
		attribute.String("strategy", md.strategy),
	))
	defer func() {
		if err != nil {
			tracing.RecordError(ctx, span, err, "update failed")
		}
		span.End()
	}()

	if len(updateEntries) == 0 {
		return nil
	}

	fmt.Fprintf(md.io.Out, "Updating existing machines in '%s' with %s strategy\n", md.colorize.Bold(md.app.Name), md.strategy)

	oldAppState, err := md.appState(ctx, nil)
	if err != nil {
		return err
	}

	// Bluegreen stops the original Machines. Keep their shutdown settings
	// intact instead of applying the replacement configs to them below.
	if md.strategy == "bluegreen" {
		if err := md.acquireExistingMachineLeases(ctx); err != nil {
			tracing.RecordError(ctx, span, err, "failed to acquire lease")

			return err
		}
		defer md.machineSet.ReleaseLeases(ctx) // skipcq: GO-S2307
		md.machineSet.StartBackgroundLeaseRefresh(ctx, md.leaseTimeout, md.leaseDelayBetween)

		return md.updateUsingBlueGreenStrategy(ctx, updateEntries)
	}

	newAppState := *oldAppState
	newAppState.Machines = lo.Map(updateEntries, func(e *machineUpdateEntry, _ int) *fly.Machine {
		newMach := e.leasableMachine.Machine()
		if !e.launchInput.SkipLaunch {
			newMach.State = "started"
		}

		if e.launchInput.RequiresReplacement {
			newMach.State = "replacing"
		}
		newMach.Config = e.launchInput.Config
		if newMach.Config != nil {
			config := *newMach.Config
			config.Metadata = lo.Assign(config.Metadata, map[string]string{
				deployUpdateIDMetadataKey: ulid.Make().String(),
			})
			newMach.Config = &config
		}

		return newMach
	})

	switch md.strategy {
	case "immediate":
		return md.updateMachinesWRecovery(ctx, oldAppState, oldAppState, &newAppState, nil, updateMachineSettings{
			pushForward:      true,
			skipHealthChecks: true,
			skipSmokeChecks:  true,
		})
	case "canary":
		canaryOld, canaryMach := selectCanary(oldAppState.Machines, newAppState.Machines)
		if canaryOld == nil {
			return fmt.Errorf("could not find all planned Machines for canary deployment of %s", md.app.Name)
		}
		canaryAppState := *oldAppState
		canaryAppState.Machines = []*fly.Machine{canaryOld}

		newCanaryAppState := newAppState
		newCanaryAppState.Machines = []*fly.Machine{canaryMach}

		if err := md.updateMachinesWRecovery(ctx, &canaryAppState, &canaryAppState, &newCanaryAppState, nil, updateMachineSettings{
			pushForward:      true,
			skipHealthChecks: md.skipHealthChecks,
			skipSmokeChecks:  md.skipSmokeChecks,
		}); err != nil {
			return err
		}

		// Refresh app state so phase 2 sees the canary's updated config and
		// won't re-update it.
		refreshedState, err := md.appState(ctx, oldAppState)
		if err != nil {
			return fmt.Errorf("failed to refresh app state after canary: %w", err)
		}

		return md.updateMachinesWRecovery(ctx, oldAppState, refreshedState, &newAppState, nil, updateMachineSettings{
			pushForward:      true,
			skipHealthChecks: md.skipHealthChecks,
			skipSmokeChecks:  md.skipSmokeChecks,
		})
	case "rolling":
		fallthrough
	default:
		return md.updateMachinesWRecovery(ctx, oldAppState, oldAppState, &newAppState, nil, updateMachineSettings{
			pushForward:      true,
			skipHealthChecks: md.skipHealthChecks,
			skipSmokeChecks:  md.skipSmokeChecks,
		})
	}
}

// The live app list can include Machines excluded from this deploy. Prefer
// the first started target in live order, falling back to the first target.
func selectCanary(live, planned []*fly.Machine) (current, desired *fly.Machine) {
	remaining := lo.KeyBy(planned, func(m *fly.Machine) string { return m.ID })
	if len(remaining) != len(planned) {
		return nil, nil
	}
	for _, m := range live {
		target, ok := remaining[m.ID]
		if !ok || !m.IsActive() || m.State == fly.MachineStateArchived {
			continue
		}
		delete(remaining, m.ID)
		if current == nil || (current.State != fly.MachineStateStarted && m.State == fly.MachineStateStarted) {
			current, desired = m, target
		}
	}
	// Recovery treats a missing target as a request to create a Machine.
	if len(remaining) != 0 {
		return nil, nil
	}

	return current, desired
}

func (md *machineDeployment) acquireExistingMachineLeases(ctx context.Context) error {
	err := md.machineSet.AcquireLeases(ctx, md.leaseTimeout)
	if md.strategy == "bluegreen" && isMissingLeaseTarget(err) {
		return flyerr.WithSuggestion(err, "A Machine in the bluegreen deployment plan could not be found. Run fly deploy again to build a fresh plan.")
	}

	return err
}

func (md *machineDeployment) updateUsingBlueGreenStrategy(ctx context.Context, updateEntries []*machineUpdateEntry) error {
	bg := BlueGreenStrategy(md, updateEntries)
	if err := bg.Deploy(ctx); err != nil {
		if rollbackErr := bg.Rollback(ctx, err); rollbackErr != nil {
			fmt.Fprintf(md.io.ErrOut, "Rollback incomplete: %s\n", rollbackErr)

			return err
		}

		// Keep the cleanup error and its cause. A failed cleanup lookup
		// isn't a timeout waiting for a Machine to change state.
		if errors.Is(err, ErrResumeCleanup) {
			return err
		}

		return suggestChangeWaitTimeout(err, "wait-timeout")
	}

	return nil
}

func (md *machineDeployment) updateUsingImmediateStrategy(parentCtx context.Context, updateEntries []*machineUpdateEntry) error {
	parentCtx, span := tracing.GetTracer().Start(parentCtx, "immediate")
	defer span.End()

	sl := statuslogger.Create(parentCtx, len(updateEntries), true)
	defer sl.Destroy(false)

	updatesPool := pool.New().WithErrors().WithContext(parentCtx)
	if md.maxConcurrent > 0 {
		updatesPool = updatesPool.WithMaxGoroutines(md.maxConcurrent)
	}

	for i, e := range updateEntries {
		eCtx := statuslogger.NewContext(parentCtx, sl.Line(i))
		fmtID := e.leasableMachine.FormattedMachineId()
		statusRunning := func() {
			statuslogger.LogfStatus(eCtx,
				statuslogger.StatusRunning,
				"Updating %s",
				md.colorize.Bold(fmtID),
			)
		}
		statusFailure := func(err error) {
			if errors.Is(err, context.Canceled) {
				statuslogger.LogfStatus(eCtx,
					statuslogger.StatusFailure,
					"Machine %s update %s",
					md.colorize.Bold(fmtID),
					md.colorize.Red("canceled while it was in progress"),
				)
			} else {
				statuslogger.LogfStatus(eCtx,
					statuslogger.StatusFailure,
					"Machine %s update %s: %s",
					md.colorize.Bold(fmtID),
					md.colorize.Red("failed"),
					err.Error(),
				)
			}
		}
		statusSuccess := func() {
			statuslogger.LogfStatus(eCtx,
				statuslogger.StatusSuccess,
				"Machine %s update %s",
				md.colorize.Bold(fmtID),
				md.colorize.Green("succeeded"),
			)
		}

		updatesPool.Go(func(_ context.Context) error {
			statusRunning()
			if err := md.updateMachine(eCtx, e, sl.Line(i)); err != nil {
				tracing.RecordError(eCtx, span, err, "failed to update machine")
				statusFailure(err)

				return err
			}
			statusSuccess()

			return nil
		})
	}

	err := updatesPool.Wait()
	if err != nil {
		tracing.RecordErrorEvent(parentCtx, span, err)
	}

	return err
}

func (md *machineDeployment) updateUsingRollingStrategy(parentCtx context.Context, updateEntries []*machineUpdateEntry) error {
	parentCtx, span := tracing.GetTracer().Start(parentCtx, "rolling", trace.WithAttributes(attribute.String("strategy", md.strategy)))
	defer span.End()

	sl := statuslogger.Create(parentCtx, len(updateEntries), true)
	defer sl.Destroy(false)

	// Rolling strategy
	slices.SortFunc(updateEntries, func(a, b *machineUpdateEntry) int {
		return cmp.Compare(a.leasableMachine.Machine().ID, b.leasableMachine.Machine().ID)
	})

	// Group updates by process group
	entriesByGroup := lo.GroupBy(updateEntries, func(e *machineUpdateEntry) string {
		return e.launchInput.Config.ProcessGroup()
	})

	startIdx := 0
	groupsCtx, cancelGroups := context.WithCancelCause(parentCtx)
	defer cancelGroups(fmt.Errorf("rolling update groups finished: %w", context.Canceled))
	groupsPool := pool.New().
		WithErrors().
		WithMaxGoroutines(rollingStrategyMaxConcurrentGroups).
		WithContext(groupsCtx).
		WithCancelOnError()

	for group, entries := range entriesByGroup {

		warmMachines := lo.Filter(entries, func(e *machineUpdateEntry, i int) bool {
			return e.leasableMachine.Machine().State == "started"
		})
		coldMachines := lo.Filter(entries, func(e *machineUpdateEntry, i int) bool {
			return e.leasableMachine.Machine().State != "started"
		})

		groupsPool.Go(func(ctx context.Context) (err error) {
			defer func() {
				if err != nil {
					cancelGroups(err)
				}
			}()
			eg, ctx := errgroup.WithContext(ctx)

			coldIdx := startIdx
			if len(coldMachines) > 0 {
				eg.Go(func() error {
					// Capping the size just in case, it may be okay to stop all of them at once.
					chunk := min(len(coldMachines), STOPPED_MACHINES_POOL_SIZE)

					return md.updateEntriesGroup(ctx, group, coldMachines, sl, coldIdx, chunk)
				})
			}
			startIdx += len(coldMachines)

			warmIdx := startIdx
			if len(warmMachines) > 0 {
				eg.Go(func() error {
					// Since these machines are still receiving traffic, the chunk size here is more conservative (lower)
					// then the one above.
					chunk := md.getPoolSize(len(warmMachines))

					return md.updateEntriesGroup(ctx, group, warmMachines, sl, warmIdx, chunk)
				})
			}
			startIdx += len(warmMachines)

			return eg.Wait()
		})
	}

	err := groupsPool.Wait()
	if err != nil {
		tracing.RecordErrorEvent(groupsCtx, span, err)
	}

	return err
}

func (md *machineDeployment) getPoolSize(totalMachines int) int {
	switch mu := md.maxUnavailable; {
	case mu >= 1:
		return int(mu)
	default:
		return int(math.Ceil(float64(totalMachines) * mu))
	}
}

func (md *machineDeployment) updateEntriesGroup(parentCtx context.Context, group string, entries []*machineUpdateEntry, sl statuslogger.StatusLogger, startIdx int, poolSize int) error {
	parentCtx, span := tracing.GetTracer().Start(parentCtx, "update_entries_in_group", trace.WithAttributes(
		attribute.Int("start_id", startIdx),
		attribute.String("group", group),
		attribute.Int("max_unavailable", int(md.maxUnavailable)),
		attribute.Int("pool_size", poolSize),
	))
	defer span.End()

	poolCtx, cancelUpdates := context.WithCancelCause(parentCtx)
	defer cancelUpdates(fmt.Errorf("process group updates finished: %w", context.Canceled))
	updatePool := pool.New().
		WithErrors().
		WithMaxGoroutines(poolSize).
		WithContext(poolCtx).
		WithCancelOnError()

	for idx, e := range entries {
		eCtx := statuslogger.NewContext(parentCtx, sl.Line(startIdx+idx))
		fmtID := e.leasableMachine.FormattedMachineId()
		span.SetAttributes(attribute.String("state", e.leasableMachine.Machine().State))

		statusRunning := func() {
			statuslogger.LogfStatus(eCtx,
				statuslogger.StatusRunning,
				"Updating %s",
				md.colorize.Bold(fmtID),
			)
		}
		statusFailure := func(err error) {
			if errors.Is(err, context.Canceled) {
				statuslogger.LogfStatus(eCtx,
					statuslogger.StatusFailure,
					"Machine %s update %s",
					md.colorize.Bold(fmtID),
					md.colorize.Red("canceled while it was in progress"),
				)
			} else {
				statuslogger.LogfStatus(eCtx,
					statuslogger.StatusFailure,
					"Machine %s update %s: %s",
					md.colorize.Bold(fmtID),
					md.colorize.Red("failed"),
					err.Error(),
				)
			}
		}
		statusSkipped := func() {
			statuslogger.LogfStatus(eCtx,
				statuslogger.StatusFailure,
				"Machine %s update %s",
				md.colorize.Bold(fmtID),
				md.colorize.Yellow("canceled"),
			)
		}
		statusSuccess := func() {
			statuslogger.LogfStatus(eCtx,
				statuslogger.StatusSuccess,
				"Machine %s update %s",
				md.colorize.Bold(fmtID),
				md.colorize.Green("succeeded"),
			)
		}
		updateFunc := func(poolCtx context.Context) (err error) {
			defer func() {
				if err != nil {
					cancelUpdates(err)
				}
			}()
			ctx, span := tracing.GetTracer().Start(eCtx, "update", trace.WithAttributes(
				attribute.Int("id", idx),
			))
			defer span.End()

			// If the pool context is done, it means some other machine update failed
			select {
			case <-poolCtx.Done():
				tracing.RecordCancellation(poolCtx, span)
				statusSkipped()

				return poolCtx.Err()
			default:
				statusRunning()
			}

			launchBasisState := e.leasableMachine.Machine().State
			if err := md.updateMachine(ctx, e, sl.Line(startIdx+idx)); err != nil {
				statusFailure(err)
				tracing.RecordError(ctx, span, err, "failed to update machine")

				return err
			}
			if err := md.waitForMachine(ctx, e, launchBasisState, sl.Line(startIdx+idx)); err != nil {
				tracing.RecordError(ctx, span, err, "failed to wait for machine")
				statusFailure(err)

				return err
			}

			statusSuccess()

			return nil
		}

		// Slow start by updating one machine and then the rest in groups if the spearhead succeeded
		if idx == 0 {
			err := updateFunc(parentCtx)
			if err != nil {
				return err
			}
		} else {
			updatePool.Go(updateFunc)
		}
	}

	return updatePool.Wait()
}

// releaseLease releases the lease and log the error if any.
func releaseLease(ctx context.Context, m machine.LeasableMachine) {
	err := m.ReleaseLease(ctx)
	if err != nil {
		terminal.Warnf("failed to release lease for machine %s: %s", m.FormattedMachineId(), err)
	}
}

func (md *machineDeployment) updateMachineByReplace(ctx context.Context, e *machineUpdateEntry) error {
	ctx, span := tracing.GetTracer().Start(ctx, "update_by_replace", trace.WithAttributes(attribute.String("id", e.launchInput.ID)))
	defer span.End()

	lm := e.leasableMachine
	if len(lm.Machine().GetConfig().Mounts) == 0 && len(e.launchInput.Config.Mounts) == 0 && e.launchInput.Config.Spot == nil {
		replacement, err := md.replaceMachineCreateFirst(ctx, lm.Machine().ID, lm, *e.launchInput)
		if err != nil {
			return err
		}
		e.leasableMachine = machine.NewLeasableMachine(md.flapsClient, md.io, md.app.Name, replacement, false)

		return nil
	}

	if e.launchInput.Config.Spot != nil {
		if e.launchInput.SkipLaunch {
			return flyerr.Expected(fmt.Errorf("cannot replace Machine %s and keep it stopped: Spot Machines must start when created", lm.Machine().ID))
		}
		// Check the target region again after the build, even if a preflight
		// already checked the primary region.
		region := e.launchInput.Region
		match := findRegion(md.fetchRegions(ctx), region)
		if err := ctx.Err(); err != nil {
			return err
		}
		if match == nil || match.Deprecated {
			// Wait for our own worker to release the peer, then acquire and
			// verify it afresh. A lease held by another deploy still blocks us.
			v, _ := md.spotReplacements.LoadOrStore(region, semaphore.NewWeighted(1))
			gate := v.(*semaphore.Weighted)
			if err := gate.Acquire(ctx, 1); err != nil {
				return err
			}
			defer gate.Release(1)

			peer, err := md.leaseSpotPeer(ctx, lm.Machine(), region, match != nil)
			if err != nil {
				return err
			}
			// Once DELETE starts, finish the launch under the same grant even
			// if another worker cancels this group.
			if err := ctx.Err(); err != nil {
				return errors.Join(err, peer.release(ctx, md))
			}
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), DefaultWaitTimeout)
			defer cancel()
			defer releaseLease(context.WithoutCancel(ctx), md.keepRemovalLease(ctx, peer))
		}
	}

	// Volumes can require detachment first, and spot Machines cannot be created stopped.
	if err := lm.Destroy(ctx, true); err != nil {
		return err
	}

	md.updateProgress.Store(lm.Machine().ID, targetRemoved)

	// Acquire a lease on the new machine to ensure external factors can't stop or update it
	// while we wait for its state and/or health checks
	e.launchInput.LeaseTTL = int(md.waitTimeout.Seconds())

	newMachineRaw, err := md.launchPlannedMachine(ctx, *e.launchInput)
	if err != nil {
		return err
	}

	lm = machine.NewLeasableMachine(md.flapsClient, md.io, md.app.Name, newMachineRaw, false)
	defer releaseLease(ctx, lm)
	e.leasableMachine = lm

	return nil
}

// A lease prevents another writer from updating the Machine. Each accepted
// POST under the same lease still creates a new version.
const (
	updateMachineRetryAttempts uint          = 3
	updateMachineRetryDelay    time.Duration = 500 * time.Millisecond
)

func (md *machineDeployment) updateMachineInPlace(ctx context.Context, e *machineUpdateEntry) error {
	lm := e.leasableMachine
	e.previousMachine = lm.Machine()

	// Confirm an ambiguous stopped update without another POST. Limit this
	// wait to a single immediate target so no queued write waits behind it
	// under a lease acquired before the timeout.
	canConfirm := md.strategy == "immediate" && md.deployRetries == 0 && !md.restartOnly &&
		md.machineSet != nil && len(md.machineSet.GetMachines()) == 1 &&
		e.launchInput.SkipLaunch && !e.launchInput.RequiresReplacement && md.waitTimeout > 0 &&
		md.releaseId != "" && e.previousMachine.Version != "" && e.previousMachine.State == fly.MachineStateStopped &&
		e.launchInput.Config != nil && e.launchInput.Config.Image != "" &&
		e.launchInput.Config.Metadata[fly.MachineConfigMetadataKeyFlyReleaseId] == md.releaseId &&
		e.previousMachine.GetMetadataByKey(fly.MachineConfigMetadataKeyFlyReleaseId) != md.releaseId
	needsConfirmation := func(err error) bool {
		return canConfirm && errors.Is(err, &flaps.FlapsError{ResponseStatusCode: http.StatusRequestTimeout})
	}
	updateCtx := ctx
	if canConfirm {
		// Count actual writes. fly-go can otherwise replay a POST after a
		// 502, 503 or temporary error inside a single retry.Do attempt.
		updateCtx = fly.WithoutHTTPRetries(ctx)
	}
	updateAttempts := 0
	err := retry.Do(
		func() error {
			updateAttempts++

			return lm.Update(updateCtx, *e.launchInput)
		},
		retry.Context(ctx),
		retry.Attempts(updateMachineRetryAttempts),
		retry.Delay(updateMachineRetryDelay),
		retry.MaxDelay(5*time.Second),
		retry.DelayType(retry.BackOffDelay),
		retry.RetryIf(func(err error) bool {
			return !needsConfirmation(err) && flapsutil.IsTransientFlapsError(err)
		}),
		retry.LastErrorOnly(true),
		retry.OnRetry(func(n uint, err error) {
			terminal.Debugf("retrying update for machine %s (attempt %d/%d): %v\n",
				lm.FormattedMachineId(), n+2, updateMachineRetryAttempts, err)
		}),
	)
	if updateAttempts == 1 && needsConfirmation(err) {
		return md.confirmStoppedUpdate(ctx, e, err)
	}

	return err
}

func (md *machineDeployment) confirmStoppedUpdate(ctx context.Context, e *machineUpdateEntry, updateErr error) error {
	ctx, cancel := context.WithTimeoutCause(ctx, min(md.waitTimeout, 30*time.Second), updateErr)
	defer cancel()

	old := e.previousMachine
	for delay := updateMachineRetryDelay; ; delay = min(2*delay, 5*time.Second) {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(delay):
		}
		current, err := md.flapsClient.Get(ctx, md.app.Name, old.ID)
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		if err != nil || current == nil || current.ID != old.ID || current.HostStatus != fly.HostStatusOk || current.Version == "" {
			return updateErr
		}
		if current.Version == old.Version {
			if current.State == old.State || current.State == "replacing" {
				continue
			}

			return updateErr
		}
		if current.State != fly.MachineStateStopped || current.Config == nil ||
			current.GetMetadataByKey(fly.MachineConfigMetadataKeyFlyReleaseId) != md.releaseId ||
			current.Config.Image != e.launchInput.Config.Image {
			return updateErr
		}

		// FindLease returns the live Machine version. Reject a takeover or
		// a superseding update between the two reads.
		lease, err := md.flapsClient.FindLease(ctx, md.app.Name, old.ID)
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		if err != nil || lease == nil || lease.Status != "success" || lease.Data == nil ||
			lease.Data.Version != current.Version || !e.leasableMachine.OwnsLease(lease.Data.Nonce) {
			return updateErr
		}

		return nil
	}
}

type spawnOptions struct {
	stageFor string
	meta     []metadata
	guest    *fly.MachineGuest
	dns      *fly.DNSConfig
	// limitAdvice is added to a Machine limit error; see machineLimitHint.
	limitAdvice string
}

type spawnOptionsFn func(*spawnOptions)

func withMeta(m metadata) spawnOptionsFn {
	return func(o *spawnOptions) {
		o.meta = append(o.meta, m)
	}
}

func withGuest(guest *fly.MachineGuest) spawnOptionsFn {
	return func(o *spawnOptions) {
		o.guest = guest
	}
}

func withDns(dns *fly.DNSConfig) spawnOptionsFn {
	return func(o *spawnOptions) {
		o.dns = dns
	}
}

func withLimitAdvice(advice string) spawnOptionsFn {
	return func(o *spawnOptions) {
		o.limitAdvice = advice
	}
}

type metadata struct {
	key   string
	value string
}

func (md *machineDeployment) createGroupMachine(ctx context.Context, groupName string, opts ...spawnOptionsFn) (*groupMachine, error) {
	var options spawnOptions
	for _, opt := range opts {
		opt(&options)
	}

	launchInput, err := md.launchInputForLaunch(groupName, options.guest)
	if err != nil {
		return nil, fmt.Errorf("error creating machine configuration: %w", err)
	}

	if options.stageFor != "" {
		cfg := launchInput.Config
		if cfg.Spot != nil || len(cfg.Mounts) != 0 || cfg.Schedule != "" || len(cfg.Standbys) != 0 || cfg.AutoDestroy {
			return nil, flyerr.WithSuggestion(errors.New("cannot safely stage this process group stopped before removing the old Machine"), "Deploy the new group separately with `fly deploy --process-groups NEW_GROUP` if both groups can run together. "+regionAdvice(ctx))
		}
		cfg.Metadata[stagedGroupKey] = options.stageFor
		if md.releaseId != "" {
			cfg.Metadata[composeReplacementReleaseKey] = md.releaseId
		}
		launchInput.SkipLaunch = true
		launchInput.SkipServiceRegistration = true
	}

	for _, m := range options.meta {
		launchInput.Config.Metadata[m.key] = m.value
	}

	if options.dns != nil {
		launchInput.Config.DNS = options.dns
	}

	// Keep the initial lease short enough to recover a lost response. Renew it
	// during checks instead of leaving the Machine locked for --wait-timeout.
	duration := deploymentLeaseDuration(&md.leaseTimeout)
	ttl := min(duration, DefaultLeaseTtl)
	if md.waitTimeout > 0 {
		ttl = min(ttl, max(2*time.Second, md.waitTimeout/2))
	}
	launchInput.LeaseTTL = int(ttl.Seconds())

	m, recovered, err := md.launchGroupMachine(ctx, *launchInput)
	if err != nil {
		releaseMachineExists := md.releaseCommandMachine != nil && !md.releaseCommandMachine.IsEmpty()
		err = fmt.Errorf("error creating a new machine: %w%s", withRegionAdvice(ctx, err), machineLimitHint(err, options.limitAdvice, releaseMachineExists))
		if m == nil {
			return nil, err
		}
	}
	refreshCtx := ctx
	if options.stageFor != "" {
		// finishLaunch stops the refresh. Keep the lease if the caller
		// cancels while the old Machine is being removed.
		refreshCtx = context.WithoutCancel(ctx)
	}
	refresh, stop := context.WithCancel(fly.WithoutHTTPRetries(refreshCtx))
	lm := &groupMachine{
		LeasableMachine: machine.NewLeasableMachineWithExpiry(md.flapsClient, md.io, md.app.Name, m.Machine, false, m.expiresAt),
		clock:           m.clock,
		skipLaunch:      launchInput.SkipLaunch,
		recovered:       recovered,
		stopRefresh:     stop,
	}
	statuslogger.Logf(ctx, "Machine %s was created", md.colorize.Bold(lm.FormattedMachineId()))
	if err == nil && lm.HasLease() {
		lm.StartBackgroundLeaseRefresh(refresh, duration, (ttl-time.Second)/3)
	}

	return lm, err
}

func (lm *groupMachine) finishLaunch(ctx context.Context, err error) error {
	lm.stopRefresh()
	releaseErr := releaseGroupLease(ctx, lm)
	if releaseErr != nil && !lm.recovered {
		// A successful direct launch keeps its existing warning behavior.
		terminal.Warnf("%v\n", releaseErr)
		return err
	}

	return errors.Join(err, releaseErr)
}

func (md *machineDeployment) spawnMachineInGroup(ctx context.Context, groupName string, opts ...spawnOptionsFn) (_ machine.LeasableMachine, err error) {
	lm, err := md.createGroupMachine(ctx, groupName, opts...)
	if lm != nil {
		defer func() { err = lm.finishLaunch(ctx, err) }()
	}
	if err != nil {
		return nil, err
	}

	return lm.LeasableMachine, md.checkGroupMachine(ctx, lm)
}

func (md *machineDeployment) checkGroupMachine(ctx context.Context, lm *groupMachine) error {
	// Don't wait for SkipLaunch machines, they are created but not started
	if lm.skipLaunch {
		return nil
	}

	// Roll up as fast as possible when using immediate strategy
	if md.strategy == "immediate" {
		return nil
	}

	// Otherwise wait for the machine to start
	if err := md.doSmokeChecks(ctx, lm, true); err != nil {
		return err
	}

	// And wait (or not) for successful health checks
	if !md.skipHealthChecks {
		// Don't wait for state if the --detach flag isn't specified
		if err := lm.WaitForState(ctx, fly.MachineStateStarted, md.waitTimeout, machine.WithJustCreated()); err != nil {
			err = suggestChangeWaitTimeout(err, "wait-timeout")

			return err
		}

		if err := lm.WaitForHealthchecksToPass(ctx, md.waitTimeout); err != nil {
			md.warnAboutIncorrectListenAddress(ctx, lm)
			err = suggestChangeWaitTimeout(err, "wait-timeout")

			return err
		}

		statuslogger.LogfStatus(ctx,
			statuslogger.StatusSuccess,
			"Machine %s update finished: %s",
			md.colorize.Bold(lm.FormattedMachineId()),
			md.colorize.Green("success"),
		)
	}

	md.warnAboutIncorrectListenAddress(ctx, lm)

	return nil
}

// resolveProcessGroupChanges returns a diff between machines
func (md *machineDeployment) resolveProcessGroupChanges() ProcessGroupsDiff {
	output := ProcessGroupsDiff{
		groupsToRemove:        map[string]int{},
		groupsNeedingMachines: map[string]bool{},
	}

	groupsInConfig := md.ProcessNames()
	groupHasMachine := map[string]bool{}

	for _, leasableMachine := range md.machineSet.GetMachines() {
		name := leasableMachine.Machine().ProcessGroup()
		if slices.Contains(groupsInConfig, name) {
			groupHasMachine[name] = true
		} else {
			output.groupsToRemove[name] += 1
			output.machinesToRemove = append(output.machinesToRemove, leasableMachine)
		}
	}

	for _, name := range groupsInConfig {
		if ok := groupHasMachine[name]; !ok {
			output.groupsNeedingMachines[name] = true
		}
	}

	return output
}

func (md *machineDeployment) warnAboutProcessGroupChanges(diff ProcessGroupsDiff) {
	willAddMachines := !md.updateOnly && len(diff.groupsNeedingMachines) != 0
	willRemoveMachines := diff.machinesToRemove != nil

	if !willAddMachines && !willRemoveMachines {
		return
	}

	if md.isFirstDeploy {
		fmt.Fprintln(md.io.Out, "This deployment will:")
	} else {
		fmt.Fprintln(md.io.Out, "Process groups have changed. This will:")
	}

	if willRemoveMachines {
		bullet := md.colorize.Red("*")
		for grp, numMach := range diff.groupsToRemove {
			pluralS := lo.Ternary(numMach == 1, "", "s")
			fmt.Fprintf(md.io.Out, " %s destroy %d \"%s\" machine%s\n", bullet, numMach, grp, pluralS)
		}
		if md.updateOnly && len(diff.groupsNeedingMachines) > 0 {
			fmt.Fprintln(md.io.Out, "--update-only will leave empty process groups at zero Machines.")
		}
	}
	secondMachines := false
	if willAddMachines {
		bullet := md.colorize.Green("*")
		for name := range diff.groupsNeedingMachines {
			var description string
			groupConfig, err := md.appConfig.Flatten(name)
			switch {
			case err != nil:
				continue
			case md.increasedAvailability && len(groupConfig.Mounts) == 0 && len(groupConfig.AllServices()) > 0:
				description = fmt.Sprintf("2 \"%s\" machines", name)
				secondMachines = true
			default:
				description = fmt.Sprintf("1 \"%s\" machine", name)
			}
			fmt.Fprintf(md.io.Out, " %s create %s\n", bullet, description)
		}
	}
	if secondMachines {
		fmt.Fprintf(md.io.Out, "The second machine is for high availability. To create only one, deploy with %s\n", md.colorize.Purple("--ha=false"))
	}
	fmt.Fprint(md.io.Out, "\n")
}

// defaultListenAddressCheckTimeout is the minimum time we'll wait for an app
// to expose its expected listen addresses before warning that it isn't
// listening. This exists because some frameworks (e.g. Rails/Puma,
// NodeJS+puppeteer) take several seconds to bind after the machine is
// considered started, especially on first boot. Warning immediately produces
// false positives such as the one reported in
// https://github.com/superfly/flyctl/issues/3358.
//
// When the user has configured any check with a longer `grace_period` (in
// `[checks]`, `[[services.tcp_checks]]`, `[[services.http_checks]]`, or
// `[[http_service.checks]]`) we honour that instead, on the theory that the
// grace period is the user's own declaration of "my app can take this long to
// come up." See listenAddressCheckTimeoutFor.
var defaultListenAddressCheckTimeout = 15 * time.Second

// listenAddressCheckTimeoutFor returns how long warnAboutIncorrectListenAddress
// should poll before giving up and printing the warning. It takes the max of
// defaultListenAddressCheckTimeout and the largest configured grace_period on
// any check (top-level, service TCP/HTTP, or http_service) so that users who
// explicitly opt into a long startup window aren't warned prematurely.
func listenAddressCheckTimeoutFor(cfg *appconfig.Config) time.Duration {
	timeout := defaultListenAddressCheckTimeout
	if cfg == nil {
		return timeout
	}

	consider := func(d *fly.Duration) {
		if d != nil && d.Duration > timeout {
			timeout = d.Duration
		}
	}

	for _, chk := range cfg.Checks {
		if chk != nil {
			consider(chk.GracePeriod)
		}
	}
	for _, svc := range cfg.AllServices() {
		for _, c := range svc.TCPChecks {
			if c != nil {
				consider(c.GracePeriod)
			}
		}
		for _, c := range svc.HTTPChecks {
			if c != nil {
				consider(c.GracePeriod)
			}
		}
	}

	return timeout
}

func (md *machineDeployment) warnAboutIncorrectListenAddress(ctx context.Context, lm machine.LeasableMachine) {
	group := lm.Machine().ProcessGroup()

	if _, seen := md.listenAddressChecked.LoadOrStore(group, struct{}{}); seen {
		return
	}

	groupConfig, err := md.appConfig.Flatten(group)
	if err != nil {
		return
	}
	services := groupConfig.AllServices()

	expectedTCPPorts := make(map[int]struct{})
	for _, s := range services {
		if s.Protocol == "tcp" {
			expectedTCPPorts[s.InternalPort] = struct{}{}
		}
	}

	// If there are no TCP services expected, there's nothing to warn about.
	if len(expectedTCPPorts) == 0 {
		return
	}

	// Poll for a while to give the app a chance to bind before warning.
	// Slow-starting apps (Rails/Puma, Node/puppeteer, JVM apps) may take several
	// seconds to open their listening sockets after the machine reports started.
	timeout := listenAddressCheckTimeoutFor(groupConfig)
	processes, uncoveredPorts, foundSockets, ok := md.waitForExpectedListenAddresses(ctx, lm, expectedTCPPorts, timeout)
	if !ok {
		return
	}

	// This can either mean that nothing is listening or that VM is running old init that doesn't expose
	// listen sockets. Until we have a way to update init on already created VMs let's ignore this
	// and pretend that this is old init.
	if foundSockets == 0 {
		return
	}

	// All services are covered
	if len(uncoveredPorts) == 0 {
		return
	}

	fmt.Fprintf(md.io.ErrOut, "\n%s The app is not listening on the expected address and will not be reachable by fly-proxy.\n", md.colorize.Yellow("WARNING"))
	fmt.Fprintf(md.io.ErrOut, "You can fix this by configuring your app to listen on the following addresses:\n")
	for port := range uncoveredPorts {
		fmt.Fprintf(md.io.ErrOut, "  - %s\n", md.colorize.Green("0.0.0.0:"+strconv.Itoa(port)))
	}
	fmt.Fprintf(md.io.ErrOut, "Found these processes inside the machine with open listening sockets:\n")

	table := helpers.MakeSimpleTable(md.io.ErrOut, []string{"Process", "Addresses"})
	for _, proc := range processes {
		var addresses []string
		for _, ls := range proc.ListenSockets {
			if ls.Proto == "tcp" {
				addresses = append(addresses, ls.Address)
			}
		}
		if len(addresses) > 0 {
			table.Append(proc.Command, strings.Join(addresses, ", ")) //nolint:errcheck
		}
	}
	table.Render() //nolint:errcheck
	fmt.Fprintf(md.io.ErrOut, "\n")
}

// waitForExpectedListenAddresses polls the machine's process list and returns
// once every expected TCP port has an open non-loopback listener, or the
// caller-provided timeout elapses. It returns the final process snapshot,
// the set of expected ports that are still uncovered, the total number of
// listening sockets observed on the machine, and whether the check completed
// successfully (false only when GetProcesses failed and we should stay silent).
func (md *machineDeployment) waitForExpectedListenAddresses(
	ctx context.Context,
	lm machine.LeasableMachine,
	expectedTCPPorts map[int]struct{},
	timeout time.Duration,
) (fly.MachinePsResponse, map[int]struct{}, int, bool) {
	b := &backoff.ExponentialBackOff{
		InitialInterval:     500 * time.Millisecond,
		RandomizationFactor: 0.2,
		Multiplier:          1.5,
		MaxInterval:         2 * time.Second,
	}
	b.Reset()

	deadline := time.Now().Add(timeout)
	readCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	var (
		processes      fly.MachinePsResponse
		uncoveredPorts map[int]struct{}
		foundSockets   int
	)

	for {
		if ctx.Err() != nil {
			return nil, nil, 0, false
		}
		if !time.Now().Before(deadline) {
			return processes, uncoveredPorts, foundSockets, uncoveredPorts != nil
		}
		snapshot, err := md.flapsClient.GetProcesses(readCtx, md.app.Name, lm.Machine().ID)
		// Let's not fail the whole deployment because of this, as listen address check is just a warning
		if err != nil {
			if ctx.Err() == nil && readCtx.Err() == context.DeadlineExceeded {
				return processes, uncoveredPorts, foundSockets, uncoveredPorts != nil
			}
			return nil, nil, 0, false
		}
		processes = snapshot

		uncoveredPorts = make(map[int]struct{}, len(expectedTCPPorts))
		for port := range expectedTCPPorts {
			uncoveredPorts[port] = struct{}{}
		}

		foundSockets = 0
		for _, proc := range processes {
			for _, ls := range proc.ListenSockets {
				foundSockets++

				host, portStr, err := net.SplitHostPort(ls.Address)
				if err != nil {
					continue
				}
				port, err := strconv.Atoi(portStr)
				if err != nil {
					continue
				}

				ip := net.ParseIP(host)

				// We don't know VM's internal ipv4 which is also a valid address to bind to.
				// Let's assume that whoever binds to a non-loopback address knows what they are doing.
				// If we expose this address to flyctl later, we can revisit this logic.
				if !ip.IsLoopback() {
					delete(uncoveredPorts, port)
				}
			}
		}

		// Success: every expected TCP port is covered by a non-loopback listener.
		if len(uncoveredPorts) == 0 {
			return processes, uncoveredPorts, foundSockets, true
		}

		// If we're out of time, return the last snapshot so the caller can warn.
		if !time.Now().Before(deadline) {
			return processes, uncoveredPorts, foundSockets, true
		}

		wait := b.NextBackOff()
		if wait <= 0 {
			wait = 500 * time.Millisecond
		}
		if remaining := time.Until(deadline); remaining < wait {
			wait = remaining
		}
		if wait <= 0 {
			continue
		}

		select {
		case <-ctx.Done():
			return processes, uncoveredPorts, foundSockets, false
		case <-time.After(wait):
		}
	}
}

type smokeChecksError struct {
	logs      string
	machineID string
	err       error
}

func (s smokeChecksError) Error() string {
	return fmt.Sprintf("smoke checks for %s failed: %s", s.machineID, s.err)
}

func (s smokeChecksError) Unwrap() error {
	return s.err
}

func (s smokeChecksError) Suggestion() string {
	var suggestion string
	suggestion += fmt.Sprintf("Smoke checks for %s failed: %v\n", s.machineID, s.err)
	suggestion += fmt.Sprintf("Check its logs: here's the last lines below, or run 'fly logs -i %s':\n", s.machineID)
	suggestion += s.logs

	return suggestion
}

func (md *machineDeployment) doSmokeChecks(ctx context.Context, lm machine.LeasableMachine, showLogs bool) error {
	ctx, span := tracing.GetTracer().Start(ctx, "smoke_checks", trace.WithAttributes(attribute.String("machine.ID", lm.Machine().ID)))
	defer span.End()

	if md.skipSmokeChecks {
		span.AddEvent("skipped")

		return nil
	}

	err := lm.WaitForSmokeChecksToPass(ctx)
	if err == nil {
		return nil
	}

	smokeErr := &smokeChecksError{
		machineID: lm.Machine().ID,
		err:       err,
	}

	if showLogs {
		resumeLogFn := statuslogger.Pause(ctx)
		defer resumeLogFn()

		logs, _, logErr := md.apiClient.GetAppLogs(ctx, md.app.Name, "", md.appConfig.PrimaryRegion, lm.Machine().ID)
		switch {
		case logErr == nil:
			for _, l := range logs {
				// Ideally we should use the machine version here, but it's not available in the logs.
				if l.Timestamp >= lm.Machine().UpdatedAt {
					smokeErr.logs += fmt.Sprintf("%s\n", l.Message)
				}
			}
		case fly.IsNotAuthenticatedError(logErr):
			span.AddEvent("not authorized to retrieve logs")
			fmt.Fprintf(md.io.ErrOut, "Warn: not authorized to retrieve app logs (this can happen when using deploy tokens), so we can't show you what failed. Use `fly logs -i %s` or open the monitoring dashboard to see them: https://fly.io/apps/%s/monitoring?region=&instance=%s\n", lm.Machine().ID, md.appConfig.AppName, lm.Machine().ID)
			smokeErr.logs = "<not authorized to retrieve logs>"
		default:
			span.AddEvent("error retrieving machine logs")
			fmt.Fprintf(md.io.ErrOut, "Warn: got an error retrieving the logs so we can't show you what failed. Use `fly logs -i %s` or open the monitoring dashboard to see them: https://fly.io/apps/%s/monitoring?region=&instance=%s\n", lm.Machine().ID, md.appConfig.AppName, lm.Machine().ID)
			smokeErr.logs = fmt.Sprintf("<error fetching logs, try `fly logs -i %s>", smokeErr.machineID)
		}
	}

	tracing.RecordErrorEvent(ctx, span, smokeErr)

	return smokeErr
}

// maxAAAAAnswers is the most AAAA records DNS has been seen to return for an
// app's fly.dev hostname, however many IPv6 addresses the app has.
const maxAAAAAnswers = 10

func (md *machineDeployment) checkDNS(ctx context.Context, resolver string) error {
	// UDP can lose a query or its reply. Give up on each one well before the
	// retry loop below does, so it gets to ask again.
	c := dns.Client{Timeout: 5 * time.Second}
	return md.checkDNSWithExchange(ctx, resolver, c.ExchangeContext)
}

func (md *machineDeployment) checkDNSWithExchange(ctx context.Context, resolver string, exchange func(context.Context, *dns.Msg, string) (*dns.Msg, time.Duration, error)) error {
	ctx, span := tracing.GetTracer().Start(ctx, "check_dns")
	defer span.End()
	ctx, cancel := context.WithTimeoutCause(ctx, time.Second*70, fmt.Errorf("checking deployment DNS: %w", context.DeadlineExceeded))
	defer cancel()

	appURL := md.appConfig.URL()
	if appURL == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	flapsClient := flapsutil.ClientFromContext(ctx)
	ipRes, err := flapsClient.GetIPAssignments(requestauth.WithOrganizations(ctx, uint64(md.app.Organization.InternalNumericID)), md.app.Name)
	if err != nil {
		tracing.RecordError(ctx, span, err, "failed to get ip addresses")

		return err
	}
	ipAddrs := ipRes.IPs

	if len(ipAddrs) > 0 {
		iostreams := iostreams.FromContext(ctx)
		fmt.Fprintf(iostreams.ErrOut, "Checking DNS configuration for %s\n", md.colorize.Bold(appURL.Hostname()))

		fqdn := dns.Fqdn(appURL.Hostname())

		b := backoff.NewExponentialBackOff()
		b.InitialInterval = 1 * time.Second
		b.MaxInterval = 5 * time.Second

		// NO_PROXY describes HTTP destinations. It says nothing about whether
		// this host can send UDP to the public resolver.
		proxies := httpproxy.FromEnvironment()
		probe := proxies.HTTPProxy != "" || proxies.HTTPSProxy != ""
		skipReason := ""

		// New records take a while to appear, so expect failed attempts. Trace
		// only the last failure, and only if the check gives up on it.
		attempts := 0
		const maxDeniedWrites = 3
		deniedWrites := 0
		var lastFailure error
		var lastFailureDescription string
		_, err = backoff.Retry(ctx, func() (any, error) {
			attempts++
			m := new(dns.Msg)

			_, ulaBlock, _ := net.ParseCIDR("fc00::/7")

			var numIPv4, numIPv6 int
			for _, ipAddr := range ipAddrs {
				if ip := net.ParseIP(ipAddr.IP); ip != nil && ulaBlock.Contains(ip) {
					continue
				}
				if strings.Contains(ipAddr.IP, ".") && (ipAddr.Region == "global" || ipAddr.Shared) {
					numIPv4 += 1
				} else if strings.Contains(ipAddr.IP, ":") && ipAddr.Region == "global" {
					numIPv6 += 1
				}
			}

			span.SetAttributes(attribute.Int("v4_count", numIPv4))
			span.SetAttributes(attribute.Int("v6_count", numIPv6))

			m.SetQuestion(fqdn, dns.TypeA)
			span.SetAttributes(attribute.String("v4_question", m.String()))
			queryCtx := ctx
			if probe {
				var cancelProbe context.CancelFunc
				queryCtx, cancelProbe = context.WithTimeout(ctx, 2*time.Second)
				defer cancelProbe()
			}
			answerv4, _, err := exchange(queryCtx, m, resolver)
			if probe && err != nil && ctx.Err() == nil {
				var networkError *net.OpError
				if errors.As(err, &networkError) || errors.Is(err, context.DeadlineExceeded) {
					skipReason = "could not be reached directly"
					return nil, nil
				}
			}
			probe = false
			if err != nil {
				lastFailure, lastFailureDescription = err, "failed to exchange v4"
				// Waiting for propagation won't help if the OS won't send the
				// query. Allow two retries and keep the full window if any of
				// the first three attempts got a reply or a different error.
				if attempts <= maxDeniedWrites && isDeniedDNSWrite(err) && ctx.Err() == nil {
					deniedWrites++
					if deniedWrites == maxDeniedWrites {
						return nil, backoff.Permanent(err)
					}
				}

				return nil, err
			} else if answerv4.Rcode == dns.RcodeRefused {
				// Some networks answer for public resolvers and refuse every
				// query. That says nothing about the app's records, and asking
				// again almost never helps, so don't hold up the deploy.
				span.SetAttributes(attribute.String("v4_answer", answerv4.String()))
				skipReason = "refused the query"

				return nil, nil
			} else if len(answerv4.Answer) != numIPv4 {
				span.SetAttributes(attribute.String("v4_answer", answerv4.String()))
				lastFailureDescription = "v4 response count mismatch"
				lastFailure = errors.New(lastFailureDescription)

				return nil, fmt.Errorf("expected %d A records for %s, got %d", numIPv4, fqdn, len(answerv4.Answer))
			}

			m.SetQuestion(fqdn, dns.TypeAAAA)
			span.SetAttributes(attribute.String("v6_question", m.String()))
			answerv6, _, err := exchange(ctx, m, resolver)
			if err != nil {
				lastFailure, lastFailureDescription = err, "failed to exchange v6"

				return nil, err
			} else if answerv6.Rcode == dns.RcodeRefused {
				span.SetAttributes(attribute.String("v6_answer", answerv6.String()))
				skipReason = "refused the query"

				return nil, nil
			} else if n := len(answerv6.Answer); n < min(numIPv6, maxAAAAAnswers) || n > numIPv6 {
				span.SetAttributes(attribute.String("v6_answer", answerv6.String()))
				lastFailureDescription = "v6 response count mismatch"
				lastFailure = errors.New(lastFailureDescription)

				return nil, fmt.Errorf("expected %d AAAA records for %s, got %d", numIPv6, fqdn, len(answerv6.Answer))
			}

			return nil, nil
		}, backoff.WithBackOff(b), backoff.WithMaxElapsedTime(60*time.Second))
		span.SetAttributes(attribute.Int("attempts", attempts))
		if err != nil {
			tracing.RecordError(ctx, span, lastFailure, lastFailureDescription)
		}

		if skipReason != "" {
			fmt.Fprintf(iostreams.ErrOut, "Skipping DNS verification because the public resolver %s.\n", skipReason)
		} else if err != nil {
			fmt.Fprintf(iostreams.ErrOut, "%s DNS verification failed: %v\n", md.colorize.Yellow("WARNING:"), err)
			if deniedWrites == maxDeniedWrites {
				fmt.Fprintln(iostreams.ErrOut, "Your app is deployed. flyctl could not send the DNS query.")
			} else {
				fmt.Fprintf(iostreams.ErrOut, "Your app is deployed but DNS may take a few minutes to propagate globally\n")
			}
		} else {
			fmt.Fprintf(iostreams.ErrOut, "%s\n", md.colorize.Green("✓ DNS configuration verified"))
		}

		return err
	} else {
		return nil
	}
}

func isDeniedDNSWrite(err error) bool {
	op, ok := errors.AsType[*net.OpError](err)
	return ok && op.Op == "write" && op.Net == "udp" && errors.Is(op.Err, syscall.EPERM)
}

func (md *machineDeployment) staticsUseTigris(ctx context.Context) bool {
	return slices.ContainsFunc(md.appConfig.Statics, statics.StaticIsCandidateForTigrisPush)
}
