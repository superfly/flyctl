package machine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/watch"
	"github.com/superfly/flyctl/iostreams"
)

var cpusPerKind = map[string][]int{
	"shared":      {1, 2, 4, 6, 8},
	"performance": {1, 2, 4, 6, 8, 10, 12, 14, 16, 32, 64, 128},
}

// SubmittedUpdateError retains the accepted version when a subsequent wait fails.
type SubmittedUpdateError struct {
	Version          string
	VersionConfirmed bool
	err              error
}

func (e *SubmittedUpdateError) Error() string { return e.err.Error() }
func (e *SubmittedUpdateError) Unwrap() error { return e.err }

func Update(ctx context.Context, appName string, m *fly.Machine, input *fly.LaunchMachineInput) error {
	return update(ctx, appName, m, input, updateOptions{})
}

// UpdateSingle is for the standalone machine update command. A batch must
// not resume after a throttled read with other Machines' leases expiring.
func UpdateSingle(ctx context.Context, appName string, m *fly.Machine, input *fly.LaunchMachineInput) error {
	return update(ctx, appName, m, input, updateOptions{retryThrottle: true})
}

// UpdateWithLeaseDeadline bounds the write by the verified lease. Once
// accepted, the pinned version and its health checks use the normal timeouts.
func UpdateWithLeaseDeadline(ctx context.Context, appName string, m *fly.Machine, input *fly.LaunchMachineInput, deadline time.Time) error {
	if !time.Now().Before(deadline) {
		return errors.New("lease expired or about to expire")
	}

	return update(ctx, appName, m, input, updateOptions{submitBy: deadline})
}

type updateOptions struct {
	retryThrottle bool
	submitBy      time.Time
}

func update(ctx context.Context, appName string, m *fly.Machine, input *fly.LaunchMachineInput, opts updateOptions) error {
	var (
		flapsClient    = flapsutil.ClientFromContext(ctx)
		io             = iostreams.FromContext(ctx)
		colorize       = io.ColorScheme()
		updatedMachine *fly.Machine
		err            error
	)

	if input != nil && input.Config != nil && input.Config.Guest != nil {
		var invalidConfigErr InvalidConfigErr
		invalidConfigErr.guest = input.Config.Guest
		// Check that there's a valid number of CPUs
		validNumCpus, ok := cpusPerKind[input.Config.Guest.CPUKind]
		if !ok {
			invalidConfigErr.Reason = invalidCpuKind

			return invalidConfigErr
		} else if !slices.Contains(validNumCpus, input.Config.Guest.CPUs) {
			invalidConfigErr.Reason = invalidNumCPUs

			return invalidConfigErr
		}

		if input.Config.Guest.CPUKind == "shared" && input.Config.Guest.MemoryMB%256 != 0 {
			invalidConfigErr.Reason = invalidMemorySize

			return invalidConfigErr
		} else if input.Config.Guest.CPUKind == "performance" && input.Config.Guest.MemoryMB%1024 != 0 {
			invalidConfigErr.Reason = invalidMemorySize

			return invalidConfigErr
		}

		// Check memory sizes
		var min_memory_size int

		switch input.Config.Guest.CPUKind {
		case "shared":
			min_memory_size = fly.MIN_MEMORY_MB_PER_SHARED_CPU * input.Config.Guest.CPUs
		case "performance":
			min_memory_size = fly.MIN_MEMORY_MB_PER_CPU * input.Config.Guest.CPUs
		}

		if min_memory_size > input.Config.Guest.MemoryMB {
			invalidConfigErr.Reason = memoryTooLow

			return invalidConfigErr
		}

		var maxMemory int

		switch input.Config.Guest.CPUKind {
		case "shared":
			maxMemory = input.Config.Guest.CPUs * fly.MAX_MEMORY_MB_PER_SHARED_CPU
		case "performance":
			maxMemory = input.Config.Guest.CPUs * fly.MAX_MEMORY_MB_PER_CPU
		}

		if input.Config.Guest.MemoryMB > maxMemory {
			invalidConfigErr.Reason = memoryTooHigh

			return invalidConfigErr
		}

	}

	fmt.Fprintf(io.Out, "Updating machine %s\n", colorize.Bold(m.ID))

	input.ID = m.ID
	updatedMachine, err = tracing.WorkflowStep(ctx, "update_machine", func(ctx context.Context) (*fly.Machine, error) {
		if !opts.submitBy.IsZero() {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(fly.WithoutHTTPRetries(ctx), opts.submitBy)
			defer cancel()
		}

		return flapsClient.Update(ctx, appName, *input, m.LeaseNonce)
	})
	if err != nil {
		return fmt.Errorf("could not update machine %s: %w", m.ID, err)
	}

	waitTimeout := time.Second * 300
	if input.Timeout != 0 {
		waitTimeout = time.Duration(input.Timeout) * time.Second
	}

	settledMachine, err := tracing.WorkflowStep(ctx, "wait_for_update", func(ctx context.Context) (*fly.Machine, error) {
		return waitForUpdate(ctx, appName, m, updatedMachine, waitTimeout, opts.retryThrottle)
	})
	if err != nil {
		return &SubmittedUpdateError{Version: updateVersion(updatedMachine), err: err}
	}

	if settledMachine.State == "started" && !input.SkipHealthChecks {
		if err := tracing.WorkflowPhase(ctx, "wait_for_health_checks", func(ctx context.Context) error {
			return watch.MachineVersionChecks(ctx, appName, settledMachine, updateVersion(updatedMachine))
		}); err != nil {
			return &SubmittedUpdateError{
				Version:          updateVersion(updatedMachine),
				VersionConfirmed: true,
				err:              fmt.Errorf("failed to wait for health checks to pass: %w", err),
			}
		}
	}

	fmt.Fprintf(io.Out, "Machine %s updated successfully!\n", colorize.Bold(m.ID))

	return nil
}

