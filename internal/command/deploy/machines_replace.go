package deploy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Khan/genqlient/graphql"
	"github.com/avast/retry-go/v4"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/machine"
)

const replacementKey = "fly_flyctl_replacement_for"

type stagedReplacement struct {
	input     fly.LaunchMachineInput
	machine   *fly.Machine
	destroyed bool
	launchErr error
	ready     bool
	started   bool
}

func (md *machineDeployment) replacementContext(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := md.waitTimeout
	if timeout <= 0 {
		// Detached retries still need a deadline when --wait-timeout is zero.
		timeout = 5 * time.Minute
	}

	return context.WithTimeout(ctx, timeout)
}

func retryReplacementCutover(ctx context.Context, retryIf func(error) bool, operation func() error) error {
	return retry.Do(
		operation,
		retry.Context(ctx),
		retry.Attempts(0), // Retry until the cutover deadline.
		retry.Delay(500*time.Millisecond),
		retry.MaxDelay(5*time.Second),
		retry.DelayType(retry.BackOffDelay),
		retry.RetryIf(retryIf),
		retry.LastErrorOnly(true),
	)
}

func replacementStartRetryable(err error) bool {
	if flapsutil.IsTransientFlapsError(err) {
		return true
	}
	var apiErr *flaps.FlapsError

	return errors.As(err, &apiErr) && apiErr.ResponseStatusCode == http.StatusConflict &&
		strings.Contains(apiErr.Error(), "machine still attempting to start")
}

