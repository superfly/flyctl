package deploy

import (
	"container/ring"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/samber/lo"
	"github.com/sourcegraph/conc/pool"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/appsecrets"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/format"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/statuslogger"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/logs"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
)

const releaseCommandAttemptKey = "fly_release_command_attempt"

var natsConnectTimeout = 10 * time.Second

const releaseCommandLaunchLeaseTimeout = 15 * time.Second

var releaseCommandLeaseRetryDelay = 100 * time.Millisecond

func (md *machineDeployment) runReleaseCommands(ctx context.Context) error {
	err := md.runReleaseCommand(ctx, "release")

	if err == nil {
		seedCommand := appconfig.SeedCommandFromContext(ctx)

		if seedCommand != "" {
			md.appConfig.Deploy.ReleaseCommand = seedCommand
			err = md.runReleaseCommand(ctx, "seed")
		}
	}

	return err
}

func (md *machineDeployment) runReleaseCommand(ctx context.Context, commandType string) (err error) {
	ctx, span := tracing.GetTracer().Start(ctx, "run_"+commandType+"_cmd")
	defer func() {
		if err != nil {
			tracing.RecordError(ctx, span, err, "failed to run "+commandType+"_cmd")
		}
		span.End()
	}()

	if md.appConfig.Deploy == nil || md.appConfig.Deploy.ReleaseCommand == "" {
		span.AddEvent("no " + commandType + " command")

		return nil
	}
	// Stop renewal on return. After Start, an error can leave the guest running,
	// so let its last lease expire unless destruction was confirmed.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	fmt.Fprintf(md.io.ErrOut, "Running %s %s_command: %s\n",
		md.colorize.Bold(md.app.Name),
		commandType,
		md.appConfig.Deploy.ReleaseCommand,
	)
	ctx, loggerCleanup := statuslogger.SingleLine(ctx, true)
	defer func() {
		if err != nil {
			statuslogger.Failed(ctx, err)
		}
		loggerCleanup(false)
	}()

	logOpts := &logs.LogOptions{
		AppName:    appconfig.NameFromContext(ctx),
		RegionCode: flag.NormalizeRegionList(config.FromContext(ctx).Region),
		NoTail:     false,
	}
	var stream logs.LogStream

	var eg errgroup.Group
	var recoveredStart func(context.Context) error
	eg.Go(func() error {
		var err error
		recoveredStart, err = md.createOrUpdateReleaseCmdMachine(ctx, commandType)
		if err != nil {
			tracing.RecordError(ctx, span, err, "failed to create "+commandType+" cmd machine")

			return fmt.Errorf("error running %s_command machine: %w", commandType, err)
		}

		return nil
	})
	eg.Go(func() error {
		// Running out of time is expected: polling takes over below.
		ctx, cancel := context.WithTimeoutCause(ctx, natsConnectTimeout, flyerr.Expected(fmt.Errorf("connecting release command log stream: %w", context.DeadlineExceeded)))
		defer cancel()

		stream, err = logs.NewNatsStream(ctx, md.apiClient, md.flapsClient, logOpts)
		if err != nil {
			// Silently fallback to app logs polling if NATS streaming client is unavailable.
			stream = logs.NewPollingStream(md.apiClient)
		}

		return nil
	})
	if err = eg.Wait(); err != nil {
		// Setup failed before Stream could take ownership of the NATS connection.
		if closer, ok := stream.(interface{ Close() }); ok {
			closer.Close()
		}

		md.releaseCommandLease(ctx)

		return err
	}
	releaseCmdMachine := md.releaseCommandMachine.GetMachines()[0]

	fmt.Fprintln(md.io.ErrOut, "Starting machine")
	logOpts.VMID = releaseCmdMachine.Machine().ID
	verbose := flag.GetBool(ctx, "verbose")
	waitForLogs, stopLogs := md.streamReleaseCommandLogs(ctx, stream, logOpts, verbose)
	defer stopLogs()

	if recoveredStart == nil {
		err = startReleaseCommandMachine(ctx, func(ctx context.Context) error {
			_, startErr := md.flapsClient.Start(fly.WithoutHTTPRetries(ctx), md.app.Name, releaseCmdMachine.Machine().ID, releaseCmdMachine.Machine().LeaseNonce)

			return md.checkReleaseCommandStart(ctx, releaseCmdMachine.Machine(), startErr)
		}, md.waitTimeout, true)
	} else {
		err = recoveredStart(ctx)
		releaseCmdMachine = md.releaseCommandMachine.GetMachines()[0]
	}
	var exit *releaseExitReceipt
	var verifiedExit *verifiedReleaseExitError
	if errors.As(err, &verifiedExit) {
		exit = verifiedExit.exit
		if err = md.waitForReleaseCommandDestroyed(ctx, releaseCmdMachine); err != nil {
			return err
		}
	} else {
		startTimedOut := errors.Is(err, errReleaseCommandStartTimedOut)
		if startTimedOut {
			err = nil
		}
		if err != nil {
			md.printReleaseLine(fmt.Sprintf("error starting %s_command machine: %v", commandType, err))

			return
		}

		// FIXME: consolidate this wait stuff with deploy waits? Especially once we improve the outpu
		err = md.waitForReleaseCommandToFinish(ctx, releaseCmdMachine)
		if err != nil {
			tracing.RecordError(ctx, span, err, "failed to wait for "+commandType+" cmd machine")

			return err
		}
		lastExitEvent, err := releaseCmdMachine.WaitForEventTypeAfterType(ctx, "exit", "start", md.releaseCmdTimeout, true)
		if err != nil {
			return fmt.Errorf("error finding the %s_command machine %s exit event: %w", commandType, releaseCmdMachine.Machine().ID, err)
		}
		if startTimedOut {
			exit, err = md.explicitReleaseExit(ctx, releaseCmdMachine.Machine(), lastExitEvent.ID)
		} else {
			exit, err = releaseExitFromRequest(lastExitEvent.Request)
		}
		if err != nil {
			return fmt.Errorf("error get %s_command machine %s exit code: %w", commandType, releaseCmdMachine.Machine().ID, err)
		}
	}

	if verbose {
		waitForLogs()
	}

	exitCode, reason := *exit.ExitCode, exit.abnormalReason()
	if exitCode != 0 || reason != "" {
		statuslogger.LogStatus(ctx, statuslogger.StatusFailure, commandType+"_command failed")

		// Preemptive cleanup of the logger so that the logs have a clean place to write to
		loggerCleanup(false)

		id := releaseCmdMachine.Machine().ID
		if exitCode == 0 {
			err = fmt.Errorf("machine %s stopped abnormally: %s", id, reason)
			fmt.Fprintf(md.io.ErrOut, "Error %s_command failed: %v.\n", commandType, err)
		} else {
			fmt.Fprintf(md.io.ErrOut, "Error release_command failed running on machine %s with exit code %s.\n",
				md.colorize.Bold(id), md.colorize.Red(strconv.Itoa(exitCode)))
			err = fmt.Errorf("machine %s exited with non-zero status of %d", id, exitCode)
			// A signal can arrive as 128 + signal with no separate signal field.
			if exitCode > 0 && exitCode <= 128 && reason == "" {
				err = flyerr.Expected(err)
			}
		}

		if !verbose {
			fmt.Fprintf(md.io.ErrOut, "Checking logs: fetching the last 100 lines below:\n")
			waitForLogs()
		}

		return err
	}
	statuslogger.LogfStatus(ctx,
		statuslogger.StatusSuccess,
		"%s_command %s completed successfully",
		commandType,
		md.colorize.Bold(releaseCmdMachine.Machine().ID),
	)

	return nil
}

