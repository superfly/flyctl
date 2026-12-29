package machine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	mach "github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/watch"
	"github.com/superfly/flyctl/iostreams"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func newStart() *cobra.Command {
	const (
		short = "Start one or more Fly Machines"
		long  = `Start one or more Fly Machines that aren't running. Pass machine IDs as
arguments; the app is looked up from the first ID unless ` + "`--app`" + `, ` + "`FLY_APP`" + `
or ` + "`fly.toml`" + ` sets it. With no IDs, you pick machines of the app from a list
in a terminal; without a terminal, IDs are required.

The command returns once each start request is accepted, unless you pass
` + "`--wait`" + `, which waits up to five minutes for each machine to start and then
for its health checks to pass. If flyd rate-limits the first start, the command
waits one second and retries once if the machine still has the selected state
and version and the command still holds its lease. If that safety re-read is
itself rate-limited, the command waits one more second and re-reads once before
deciding; it never makes a third start attempt. If a machine is still being created, is
already starting, is stopping or is being replaced by an update, the command waits up to
a minute for that either way. After a stop finishes, it starts the same Machine version.
Use ` + "`fly machine wait`" + ` or
` + "`fly machine status`" + ` to follow the machine's state.`

		usage = "start [<id>...]"
	)

	cmd := command.New(usage, short, long, runMachineStart,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)

	cmd.Args = cobra.ArbitraryArgs

	flag.Add(
		cmd,
		flag.App(),
		flag.AppConfig(),
		selectFlag,
		flag.Bool{
			Name:        "wait",
			Description: "Wait for the Machines to start and pass configured health checks.",
		},
	)

	return cmd
}

// A busy Machine can exhaust flyd's Get allowance before a lease is
// acquired. Recheck that single target once, before any write.
func lookupStartMachine(ctx context.Context, appName, id string) (*fly.Machine, error) {
	client := flapsutil.ClientFromContext(ctx)
	m, err := client.Get(ctx, appName, id)
	if !flydRateLimited(err) {
		return m, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(2 * time.Second):
	}

	current, readErr := client.Get(fly.WithoutHTTPRetries(ctx), appName, id)
	if readErr != nil {
		return nil, readErr
	}
	if current == nil || current.ID != id || current.Version == "" || current.HostStatus != fly.HostStatusOk {
		return nil, err
	}

	return current, nil
}

func flydRateLimited(err error) bool {
	var limit *flaps.FlapsError
	return errors.As(err, &limit) && limit.ResponseStatusCode == http.StatusTooManyRequests &&
		limit.Error() == "resource_exhausted: rate limit exceeded"
}

func runMachineStart(ctx context.Context) (err error) {
	args := flag.Args(ctx)

	var lookup machineLookup
	if len(args) == 1 {
		lookup = lookupStartMachine
	}
	machines, selectedCtx, err := selectManyMachinesWithLookup(ctx, args, lookup)
	if err != nil {
		return command.WithLookupTimeout(ctx, "Machine", err)
	}
	ctx = selectedCtx

	// appName is added to context by selectManyMachines
	appName := appconfig.NameFromContext(ctx)

	// Release the batch leases before observing a refused start.
	type pendingStart struct {
		machine *fly.Machine
		refusal error
	}
	var pending []pendingStart
	err = func() error {
		var leased []*fly.Machine
		var release func()
		err := tracing.WorkflowPhaseWithCode(ctx, "acquire_leases", tracing.WorkflowErrorMachineLease, func(ctx context.Context) error {
			var err error
			leased, release, err = mach.AcquireLeases(ctx, appName, machines)
			return err
		})
		defer release()
		if err != nil {
			return err
		}
		for _, machine := range leased {
			err := startSelected(ctx, appName, machine, false)
			var retryErr *startRetryError
			if errors.As(err, &retryErr) {
				if machine.State != fly.MachineStateCreated || startPreconditionMessage(retryErr) != refusedWhileCreated {
					return retryErr.Unwrap()
				}
				pending = append(pending, pendingStart{machine, retryErr.Unwrap()})
				continue
			}
			if machine.Version != "" && (refusedReplacementStart(err) || startRefusedWhileStopping(err)) {
				pending = append(pending, pendingStart{machine, err})
				continue
			}
			if err != nil {
				return err
			}
		}

		return nil
	}()
	if err != nil {
		return err
	}
	for _, start := range pending {
		if refusedReplacementStart(start.refusal) {
			err = startReplacement(ctx, appName, start.machine, start.refusal)
		} else {
			err = startAfterTransition(ctx, appName, start.machine, start.refusal)
		}
		if err != nil {
			return err
		}
	}

	return nil
}