func (md *machineDeployment) replaceMachineCreateFirst(ctx context.Context, originalID string, original machine.LeasableMachine, input fly.LaunchMachineInput) (*fly.Machine, error) {
	entry, _ := md.stagedReplacements.LoadOrStore(originalID, &stagedReplacement{input: input})
	stage := entry.(*stagedReplacement)
	input = stage.input // Keep the original launch intent and secrets version through recovery.
	if stage.machine == nil {
		if stage.launchErr != nil {
			return nil, stage.launchErr
		}
		// Check Web support before allocating a Machine or touching the original.
		checkCtx, cancel := md.replacementContext(ctx)
		err := md.checkWinner(checkCtx, originalID, "")
		cancel()
		if err != nil {
			return nil, err
		}
		cfg := *input.Config
		cfg.Metadata = replacementMetadata(cfg.Metadata, originalID, !input.SkipLaunch)
		// Cordoning blocks proxy autostart. Schedules and standby failover
		// have their own start paths, so enable them only after cutover.
		cfg.Schedule = ""
		cfg.Standbys = nil
		stoppedInput := input
		stoppedInput.ID = ""
		stoppedInput.Config = &cfg
		stoppedInput.SkipLaunch = true
		stoppedInput.SkipServiceRegistration = true
		stoppedInput.LeaseTTL = max(1, int(md.leaseTimeout.Seconds()))
		created, err := md.launchPlannedMachine(ctx, stoppedInput)
		if err != nil {
			if !launchOutcomeUnknown(err) {
				md.stagedReplacements.Delete(originalID)
			} else {
				stage.launchErr = err
			}

			return nil, err
		}
		snapshot := *created
		stage.machine = &snapshot
	}

	replacement := *stage.machine
	if replacement.LeaseNonce == "" {
		var lease *fly.MachineLease
		var err error
		if stage.launchErr != nil {
			// The launch may still hold the lease whose nonce was in the
			// lost response. Wait for expiry without using a listed nonce.
			leaseCtx, cancel := context.WithTimeout(ctx, md.leaseTimeout+time.Second)
			lease, err = md.acquireLeaseAfterLostLaunch(leaseCtx, replacement.ID, max(1, int(md.leaseTimeout.Seconds())))
			cancel()
		} else {
			lease, err = md.acquireMachineLease(ctx, replacement.ID)
		}
		if err != nil {
			return nil, err
		}
		replacement.LeaseNonce = lease.Data.Nonce
		stage.launchErr = nil
	}
	stage.machine.LeaseNonce = ""
	lm := machine.NewLeasableMachine(md.flapsClient, md.io, md.app.Name, &replacement, false)
	defer releaseLease(context.WithoutCancel(ctx), lm)
	if md.leaseDelayBetween > 0 {
		lm.StartBackgroundLeaseRefresh(context.WithoutCancel(ctx), md.leaseTimeout, md.leaseDelayBetween)
	}

	if !stage.ready {
		if err := lm.WaitForState(ctx, fly.MachineStateStopped, md.waitTimeout, machine.WithJustCreated(), machine.WithVersion(replacement.Version)); err != nil {
			if stage.destroyed {
				return nil, fmt.Errorf("waiting for replacement %s after cutover: %w", replacement.ID, err)
			}
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			cleanupErr := lm.Destroy(cleanupCtx, true)
			cancel()
			if cleanupErr == nil {
				md.stagedReplacements.Delete(originalID)
			} else {
				return nil, fmt.Errorf("waiting for staged Machine %s to be ready: %w; cleanup failed: %v", replacement.ID, err, cleanupErr)
			}

			return nil, fmt.Errorf("waiting for staged Machine %s to be ready: %w", replacement.ID, err)
		}
		stage.ready = true
	}

	// Once the replacement is ready, finish the cutover even if a sibling
	// update fails or the deploy is interrupted. Returning after DELETE may
	// leave the app with neither Machine serving.
	cutoverCtx, cancel := md.replacementContext(context.WithoutCancel(ctx))
	defer cancel()

	if !stage.destroyed {
		// Flaps can acknowledge deletion by recording a tombstone when the
		// host is unreachable. A timeout reaching the old host alone is
		// insufficient to activate the replacement.
		err := retryReplacementCutover(cutoverCtx, flapsutil.IsTransientFlapsError, func() error {
			var err error
			if original != nil {
				err = original.Destroy(cutoverCtx, true)
			} else {
				err = md.destroyMachine(cutoverCtx, originalID, "")
			}
			var apiErr *flaps.FlapsError
			if errors.As(err, &apiErr) && apiErr.ResponseStatusCode == http.StatusNotFound {
				return nil
			}

			return err
		})
		if err != nil {
			return nil, fmt.Errorf("destroying original Machine %s before activating replacement %s: %w", originalID, replacement.ID, err)
		}
		stage.destroyed = true
	}

	if err := md.checkWinner(cutoverCtx, originalID, replacement.ID); err != nil {
		return nil, err
	}
	if input.Config.Schedule != replacement.Config.Schedule || len(input.Config.Standbys) != len(replacement.Config.Standbys) {
		restore := input
		cfg := *restore.Config
		cfg.Metadata = replacementMetadata(cfg.Metadata, originalID, !input.SkipLaunch)
		restore.Config = &cfg
		restore.ID = replacement.ID
		restore.SkipLaunch = true
		var updated *fly.Machine
		err := retryReplacementCutover(cutoverCtx, flapsutil.IsTransientFlapsError, func() error {
			var err error
			updated, err = md.flapsClient.Update(cutoverCtx, md.app.Name, restore, replacement.LeaseNonce)

			return err
		})
		if err != nil {
			return nil, fmt.Errorf("restoring automatic start settings on replacement %s: %w", replacement.ID, err)
		}
		snapshot := *updated
		snapshot.LeaseNonce = ""
		stage.machine = &snapshot
		stage.ready = false
		updatedMachine := machine.NewLeasableMachine(md.flapsClient, md.io, md.app.Name, &snapshot, false)
		if err := updatedMachine.WaitForState(cutoverCtx, fly.MachineStateStopped, md.waitTimeout, machine.WithVersion(snapshot.Version)); err != nil {
			return nil, fmt.Errorf("waiting for restored settings on replacement %s: %w", replacement.ID, err)
		}
		stage.ready = true
	}

	accepted, err := md.activateReplacement(cutoverCtx, stage, replacement)
	if err == nil {
		md.stagedReplacements.Delete(originalID)
	}

	return accepted, err
}