func (md *machineDeployment) releaseCommandLease(ctx context.Context) {
	if releaseErr := md.releaseCommandMachine.ReleaseLeases(fly.WithoutHTTPRetries(ctx)); releaseErr != nil {
		tracing.RecordError(ctx, trace.SpanFromContext(ctx), releaseErr, "failed to release release command machine lease")
	}
}

func (md *machineDeployment) printReleaseLine(line string) {
	md.releaseOutputMu.Lock()
	defer md.releaseOutputMu.Unlock()
	fmt.Fprintln(md.io.ErrOut, line)
}

// streamReleaseCommandLogs prints logs as they arrive in verbose mode. Otherwise
// wait prints the last 100 lines on failure. Always call stop before returning.
func (md *machineDeployment) streamReleaseCommandLogs(ctx context.Context, stream logs.LogStream, opts *logs.LogOptions, verbose bool) (wait, stop func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	stopped := fmt.Errorf("release command log streaming stopped: %w", context.Canceled)
	entries := stream.Stream(ctx, opts)
	done := make(chan struct{})
	var logErr error
	var buf *ring.Ring
	if !verbose {
		buf = ring.New(100)
	}
	go func() {
		defer close(done)
		defer cancel(stopped)
		for {
			select {
			case <-ctx.Done():
				return
			case entry, ok := <-entries:
				if !ok {
					// Both producers set Err before closing the channel.
					logErr = stream.Err()

					return
				}
				ts, err := time.Parse(time.RFC3339Nano, entry.Timestamp)
				if err != nil {
					cancel(errors.New("failed parsing release command log timestamp"))

					return
				}
				msg := fmt.Sprintf("%s %s", md.colorize.Gray(format.Time(ts)), entry.Message)
				if verbose {
					md.printReleaseLine(msg)
				} else {
					buf.Value = msg
					buf = buf.Next()
				}
				if strings.Contains(entry.Message, "Main child exited normally") {
					return
				}
			}
		}
	}()

	// Cancellation alone doesn't mean the reader has finished writing.
	stop = func() {
		cancel(stopped)
		<-done
	}
	wait = func() {
		select {
		case <-done:
			if fly.IsNotAuthenticatedError(logErr) {
				id := opts.VMID
				fmt.Fprintf(md.io.ErrOut, "Warn: not authorized to retrieve app logs (this can happen when using deploy tokens). Use `fly logs -i %s` or open the monitoring dashboard to see them: https://fly.io/apps/%s/monitoring?region=&instance=%s\n", id, md.appConfig.AppName, id)
			} else if logErr != nil && !errors.Is(logErr, context.Canceled) {
				fmt.Fprintf(md.io.ErrOut, "error getting release command logs: %v\n", logErr)
			}
		case <-time.After(20 * time.Second):
			stop()
			fmt.Fprintln(md.io.ErrOut, "timeout waiting for release command logs")
		}

		if buf != nil {
			buf.Do(func(str any) {
				if str != nil {
					fmt.Fprintln(md.io.ErrOut, str)
				}
			})
		}
	}

	return wait, stop
}