// Older Flaps responses expose the version only as instance_id.
func updateVersion(m *fly.Machine) string {
	if m.Version != "" {
		return m.Version
	}
	return m.InstanceID
}

// waitForUpdate waits for the accepted update's version to settle and verifies
// that it is still the current version.
func waitForUpdate(ctx context.Context, appName string, previous, target *fly.Machine, timeout time.Duration, retryThrottle bool) (*fly.Machine, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	version := updateVersion(target)
	if version == "" {
		return nil, fmt.Errorf("cannot confirm update of machine %s: update response omitted version", target.ID)
	}
	client := flapsutil.ClientFromContext(ctx)
	var recheckErr error
	for {
		_, waitErr := waitForStartOrStop(ctx, appName, target, "settled", timeout, "", version)
		current, retry, err := verifyUpdateApplied(ctx, client, appName, previous, target, waitErr, recheckErr, firstUpdateReadTimeout)
		// A settled version can still be throttled on the confirmation GET.
		// Share the single recheck with lookup misses, without repeating the wait.
		var apiErr *flaps.FlapsError
		if retryThrottle && waitErr == nil && recheckErr == nil && errors.As(err, &apiErr) && apiErr.ResponseStatusCode == http.StatusTooManyRequests {
			select {
			case <-ctx.Done():
				// Verification reports the expired deadline before issuing a GET.
			case <-time.After(2 * time.Second):
			}
			recheckErr = err
			current, retry, err = verifyUpdateApplied(ctx, client, appName, previous, target, nil, recheckErr, firstUpdateReadTimeout)
		}
		if err != nil {
			// Recheck the same pinned version once under the original deadline.
			if retry && recheckErr == nil && ctx.Err() == nil {
				recheckErr = err
				continue
			}
			return nil, fmt.Errorf("error while waiting for machine to update: %w", err)
		}
		switch current.State {
		case "started", "stopped", "suspended", "destroying", "destroyed", "archived":
			return current, nil
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, WaitTimeoutErr{machineID: target.ID, timeout: timeout, desiredState: "settled"}
			}
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

const firstUpdateReadTimeout = 30 * time.Second

func liveUpdateMachine(current, target *fly.Machine) bool {
	return current.ID == target.ID && current.HostStatus == fly.HostStatusOk && current.IsActive() && current.State != fly.MachineStateArchived
}

func isMachineLookupMiss(err error) bool {
	var apiErr *flaps.FlapsError
	return errors.As(err, &apiErr) && apiErr.ResponseStatusCode == http.StatusNotFound && apiErr.Error() == "machine not found"
}

// FailedCandidateError means the accepted version failed and the previous
// version is still current. A previous-version read alone can race promotion.
type FailedCandidateError struct{ error }

// VerifyUpdateApplied checks the current version after a successful wait or
// when the pinned version disappeared or entered a terminal state. The caller
// supplies the same deadline used for the state wait.
func VerifyUpdateApplied(ctx context.Context, client flapsutil.FlapsClient, appName string, previous, target *fly.Machine, waitErr error) (*fly.Machine, error) {
	current, _, err := verifyUpdateApplied(ctx, client, appName, previous, target, waitErr, nil, firstUpdateReadTimeout)
	return current, err
}

// The boolean marks a Machine lookup miss on the settled wait or confirmation
// read. A failed-version probe is terminal even if it returns the same 404.
func verifyUpdateApplied(ctx context.Context, client flapsutil.FlapsClient, appName string, previous, target *fly.Machine, waitErr, recheckErr error, firstReadTimeout time.Duration) (*fly.Machine, bool, error) {
	version := updateVersion(target)
	if waitErr != nil && !isTerminalVersionWaitError(waitErr) {
		return nil, false, waitErr
	}

	for {
		if err := ctx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) && waitErr == nil {
				return nil, false, fmt.Errorf("could not confirm promotion of machine %s to version %s: %w", target.ID, version, err)
			}
			if waitErr != nil {
				return nil, false, waitErr
			}

			return nil, false, err
		}
		readCtx, cancelRead := context.WithTimeout(ctx, firstReadTimeout)
		current, err := client.Get(readCtx, appName, target.ID)
		readTimedOut := errors.Is(readCtx.Err(), context.DeadlineExceeded)
		cancelRead()
		if err != nil && readTimedOut && ctx.Err() == nil {
			current, err = client.Get(ctx, appName, target.ID)
		}
		if err != nil {
			if flapsutil.IsAuthorizationError(err) {
				return nil, false, err
			}
			if waitErr != nil {
				return nil, false, waitErr
			}
			if ctx.Err() != nil {
				continue
			}

			return nil, isMachineLookupMiss(err), fmt.Errorf("failed to get machine %s after update: %w", target.ID, err)
		}
		// A throttled GET follows a successful wait. Only a lookup miss
		// requires the Machine to still be active on a reachable host.
		if recheckErr != nil && current.ID != target.ID {
			return nil, false, recheckErr
		}
		if isMachineLookupMiss(recheckErr) && !liveUpdateMachine(current, target) {
			return nil, false, recheckErr
		}
		// A missed wait is recoverable only if its diagnostic read still
		// shows this Machine on the accepted or previous version.
		retry := isMachineLookupMiss(waitErr) && liveUpdateMachine(current, target)
		currentVersion := updateVersion(current)
		switch currentVersion {
		case version:
			if current.State == "failed" {
				return nil, false, fmt.Errorf("machine %s update failed: machine entered %q state", target.ID, current.State)
			}
			if waitErr != nil {
				return nil, retry, waitErr
			}

			return current, false, nil
		case updateVersion(previous):
			// A candidate can reach stopped before flyd promotes it. Probe the
			// candidate's failed state because a settled wait also accepts failed.
			if waitErr != nil {
				if !strings.Contains(waitErr.Error(), "machine reached terminal state failed") {
					return nil, retry, waitErr
				}
			} else {
				probeErr := client.Wait(ctx, appName, target.ID,
					flaps.WithWaitVersion(version), flaps.WithWaitStates("failed"), flaps.WithWaitTimeout(time.Second))
				if isTerminalVersionWaitError(probeErr) || flapsutil.IsAuthorizationError(probeErr) {
					return nil, false, probeErr
				}
				if probeErr != nil {
					select {
					case <-ctx.Done():
					case <-time.After(200 * time.Millisecond):
					}
					continue
				}
			}

			err := fmt.Errorf("machine %s update failed: machine remains on previous version %s (state: %s)", target.ID, currentVersion, current.State)
			// A failed launch can precede the revert or a newer update may
			// already own the replacing state.
			settled := current.State == fly.MachineStateStarted || current.State == fly.MachineStateStopped || current.State == fly.MachineStateSuspended
			if settled && current.HostStatus == fly.HostStatusOk && current.ID == target.ID && previous.ID == target.ID &&
				previous.Version != "" && current.Version == previous.Version && current.InstanceID == current.Version &&
				(previous.InstanceID == "" || previous.InstanceID == current.Version) {
				return nil, false, &FailedCandidateError{err}
			}

			return nil, false, err
		default:
			return nil, false, fmt.Errorf("machine %s update was superseded: expected version %s, found %s (state: %s)", target.ID, version, currentVersion, current.State)
		}
	}
}