func (md *machineDeployment) activateReplacement(cutoverCtx context.Context, stage *stagedReplacement, replacement fly.Machine) (*fly.Machine, error) {
	if !stage.input.SkipLaunch && !stage.started {
		err := retryReplacementCutover(cutoverCtx, replacementStartRetryable, func() error {
			_, err := md.flapsClient.Start(cutoverCtx, md.app.Name, replacement.ID, replacement.LeaseNonce)

			return err
		})
		if err != nil {
			return nil, fmt.Errorf("starting replacement Machine %s: %w", replacement.ID, err)
		}
		stage.started = true
	}
	if err := retryReplacementCutover(cutoverCtx, flapsutil.IsTransientFlapsError, func() error {
		return md.flapsClient.Uncordon(cutoverCtx, md.app.Name, replacement.ID, replacement.LeaseNonce)
	}); err != nil {
		return nil, fmt.Errorf("uncordoning replacement Machine %s: %w", replacement.ID, err)
	}
	accepted := *stage.machine
	if stage.started {
		accepted.State = fly.MachineStateStarted
	}
	if err := md.flapsClient.DeleteMetadata(cutoverCtx, md.app.Name, replacement.ID, replacementKey); err != nil {
		fmt.Fprintf(md.io.ErrOut, "Warning: could not clear replacement metadata on %s: %v\n", replacement.ID, err)
	} else {
		cfg := *accepted.Config
		cfg.Metadata = maps.Clone(cfg.Metadata)
		delete(cfg.Metadata, replacementKey)
		accepted.Config = &cfg
	}
	accepted.LeaseNonce = ""
	accepted.Cordoned = false

	return &accepted, nil
}

func replacementMetadata(metadata map[string]string, originalID string, shouldStart bool) map[string]string {
	result := maps.Clone(metadata)
	if result == nil {
		result = map[string]string{}
	}
	result[replacementKey] = fmt.Sprintf("%s:%t", originalID, shouldStart)

	return result
}

// A list can omit a live original. Check both IDs under the replacement's
// lease before replaying activation or discarding an unused stage.
func (md *machineDeployment) recoverStagedReplacements(ctx context.Context, machines []*fly.Machine) ([]*fly.Machine, error) {
	seen := map[string]string{}
	for _, m := range machines {
		if id, _, ok := strings.Cut(m.GetMetadataByKey(replacementKey), ":"); ok {
			if other := seen[id]; other != "" && (len(md.onlyMachines) > 0 || len(md.excludeMachines) > 0) {
				return nil, fmt.Errorf("multiple replacements for Machine %s: %s and %s", id, other, m.ID)
			}
			seen[id] = m.ID
		}
	}
	for i, m := range machines {
		marker := m.GetMetadataByKey(replacementKey)
		if marker == "" || !m.Cordoned || md.machineFilteredFromDeployment(m, map[string]struct{}{}) {
			continue
		}
		id, start, ok := strings.Cut(marker, ":")
		if !ok || id == "" || id == m.ID || (start != "true" && start != "false") {
			return nil, fmt.Errorf("invalid replacement metadata on Machine %s", m.ID)
		}
		listed := slices.ContainsFunc(machines, func(other *fly.Machine) bool {
			return other != nil && other.ID == id && !md.machineFilteredFromDeployment(other, map[string]struct{}{})
		})
		recovered, err := md.recoverReplacement(ctx, m, id, listed, start == "true", machines)
		if err != nil {
			return nil, fmt.Errorf("recovering replacement %s for %s: %w", m.ID, id, err)
		}
		machines[i] = recovered
	}

	return slices.DeleteFunc(machines, func(m *fly.Machine) bool { return m == nil }), nil
}