// machineHostDedicationID resolves the host dedication ID from whichever machine
// config is available - the full Config, or the partial IncompleteConfig that's
// all we get for a machine on a non-ok host.
func machineHostDedicationID(m *fly.Machine) string {
	cfg := m.GetConfig()
	if cfg == nil || cfg.Guest == nil {
		return ""
	}

	return cfg.Guest.HostDedicationID
}

// dedicatedHostIdMismatch checks if the dedicatedHostID on a machine is the same as the one set in the fly.toml
// a mismatch will result in a delete+recreate op
func dedicatedHostIdMismatch(m *fly.Machine, ac *appconfig.Config) bool {
	return strings.TrimSpace(ac.HostDedicationID) != "" && machineHostDedicationID(m) != ac.HostDedicationID
}

func (md *machineDeployment) createOrUpdateReleaseCmdMachine(ctx context.Context, commandType string) (func(context.Context) error, error) {
	span := trace.SpanFromContext(ctx)

	// Existent release command machines must be destroyed if not already, are set to auto-destroy anyways
	if !md.releaseCommandMachine.IsEmpty() {
		mPool := pool.New().WithErrors().WithMaxGoroutines(4).WithContext(ctx)
		for _, m := range md.releaseCommandMachine.GetMachines() {
			mPool.Go(func(ctx context.Context) error {
				return md.destroyOldReleaseCommandMachine(ctx, m)
			})
		}
		if err := mPool.Wait(); err != nil {
			tracing.RecordError(ctx, span, err, "failed to destroy old release_command machine")

			return nil, err
		}
	}

	return md.createReleaseCommandMachine(ctx, commandType)
}