type invalidConfigReason string

const (
	invalidCpuKind    invalidConfigReason = "invalid CPU kind"
	invalidNumCPUs    invalidConfigReason = "invalid number of CPUs"
	invalidMemorySize invalidConfigReason = "invalid memory size"
	memoryTooLow      invalidConfigReason = "memory size for config is too low"
	memoryTooHigh     invalidConfigReason = "memory size for config is too high"
)

type InvalidConfigErr struct {
	Reason invalidConfigReason
	guest  *fly.MachineGuest
}

// WorkflowErrorCode preserves the validation cause without exporting the guest configuration.
func (e InvalidConfigErr) WorkflowErrorCode() tracing.WorkflowErrorCode {
	return tracing.WorkflowErrorMachineConfigurationInvalid
}

func (e InvalidConfigErr) Description() string {
	switch e.Reason {
	case invalidCpuKind:
		return fmt.Sprintf("The CPU kind given: %s, is not valid", e.guest.CPUKind)
	case invalidNumCPUs:
		return fmt.Sprintf("For the CPU kind %s, %d CPUs is not valid", e.guest.CPUKind, e.guest.CPUs)
	case invalidMemorySize:
		return fmt.Sprintf("%dMiB of memory is not valid", e.guest.MemoryMB)
	case memoryTooLow:
		return fmt.Sprintf("For %s VMs with %d CPUs, %dMiB of memory is too low", e.guest.CPUKind, e.guest.CPUs, e.guest.MemoryMB)
	case memoryTooHigh:
		return fmt.Sprintf("For %s VMs with %d CPUs, %dMiB of memory is too high", e.guest.CPUKind, e.guest.CPUs, e.guest.MemoryMB)
	}

	return string(e.Reason)
}