func (md *machineDeployment) recoverReplacement(ctx context.Context, listed *fly.Machine, id string, originalListed, start bool, inventory []*fly.Machine) (*fly.Machine, error) {
	lease, err := md.acquireMachineLease(ctx, listed.ID)
	if err != nil {
		return nil, err
	}
	owned := *listed
	owned.LeaseNonce = lease.Data.Nonce
	lm := machine.NewLeasableMachine(md.flapsClient, md.io, md.app.Name, &owned, false)
	defer releaseLease(ctx, lm)
	if md.leaseDelayBetween > 0 {
		lm.StartBackgroundLeaseRefresh(ctx, md.leaseTimeout, md.leaseDelayBetween)
	}

	current, err := md.flapsClient.Get(ctx, md.app.Name, listed.ID)
	if err != nil {
		return nil, err
	}
	if current == nil || current.ID != listed.ID || current.Config == nil || !current.Cordoned ||
		current.GetMetadataByKey(replacementKey) != listed.GetMetadataByKey(replacementKey) || len(current.Config.Mounts) != 0 {
		return nil, fmt.Errorf("staged Machine changed, retry deploy")
	}
	original, err := md.flapsClient.Get(ctx, md.app.Name, id)
	switch {
	case errors.Is(err, flaps.ErrFlapsNotFound):
		// The original is gone.
	case err != nil:
		return nil, err
	case original == nil || original.ID != id:
		return nil, fmt.Errorf("could not verify original Machine")
	case original.State != fly.MachineStateDestroyed:
		if !originalListed || original.State == "" || !original.IsActive() || current.State != fly.MachineStateStopped {
			return nil, fmt.Errorf("original Machine still present, retry deploy")
		}

		return nil, lm.Destroy(ctx, true)
	}
	starting := start && current.State == "starting"
	if originalListed || (!starting && current.State != fly.MachineStateStopped && current.State != fly.MachineStateStarted) {
		return nil, fmt.Errorf("Machine state changed, retry deploy")
	}
	stage := &stagedReplacement{
		machine: current, started: current.State == fly.MachineStateStarted,
		input: fly.LaunchMachineInput{SkipLaunch: !start},
	}
	replacement := *current
	replacement.LeaseNonce = owned.LeaseNonce

	activationCtx, cancel := md.replacementContext(ctx)
	defer cancel()

	if err := md.checkWinner(activationCtx, id, replacement.ID); err != nil {
		var conflict *replacementConflict
		if current.State == fly.MachineStateStopped && errors.As(err, &conflict) && slices.ContainsFunc(inventory, func(m *fly.Machine) bool { return m != nil && m.ID == conflict.winner && m.IsActive() }) {
			return nil, lm.Destroy(ctx, true)
		}
		return nil, err
	}

	// Replaying Start while flyd is bringing up the VM can be rejected as already active.
	if starting {
		if err := lm.WaitForState(activationCtx, fly.MachineStateStarted, md.waitTimeout, machine.WithVersion(current.Version)); err != nil {
			return nil, fmt.Errorf("waiting for replacement Machine %s to start: %w", current.ID, err)
		}
		stage.started = true
	}

	return md.activateReplacement(activationCtx, stage, replacement)
}

type replacementConflict struct{ original, winner string }

func (e *replacementConflict) Error() string {
	return fmt.Sprintf("Machine %s already replaced by %s", e.original, e.winner)
}

// An empty candidate only reads the decision. Claim after DELETE succeeds
// so a refused DELETE cannot reserve a replacement indefinitely.
func (md *machineDeployment) checkWinner(ctx context.Context, original, candidate string) error {
	vars := map[string]any{"appId": md.app.Name, "originalId": original}
	if candidate != "" {
		vars["successorId"] = candidate
	}
	var data struct {
		Claim *struct {
			Winner string `json:"winner"`
		} `json:"claimMachineReplacement"`
	}
	req := &graphql.Request{OpName: "ClaimMachineReplacement", Query: `mutation ClaimMachineReplacement($input: ClaimMachineReplacementInput!) {
		claimMachineReplacement(input: $input) { winner }
	}`, Variables: map[string]any{"input": vars}}
	// Retrying the same pair is safe even when Web committed but the reply was lost.
	err := retryReplacementCutover(ctx, func(err error) bool {
		var response *graphql.HTTPError
		if errors.As(err, &response) {
			return response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500
		}

		return flapsutil.HasTransientNetworkSubstring(err)
	}, func() error {
		data.Claim = nil

		return md.apiClient.GenqClient().MakeRequest(ctx, req, &graphql.Response{Data: &data})
	})
	if err != nil {
		return fmt.Errorf("checking replacement for %s: %w", original, err)
	}
	if data.Claim == nil || (candidate != "" && data.Claim.Winner == "") {
		return fmt.Errorf("no replacement decision for %s", original)
	}
	if winner := data.Claim.Winner; winner != "" && winner != candidate {
		return &replacementConflict{original, winner}
	}

	return nil
}