func (md *machineDeployment) destroyOldReleaseCommandMachine(ctx context.Context, m machine.LeasableMachine) error {
	waitCtx, cancel, _ := machine.ResolveWaitTimeoutContext(ctx, md.releaseCmdTimeout, true)
	defer cancel()
	delay := releaseCommandLeaseRetryDelay
	retriedRateLimit := false
	for {
		err := m.Destroy(fly.WithoutHTTPRetries(waitCtx), true)
		if err == nil || isReleaseCommandNotFound(err) {
			return nil
		}
		// This attempt was refused before Destroy ran. Give the limiter
		// at least a second to refill without shortening the lease backoff.
		if !retriedRateLimit && isReleaseCommandCleanupRateLimit(err) {
			retriedRateLimit = true
			delay = max(delay, time.Second)
		} else if !isReleaseCommandLeaseConflict(err) {
			return err
		}
		timer := time.NewTimer(delay)
		delay = min(2*delay, 2*time.Second)
		select {
		case <-waitCtx.Done():
			timer.Stop()
		case <-timer.C:
		}
		// The timer can fire at the deadline before cancellation is delivered.
		cause := context.Cause(waitCtx)
		if deadline, ok := waitCtx.Deadline(); cause == nil && ok && time.Until(deadline) <= 0 {
			cause = context.DeadlineExceeded
		}
		if cause != nil {
			return fmt.Errorf("wait to clean up release_command machine %s: %w", m.Machine().ID, cause)
		}
	}
}

func (md *machineDeployment) createReleaseCommandMachine(ctx context.Context, commandType string) (func(context.Context) error, error) {
	ctx, span := tracing.GetTracer().Start(ctx, "create_release_cmd_machine")
	defer span.End()

	launchInput, err := md.launchInputForReleaseCommand(nil)
	if err != nil {
		return nil, err
	}

	attempt := rand.Text()
	launchInput.Config.Metadata[releaseCommandAttemptKey] = attempt
	leaseDuration := md.releaseCommandLeaseDuration()
	leaseTTL := min(leaseDuration, releaseCommandLaunchLeaseTimeout)
	launchInput.LeaseTTL = max(1, int(leaseTTL.Seconds()))
	// A failed response can arrive after create commits. Issue a single write
	// so the attempt marker identifies only one create request.
	sent := leaseSent()
	releaseCmdMachine, err := md.flapsClient.Launch(fly.WithoutHTTPRetries(ctx), md.app.Name, *launchInput)
	var recoveredStart func(context.Context) error
	if err != nil {
		var responseErr *flaps.FlapsError
		if errors.As(err, &responseErr) && responseErr.ResponseStatusCode == http.StatusRequestTimeout && md.releaseId != "" && md.waitTimeout > 0 {
			deadline := time.Now().Add(md.waitTimeout)
			waitCtx, cancel := context.WithDeadline(ctx, deadline)
			candidate := md.findReleaseCommandMachine(waitCtx, attempt)
			cancel()
			if candidate != nil {
				recoveredStart = func(ctx context.Context) error {
					recoveryCtx, cancel := context.WithDeadline(ctx, deadline)
					defer cancel()
					return md.startRecoveredReleaseCommandMachine(recoveryCtx, ctx, candidate, attempt)
				}
				releaseCmdMachine, err = candidate, nil
			}
		}
		if err != nil {
			tracing.RecordError(ctx, span, err, "failed to create release command machine")
			return nil, fmt.Errorf("error creating a release_command machine: %w%s", withRegionAdvice(ctx, err), releaseCommandMachineLimitHint(err, md.app.Name, md.groupsWithSpareMachines()))
		}
	}

	statuslogger.Logf(ctx, "Created release_command machine %s", md.colorize.Bold(releaseCmdMachine.ID))
	// Save the lease for cleanup even if image selection fails.
	md.releaseCommandMachine = machine.NewMachineSet(md.flapsClient, md.io, md.app.Name, []*fly.Machine{releaseCmdMachine}, true)
	if md.needsReleaseImagePin() {
		// Without a build or explicit digest, this version selects the image
		// for the seed command and app. Reject an unknown selection before Start.
		d := releaseCmdMachine.ImageRef.Digest
		if releaseCmdMachine.Config == nil || releaseCmdMachine.Config.Image != md.img || digest.Digest(d).Validate() != nil {
			return nil, fmt.Errorf("cannot verify the release command image for %s, retry with an explicit digest", md.img)
		}
		md.imgPin = md.img + "@" + d
	}
	if recoveredStart != nil {
		return recoveredStart, nil
	}
	if releaseCmdMachine.LeaseNonce == "" {
		return nil, fmt.Errorf("missing lease for release_command machine %s", releaseCmdMachine.ID)
	}
	if err := md.releaseCommandMachine.GetMachines()[0].RefreshLease(fly.WithoutHTTPRetries(ctx), leaseDuration); err != nil {
		return nil, fmt.Errorf("refresh lease for release_command machine %s: %w", releaseCmdMachine.ID, err)
	}
	md.releaseCommandMachine.StartBackgroundLeaseRefresh(fly.WithoutHTTPRetries(ctx), leaseDuration, md.releaseCommandLeaseRefreshDelay())

	lm := md.releaseCommandMachine.GetMachines()[0]
	waiting := time.Now()
	if err := lm.WaitForState(ctx, fly.MachineStateStopped, md.waitTimeout, machine.WithJustCreated()); err != nil {
		timeoutErr := suggestChangeWaitTimeout(err, "wait-timeout")
		var timeout machine.WaitTimeoutErr
		if commandType == "release" && md.defaultWait && md.waitTimeout == DefaultWaitTimeout && errors.As(err, &timeout) {
			return md.waitForLateReleaseMachine(ctx, lm, attempt, sent, waiting.Add(md.waitTimeout+30*time.Second), timeoutErr)
		}

		return nil, timeoutErr
	}

	return nil, nil
}