func (e InvalidConfigErr) Suggestion() string {
	switch e.Reason {
	case invalidCpuKind:
		return fmt.Sprintf("Valid values are %v", slices.Sorted(maps.Keys(cpusPerKind)))
	case invalidNumCPUs:
		validNumCpus := cpusPerKind[e.guest.CPUKind]

		return fmt.Sprintf("Valid numbers are %v", validNumCpus)
	case invalidMemorySize:
		incrementSize := 1024
		switch e.guest.CPUKind {
		case "shared":
			incrementSize = 256
		case "performance":
			incrementSize = 1024
		}

		suggestedSize := e.guest.MemoryMB - (e.guest.MemoryMB % incrementSize)
		if suggestedSize == 0 {
			suggestedSize = incrementSize
		}

		return fmt.Sprintf("Memory size must be in a %d MiB increment (%dMiB would work)", incrementSize, suggestedSize)
	case memoryTooLow:
		var min_memory_size int

		switch e.guest.CPUKind {
		case "shared":
			min_memory_size = fly.MIN_MEMORY_MB_PER_SHARED_CPU * e.guest.CPUs
		case "performance":
			min_memory_size = fly.MIN_MEMORY_MB_PER_CPU * e.guest.CPUs
		}

		return fmt.Sprintf("Try setting memory to a value >= %dMiB for the config changes requested", min_memory_size)

	case memoryTooHigh:
		var max_memory_size int
		switch e.guest.CPUKind {
		case "shared":
			max_memory_size = fly.MAX_MEMORY_MB_PER_SHARED_CPU * e.guest.CPUs
		case "performance":
			max_memory_size = fly.MAX_MEMORY_MB_PER_CPU * e.guest.CPUs
		}

		return fmt.Sprintf("Try setting memory to a value <= %dMiB for the config changes requested", max_memory_size)
	}

	return ""
}

func (e InvalidConfigErr) DocURL() string {
	return "https://docs.fly.io/machines/guides-examples/machine-sizing"
}

func (e InvalidConfigErr) Error() string {
	return string(e.Reason)
}