func startAfterTransition(ctx context.Context, appName string, original *fly.Machine, refusal error) error {
	const timeout = time.Minute
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := flapsutil.ClientFromContext(ctx)
	err := client.Wait(waitCtx, appName, original.ID, flaps.WithWaitVersion(original.Version),
		flaps.WithWaitStates(fly.MachineStateStarted, fly.MachineStateStopped), flaps.WithWaitTimeout(timeout))
	if err != nil {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return fmt.Errorf("%w (waiting for start: %w)", refusal, err)
	}
	// The wait may match a start that has already ended.
	current, err := client.Get(waitCtx, appName, original.ID)
	if err != nil {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return fmt.Errorf("%w (confirming start: %w)", refusal, err)
	}
	if current.Version != original.Version {
		return refusal
	}
	if startPreconditionMessage(refusal) == refusedWhileCreated {
		// Creation can finish on its own. The rate-limit retry used our
		// last Start, so only accept a live confirmation of this version.
		if current.ID != original.ID || current.HostStatus != fly.HostStatusOk || current.State != fly.MachineStateStarted {
			return refusal
		}
		return finishSelectedStart(ctx, appName, current, true, original.Version)
	}
	switch current.State {
	case fly.MachineStateStarted:
		return startSelected(ctx, appName, current, true)
	case fly.MachineStateStopped:
		leased, release, err := mach.AcquireLease(waitCtx, appName, current)
		defer release()
		if err != nil {
			return err
		}
		if leased != current {
			return fmt.Errorf("machine %s changed while acquiring its lease", current.ID)
		}

		var confirmed bool
		err = tracing.WorkflowPhase(ctx, "request_start", func(ctx context.Context) error {
			// The stop deadline bounds polling and revalidation. Once those
			// succeed, let Start finish under the caller and lease deadlines.
			deadline, _ := waitCtx.Deadline()
			checkCtx, cancel := context.WithDeadline(ctx, deadline)
			defer cancel()
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				if checkCtx.Err() != nil {
					return context.Cause(checkCtx)
				}
				var err error
				confirmed, err = startWithChecks(ctx, checkCtx, appName, leased, fly.MachineStateStopped)
				if err == nil || !startRefusedWhileStopping(err) {
					return err
				}
				select {
				case <-checkCtx.Done():
					return context.Cause(checkCtx)
				case <-ticker.C:
				}
			}
		})
		if err != nil {
			return err
		}

		return finishSelectedStart(ctx, appName, leased, confirmed, "")
	default:
		return refusal
	}
}

type startRetryError struct{ error }

func (e *startRetryError) Unwrap() error { return e.error }

// Selection can race a guest exit. Send the event we saw only for a
// running guest or its stopped exit. Builds have a separate handoff.
func startEventID(machine *fly.Machine) string {
	if machine.LeaseNonce == "" || machine.Version == "" || machine.HostStatus != fly.HostStatusOk {
		return ""
	}
	for _, event := range machine.Events {
		if event == nil || event.Status != machine.State {
			return ""
		}
		if machine.State == fly.MachineStateStarted {
			return event.ID
		}
		// Non-status updates inherit the preceding state.
		switch event.Type {
		case "metadata_update", "cordon", "uncordon", "promote", "rootfs_usage":
			continue
		case "exit", "crash":
			if machine.State == fly.MachineStateStopped && event.Source == "flyd" {
				return machine.Events[0].ID
			}
		}

		return ""
	}

	return ""
}

func startSelected(ctx context.Context, appName string, machine *fly.Machine, confirmedStart bool) error {
	var err error
	if !confirmedStart {
		if err = tracing.WorkflowPhase(ctx, "request_start", func(ctx context.Context) error {
			err := Start(flapsutil.WithSingleStart(ctx, startEventID(machine)), appName, machine)
			if machine.Version == "" || err == nil {
				return err
			}
			if machine.LeaseNonce != "" && flydRateLimited(err) {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(time.Second):
				}
				confirmedStart, err = startIfStillIn(ctx, appName, machine, machine.State)
				if err != nil {
					return &startRetryError{err}
				}

				return nil
			}
			refusal := startPreconditionMessage(err)
			if refusal == buildNotReady {
				// A build can already report stopped. Start waits on the build owner.
				retryCtx, cancel := context.WithTimeout(ctx, time.Minute)
				defer cancel()
				confirmedStart, err = startIfStillIn(retryCtx, appName, machine, fly.MachineStateStopped)
				return err
			}
			created := refusal == refusedWhileCreated
			if !created && !startAlreadyInProgress(err) && !startTimedOutWhileStarting(err) {
				return err
			}

			states := []string{fly.MachineStateStarted}
			if created {
				states = append(states, fly.MachineStateStopped)
			}
			const timeout = time.Minute
			waitCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			err = flapsutil.ClientFromContext(ctx).Wait(waitCtx, appName, machine.ID,
				flaps.WithWaitVersion(machine.Version), flaps.WithWaitStates(states...), flaps.WithWaitTimeout(timeout))
			if err != nil {
				return fmt.Errorf("waiting for machine %s to finish starting: %w", machine.ID, err)
			}

			if created {
				confirmedStart, err = startIfStillIn(waitCtx, appName, machine, fly.MachineStateStopped)
				return err
			}
			confirmedStart = true

			return nil
		}); err != nil {
			return err
		}
	}

	return finishSelectedStart(ctx, appName, machine, confirmedStart, "")
}