// groupsWithSpareMachines lists, sorted, the process groups that run more
// than one Machine.
func (md *machineDeployment) groupsWithSpareMachines() []string {
	if md.machineSet == nil {
		return nil
	}

	counts := map[string]int{}
	for _, lm := range md.machineSet.GetMachines() {
		counts[lm.Machine().ProcessGroup()]++
	}

	var groups []string
	for group, count := range counts {
		if count > 1 {
			groups = append(groups, group)
		}
	}
	slices.Sort(groups)

	return groups
}

func (md *machineDeployment) findReleaseCommandMachine(ctx context.Context, attempt string) *fly.Machine {
	query := url.Values{"metadata." + releaseCommandAttemptKey: {attempt}}.Encode()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var observed *fly.Machine
	for ctx.Err() == nil {
		matches, err := md.flapsClient.List(ctx, md.app.Name, query)
		if err != nil || len(matches) > 1 || ctx.Err() != nil {
			return nil
		}
		if observed != nil && len(matches) == 0 {
			return nil
		}
		if len(matches) == 1 {
			candidate := matches[0]
			if candidate == nil || candidate.ID == "" || candidate.InstanceID == "" {
				return nil
			}
			if observed != nil && (observed.ID != candidate.ID || observed.InstanceID != candidate.InstanceID) {
				return nil
			}
			observed = candidate
			switch candidate.State {
			case fly.MachineStateStopped:
				if (candidate.Config != nil && !md.matchesReleaseCommandConfig(candidate.Config, attempt)) ||
					(len(candidate.Events) > 0 && !hasOnlyCreationEvents(candidate.Events)) {
					return nil
				}
				fresh, err := md.flapsClient.Get(ctx, md.app.Name, candidate.ID)
				if err != nil || ctx.Err() != nil || !md.isUnstartedReleaseCommandMachine(candidate, fresh, attempt) {
					return nil
				}

				return fresh
			case fly.MachineStateCreated, "pending":
				// The build is still preparing the skip-launch Machine.
			default:
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}

	return nil
}

func (md *machineDeployment) startRecoveredReleaseCommandMachine(ctx, ownerCtx context.Context, candidate *fly.Machine, attempt string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	appName := md.app.Name
	ttl := 120
	// The lease endpoint treats an empty nonce as a new lease. Use the SDK's
	// one-shot POST here because AcquireLease retries ambiguous responses.
	lease, err := md.acquireLeaseAfterLostLaunch(ctx, candidate.ID, ttl)
	if err != nil {
		return fmt.Errorf("acquire lease for recovered release_command machine %s: %w", candidate.ID, err)
	}
	if lease == nil || lease.Status != "success" || lease.Data == nil || lease.Data.Nonce == "" {
		return fmt.Errorf("missing lease for recovered release_command machine %s", candidate.ID)
	}
	nonce := lease.Data.Nonce
	releaseLease := true
	defer func() {
		if !releaseLease {
			// An ambiguous Start may still be in flight. Leave its fence in place
			// until the server expires the lease.
			return
		}
		// Release our lease even if the start attempt used the remaining time.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 500*time.Millisecond)
		defer cancel()
		if err := md.flapsClient.ReleaseLease(fly.WithoutHTTPRetries(cleanupCtx), appName, candidate.ID, nonce); err != nil {
			tracing.RecordError(ctx, trace.SpanFromContext(ctx), err, "failed to release recovered release command machine lease")
		}
	}()
	if lease.Data.Version != candidate.InstanceID {
		return fmt.Errorf("recovered release_command machine %s changed before lease acquisition", candidate.ID)
	}

	// flyd permits a start with any nonce when no lease exists. Send requests
	// only while there is time left on this lease, with room for clock skew.
	leaseCtx, cancel := context.WithDeadline(ctx, time.Unix(lease.Data.ExpiresAt, 0).Add(-5*time.Second))
	defer cancel()

	err = startReleaseCommandMachine(leaseCtx, func(ctx context.Context) error {
		fresh, err := md.flapsClient.Get(ctx, appName, candidate.ID)
		if err != nil {
			return fmt.Errorf("check recovered release_command machine %s: %w", candidate.ID, err)
		}
		if !md.isUnstartedReleaseCommandMachine(candidate, fresh, attempt) ||
			!slices.EqualFunc(candidate.Events, fresh.Events, func(before, after *fly.MachineEvent) bool {
				return before.ID == after.ID
			}) {
			return fmt.Errorf("recovered release_command machine %s is not the unstarted Machine from this release", candidate.ID)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		resp, err := md.flapsClient.Start(fly.WithoutHTTPRetries(ctx), appName, candidate.ID, nonce)
		releaseLease = isReleaseCommandBuildNotReady(err)
		if err != nil {
			err = md.checkReleaseCommandStart(ctx, candidate, err)
			var verifiedExit *verifiedReleaseExitError
			if errors.As(err, &verifiedExit) {
				releaseLease = true
			}

			return err
		}
		if resp == nil || resp.PreviousState != fly.MachineStateStopped {
			return fmt.Errorf("start did not confirm that recovered release_command machine %s was stopped", candidate.ID)
		}

		return nil
	}, md.waitTimeout, false)
	if err == nil || errors.Is(err, errReleaseCommandStartTimedOut) {
		releaseLease = false
		owned := *candidate
		owned.LeaseNonce = nonce
		owner := machine.NewLeasableMachineWithExpiry(md.flapsClient, md.io, appName, &owned, true, time.Unix(lease.Data.ExpiresAt, 0))
		delay := md.releaseCommandLeaseRefreshDelay()
		if refreshErr := owner.RefreshLease(fly.WithoutHTTPRetries(ownerCtx), md.releaseCommandLeaseDuration()); refreshErr != nil {
			if isReleaseCommandNotFound(refreshErr) {
				// A fast command can auto-destroy before renewal. Verify its exit normally.
				return err
			}

			if isReleaseCommandLeaseConflict(refreshErr) || ownerCtx.Err() != nil {
				return fmt.Errorf("refresh recovered release_command machine lease: %w", refreshErr)
			}
			md.printReleaseLine(fmt.Sprintf("Warning: could not refresh the lease for release_command machine %s: %v. Retrying in the background.", candidate.ID, refreshErr))
			// Only the original recovery lease is confirmed. Retry promptly even for a long configured TTL.
			delay = min(delay, time.Second)
		}
		md.releaseCommandMachine = machine.NewMachineSetFromLeasableMachines(owner)
		md.releaseCommandMachine.StartBackgroundLeaseRefresh(fly.WithoutHTTPRetries(ownerCtx), md.releaseCommandLeaseDuration(), delay)
	}

	return err
}

func (md *machineDeployment) releaseCommandLeaseRefreshDelay() time.Duration {
	delay := md.leaseDelayBetween
	if delay <= 0 {
		delay = deploymentLeaseRefreshDelay(md.releaseCommandLeaseDuration())
	}

	return delay
}

func (md *machineDeployment) releaseCommandLeaseDuration() time.Duration {
	if md.leaseTimeout > 0 {
		return md.leaseTimeout
	}

	return DefaultLeaseTtl
}

func (md *machineDeployment) acquireLeaseAfterLostLaunch(ctx context.Context, machineID string, ttl int) (*fly.MachineLease, error) {
	for {
		lease, err := md.flapsClient.RefreshLease(fly.WithoutHTTPRetries(ctx), md.app.Name, machineID, &ttl, "")
		if !isReleaseCommandLeaseConflict(err) {
			return lease, err
		}
		timer := time.NewTimer(releaseCommandLeaseRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, context.Cause(ctx)
		case <-timer.C:
		}
	}
}

func isReleaseCommandCleanupRateLimit(err error) bool {
	var apiErr *flaps.FlapsError

	return errors.As(err, &apiErr) && apiErr.ResponseStatusCode == http.StatusTooManyRequests &&
		apiErr.Error() == "resource_exhausted: rate limit exceeded"
}

func isReleaseCommandLeaseConflict(err error) bool {
	var apiErr *flaps.FlapsError

	return errors.As(err, &apiErr) && apiErr.ResponseStatusCode == http.StatusConflict &&
		strings.Contains(apiErr.Error(), "lease currently held")
}

func isReleaseCommandNotFound(err error) bool {
	var apiErr *flaps.FlapsError

	return errors.As(err, &apiErr) && apiErr.ResponseStatusCode == http.StatusNotFound
}

func (md *machineDeployment) isUnstartedReleaseCommandMachine(candidate, fresh *fly.Machine, attempt string) bool {
	return fresh != nil && fresh.ID == candidate.ID && fresh.InstanceID == candidate.InstanceID &&
		fresh.State == fly.MachineStateStopped && md.matchesReleaseCommandConfig(fresh.Config, attempt) &&
		hasOnlyCreationEvents(fresh.Events)
}

func (md *machineDeployment) matchesReleaseCommandConfig(cfg *fly.MachineConfig, attempt string) bool {
	return cfg != nil && cfg.AutoDestroy &&
		cfg.Metadata[releaseCommandAttemptKey] == attempt &&
		cfg.Metadata[fly.MachineConfigMetadataKeyFlyReleaseId] == md.releaseId &&
		cfg.ProcessGroup() == fly.MachineProcessGroupFlyAppReleaseCommand
}

func (md *machineDeployment) needsReleaseImagePin() bool {
	return !md.restartOnly && md.imgPin == "" && md.img != "" && !strings.Contains(md.img, "@")
}

func (md *machineDeployment) launchInputForReleaseCommand(origMachineRaw *fly.Machine) (*fly.LaunchMachineInput, error) {
	if origMachineRaw == nil {
		origMachineRaw = &fly.Machine{
			Region: md.appConfig.PrimaryRegion,
		}
	}
	// We can ignore the error because ToReleaseMachineConfig fails only
	// if it can't split the command and we test that at initialization
	mConfig, _ := md.appConfig.ToReleaseMachineConfig()
	mConfig.Image = md.img
	if err := md.updateContainerImage(mConfig); err != nil {
		return nil, err
	}
	if mConfig.Guest == nil {
		mConfig.Guest = md.inferReleaseCommandGuest()
	}
	md.setMachineReleaseData(mConfig)

	if hdid := md.appConfig.HostDedicationID; hdid != "" {
		mConfig.Guest.HostDedicationID = hdid
	}

	minvers, err := appsecrets.GetMinvers(md.appConfig.AppName)
	if err != nil {
		return nil, err
	}

	return &fly.LaunchMachineInput{
		ImagePins:         md.imagePins(mConfig),
		Config:            mConfig,
		Region:            origMachineRaw.Region,
		SkipLaunch:        true,
		MinSecretsVersion: minvers,
	}, nil
}

func (md *machineDeployment) inferReleaseCommandGuest() *fly.MachineGuest {
	defaultGuest := fly.MachinePresets[fly.DefaultVMSize]
	desiredGuest := fly.MachinePresets["shared-cpu-2x"]
	if mg := md.machineGuest; mg != nil && (mg.CPUKind != defaultGuest.CPUKind || mg.CPUs != defaultGuest.CPUs || mg.MemoryMB != defaultGuest.MemoryMB) {
		desiredGuest = mg
	}
	if !md.machineSet.IsEmpty() {
		group := md.appConfig.DefaultProcessName()
		ram := func(m *fly.Machine) int {
			if m != nil && m.Config != nil && m.Config.Guest != nil {
				return m.Config.Guest.MemoryMB
			}

			return 0
		}

		maxRamMach := lo.Reduce(md.machineSet.GetMachines(), func(prevBest *fly.Machine, lm machine.LeasableMachine, _ int) *fly.Machine {
			mach := lm.Machine()
			if mach.ProcessGroup() != group {
				return prevBest
			}

			return lo.Ternary(ram(mach) > ram(prevBest), mach, prevBest)
		}, nil)
		if maxRamMach != nil {
			desiredGuest = maxRamMach.Config.Guest
		}
	}

	return helpers.Clone(desiredGuest)
}

// Retry only Start responses that prove the request did not launch the guest.
// flyd uses these while a build finishes or after a failed migration attempt.
func startReleaseCommandMachine(ctx context.Context, start func(context.Context) error, timeout time.Duration, retryMigrationFailure bool) error {
	// Match Machine.WaitForState: zero uses a bounded two-minute fallback.
	if timeout == 0 {
		timeout = 2 * time.Minute
	}
	retryCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var (
		lastRefusal             error
		retriedMigrationFailure bool
	)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if lastRefusal != nil && retryCtx.Err() != nil {
			return fmt.Errorf("machine still unavailable after %s (--wait-timeout): %w", timeout, lastRefusal)
		}
		// Bound further attempts, not an accepted Start. The caller still owns cancellation.
		err := start(ctx)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch {
		case isReleaseCommandBuildNotReady(err):
		case retryMigrationFailure && isReleaseCommandStartMigrationFailed(err) && !retriedMigrationFailure:
			retriedMigrationFailure = true
		default:
			return err
		}
		lastRefusal = err

		timer := time.NewTimer(time.Second)
		select {
		case <-retryCtx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

func isReleaseCommandBuildNotReady(err error) bool {
	var flapsErr *flaps.FlapsError
	return errors.As(err, &flapsErr) &&
		flapsErr.ResponseStatusCode == http.StatusPreconditionFailed &&
		flapsErr.Error() == "failed_precondition: machine build not ready, retry the start request"
}

func isReleaseCommandStartMigrationFailed(err error) bool {
	var flapsErr *flaps.FlapsError
	return errors.As(err, &flapsErr) &&
		flapsErr.ResponseStatusCode == http.StatusConflict &&
		flapsErr.Error() == "aborted: machine can't start at the moment"
}

func (md *machineDeployment) waitForReleaseCommandToFinish(ctx context.Context, releaseCmdMachine machine.LeasableMachine) error {
	err := releaseCmdMachine.WaitForState(ctx, fly.MachineStateStarted, md.waitTimeout)
	if err != nil {
		var flapsErr *flaps.FlapsError
		if errors.As(err, &flapsErr) && flapsErr.ResponseStatusCode == http.StatusNotFound {
			// The machine exited and was destroyed quickly.
			return nil
		}
		err = suggestChangeWaitTimeout(err, "wait-timeout")

		return fmt.Errorf("error waiting for release_command machine %s to start: %w", releaseCmdMachine.Machine().ID, err)
	}

	return md.waitForReleaseCommandDestroyed(ctx, releaseCmdMachine)
}

func (md *machineDeployment) waitForReleaseCommandDestroyed(ctx context.Context, releaseCmdMachine machine.LeasableMachine) error {
	err := releaseCmdMachine.WaitForState(ctx, fly.MachineStateDestroyed, md.releaseCmdTimeout, machine.WithAllowInfinite(true))
	if err != nil {
		err = suggestChangeWaitTimeout(err, "release-command-timeout")

		return fmt.Errorf("error waiting for release_command machine %s to finish running: %w", releaseCmdMachine.Machine().ID, err)
	}
	md.releaseCommandMachine.RemoveMachines(fly.WithoutHTTPRetries(ctx), []machine.LeasableMachine{releaseCmdMachine})

	return nil
}

func hasOnlyCreationEvents(events []*fly.MachineEvent) bool {
	return len(events) >= 2 && events[0] != nil && events[0].ID != "" &&
		events[0].Type == "update" && events[0].Status == "stopped" && hasOnlyLaunchEvents(events[1:], events[0].ID)
}

func hasOnlyLaunchEvents(events []*fly.MachineEvent, stoppedID string) bool {
	expected := [][2]string{{"launch", "created"}, {"launch", "pending"}}
	if len(events) == 3 {
		// flyd can promote the pending launch before reporting it created.
		expected = [][2]string{{"launch", "created"}, {"promote", "pending"}, {"launch", "pending"}}
		if events[1] == nil || events[1].Source != "flyd" {
			return false
		}
	}
	if len(events) < 1 || len(events) > len(expected) {
		return false
	}
	ids := map[string]bool{stoppedID: true}
	for i, e := range events {
		if e == nil || e.ID == "" || ids[e.ID] || e.Type != expected[i][0] || e.Status != expected[i][1] {
			return false
		}
		ids[e.ID] = true
	}

	return true
}