func finishSelectedStart(ctx context.Context, appName string, machine *fly.Machine, confirmedStart bool, healthVersion string) error {
	var err error
	if flag.GetBool(ctx, "wait") {
		if !confirmedStart {
			if err = tracing.WorkflowPhase(ctx, "wait_for_start", func(ctx context.Context) error {
				return mach.WaitForStartOrStop(ctx, appName, machine, "start", 5*time.Minute)
			}); err != nil {
				return err
			}
		}
		if len(machine.Checks) > 0 {
			if err = tracing.WorkflowPhase(ctx, "wait_for_health_checks", func(ctx context.Context) error {
				return watch.MachineVersionChecks(ctx, appName, machine, healthVersion)
			}); err != nil {
				return err
			}
		}
	}
	fmt.Fprintf(iostreams.FromContext(ctx).Out, "%s has been started\n", machine.ID)

	return nil
}

func refusedReplacementStart(err error) bool {
	var apiErr *flaps.FlapsError
	if !errors.As(err, &apiErr) || apiErr.ResponseStatusCode != http.StatusPreconditionFailed {
		return false
	}
	const refusal = "machine getting replaced, refusing to start"
	msg := strings.TrimPrefix(apiErr.Error(), "failed_precondition: ")

	return msg == refusal || msg == refusal+". Retry the start request after the replacement finishes"
}

func startReplacement(ctx context.Context, appName string, original *fly.Machine, refusal error) error {
	client := flapsutil.ClientFromContext(ctx)
	waitCtx, cancel := context.WithTimeoutCause(ctx, time.Minute, fmt.Errorf("timed out waiting for replacement: %w", refusal))
	defer cancel()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		current, err := client.Get(waitCtx, appName, original.ID)
		if waitCtx.Err() != nil {
			return context.Cause(waitCtx)
		}
		if err != nil {
			return err
		}
		if current.Version != "" && current.Version != original.Version {
			switch current.State {
			case fly.MachineStateStarted:
				return startSelected(ctx, appName, current, true)
			case fly.MachineStateStopped:
				// AcquireLease re-fetches the Machine if the lease version
				// differs. Only retry the successor we observed stopped.
				leased, release, err := mach.AcquireLease(ctx, appName, current)
				defer release()
				if err != nil {
					return err
				}
				if leased != current || leased.LeaseNonce == "" {
					return fmt.Errorf("machine %s changed while acquiring its replacement lease", current.ID)
				}

				return startSelected(ctx, appName, current, false)
			}
		}
		select {
		case <-waitCtx.Done():
			return context.Cause(waitCtx)
		case <-ticker.C:
		}
	}
}

// startIfStillIn starts the Machine again only if it is still in state, at the
// same version, under the original lease. Wait does not return the matched state.
func startIfStillIn(ctx context.Context, appName string, machine *fly.Machine, state string) (bool, error) {
	return startWithChecks(ctx, ctx, appName, machine, state)
}

func startWithChecks(ctx, checkCtx context.Context, appName string, machine *fly.Machine, state string) (confirmed bool, retErr error) {
	// The initial request and its safety checks can return identical refusals.
	// Describe the last decision without recording Machine or lease details.
	step := "read_machine"
	defer func() {
		span := trace.SpanFromContext(ctx)
		if span.IsRecording() {
			span.AddEvent("machine.start.recheck", trace.WithAttributes(
				attribute.String("machine.start.step", step),
				attribute.Bool("machine.start.failed", retErr != nil),
				attribute.Bool("machine.start.rate_limited", flydRateLimited(retErr)),
			))
		}
	}()

	client := flapsutil.ClientFromContext(ctx)
	current, err := client.Get(checkCtx, appName, machine.ID)
	if flydRateLimited(err) {
		// The safety read itself was throttled, so the one permitted start
		// retry has not been used yet. Wait once and re-read once, bounded
		// by checkCtx; the version, state and lease checks below still
		// gate any second start, and a persistent throttle or an unrelated
		// refusal is returned without issuing a write.
		select {
		case <-checkCtx.Done():
			return false, checkCtx.Err()
		case <-time.After(time.Second):
		}
		current, err = client.Get(fly.WithoutHTTPRetries(checkCtx), appName, machine.ID)
	}
	if err != nil {
		return false, err
	}
	if current == nil || current.ID != machine.ID || current.HostStatus != fly.HostStatusOk {
		step = "machine_unavailable"
		return false, fmt.Errorf("machine %s could not be confirmed on its host before retrying start", machine.ID)
	}
	if current.Version != machine.Version {
		step = "version_changed"
		return false, fmt.Errorf("machine %s changed version before retrying start", machine.ID)
	}
	switch current.State {
	case fly.MachineStateStarted:
		step = "already_started"
		return true, nil
	case state:
		// The start endpoint takes a lease nonce but no version. The lease
		// acquired before the first request may have expired while waiting.
		step = "read_lease"
		lease, err := client.FindLease(checkCtx, appName, machine.ID)
		if err != nil {
			return false, err
		}
		if lease.Data == nil || machine.LeaseNonce == "" || lease.Data.Nonce != machine.LeaseNonce || lease.Data.Version != machine.Version {
			step = "lease_changed"
			return false, fmt.Errorf("machine %s no longer holds the original lease", machine.ID)
		}
		step = "check_deadline"
		if err := checkCtx.Err(); err != nil {
			return false, err
		}
		startCtx, cancel := context.WithDeadline(ctx, time.Unix(lease.Data.ExpiresAt, 0))
		defer cancel()
		if err := startCtx.Err(); err != nil {
			return false, err
		}

		step = "retry_start"

		return false, Start(flapsutil.WithSingleStart(startCtx, ""), appName, machine)
	default:
		step = "state_changed"
		return false, fmt.Errorf("machine %s is in state %q before retrying start", machine.ID, current.State)
	}
}

func startAlreadyInProgress(err error) bool {
	var apiErr *flaps.FlapsError
	return errors.As(err, &apiErr) && apiErr.ResponseStatusCode == http.StatusConflict &&
		strings.TrimPrefix(apiErr.Error(), "aborted: ") == "machine still attempting to start"
}

func startTimedOutWhileStarting(err error) bool {
	var apiErr *flaps.FlapsError
	if !errors.As(err, &apiErr) || apiErr.ResponseStatusCode != http.StatusRequestTimeout {
		return false
	}

	return apiErr.Error() == "deadline_exceeded: machine still starting" ||
		apiErr.Error() == "deadline_exceeded: failed to wait for machine to be started"
}

func startRefusedWhileStopping(err error) bool {
	var apiErr *flaps.FlapsError
	if !errors.As(err, &apiErr) || apiErr.ResponseStatusCode != http.StatusPreconditionFailed {
		return false
	}
	message := strings.TrimPrefix(apiErr.Error(), "failed_precondition: ")

	return message == "unable to start machine from current state: 'stopping'" ||
		message == "machine still stopping, refusing to start"
}

const (
	refusedWhileCreated = "unable to start machine from current state: 'created'"
	buildNotReady       = "machine build not ready, retry the start request"
)

func startPreconditionMessage(err error) string {
	var apiErr *flaps.FlapsError
	if !errors.As(err, &apiErr) || apiErr.ResponseStatusCode != http.StatusPreconditionFailed {
		return ""
	}
	return strings.TrimPrefix(apiErr.Error(), "failed_precondition: ")
}

func Start(ctx context.Context, appName string, machine *fly.Machine) (err error) {
	res, err := flapsutil.ClientFromContext(ctx).Start(ctx, appName, machine.ID, machine.LeaseNonce)
	if err != nil {
		// A plain clone creates an empty volume. Keep the API's recovery advice for mounted Machines.
		config := machine.GetConfig()
		hasVolume := config != nil && len(config.Mounts) > 0
		if !hasVolume && !command.IsLookupNotFound(err) && !startTimedOutWhileStarting(err) && strings.Contains(err.Error(), " for machine") {
			return fmt.Errorf("could not start machine due to lack of capacity. Try 'flyctl machine clone %s -a %s'", machine.ID, appconfig.NameFromContext(ctx))
		}

		return machineLookupError(ctx, appName, fmt.Errorf("could not start machine %s: %w", machine.ID, err))
	}

	if res.Status == "error" {
		return fmt.Errorf("machine could not be started: %s", res.Message)
	}

	return
}
