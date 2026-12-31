package deploy

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/opencontainers/go-digest"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/machine"
)

// Only an acknowledged skip-launch create can use the extra preparation time.
// Keep the original owner and its background refresh through command execution.
func (md *machineDeployment) waitForLateReleaseMachine(ctx context.Context, lm machine.LeasableMachine, attempt string, sent leaseInstant, deadline time.Time, timeout error) (func(context.Context) error, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	m := lm.Machine()
	created, err := time.Parse(time.RFC3339, m.CreatedAt)
	_, pin, pinned := strings.Cut(cmp.Or(md.imgPin, md.img), "@")
	if err != nil || md.releaseId == "" || attempt == "" || m.ID == "" || m.Version == "" || m.Version != m.InstanceID ||
		m.HostStatus != fly.HostStatusOk || m.State != fly.MachineStateCreated || !hasOnlyLaunchEvents(m.Events, "") ||
		!md.matchesReleaseCommandConfig(m.Config, attempt) || m.Config.Image != md.img ||
		!pinned || pin != m.ImageRef.Digest || digest.Digest(pin).Validate() != nil {
		return nil, timeout
	}

	// A lease refresh can recreate a missing lease. Read the current grant
	// instead. Creation and expiry use the same host clock, in whole seconds.
	// Include placement, sleep and rounding, then reserve a second for dispatch.
	check := func(ctx context.Context) (event string, startBy time.Time) {
		if ctx.Err() != nil || time.Until(deadline) <= 0 {
			return "", time.Time{}
		}
		fresh, err := md.flapsClient.Get(ctx, md.app.Name, m.ID)
		if err != nil || ctx.Err() != nil || !sameReleaseLaunch(m, fresh) {
			return "", time.Time{}
		}
		expiry, err := lm.VerifyLease(ctx)
		now := leaseReceived()
		left := time.Unix(expiry, 0).Sub(created) - time.Second - now.since(sent)
		if err != nil || ctx.Err() != nil || time.Until(deadline) <= 0 || left <= time.Second || left > md.releaseCommandLeaseDuration() {
			return "", time.Time{}
		}
		if fresh.State == fly.MachineStateStopped {
			event = fresh.Events[0].ID
		}

		return event, now.local.Add(left - time.Second)
	}

	wait, cancel := context.WithDeadline(fly.WithoutHTTPRetries(ctx), deadline)
	defer cancel()
	stopped, until := check(wait)
	if !until.IsZero() && stopped == "" {
		err = md.flapsClient.Wait(wait, md.app.Name, m.ID, flaps.WithWaitStates(fly.MachineStateStopped),
			flaps.WithWaitVersion(m.Version), flaps.WithWaitTimeout(time.Until(deadline)))
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if until.IsZero() || err != nil || wait.Err() != nil {
		return nil, timeout
	}

	// A wait can succeed for a replaced version. Recheck at dispatch and on
	// each explicit refusal. The preparation deadline limits new attempts,
	// while an in-flight Start is bounded by the lease and caller cancellation.
	return func(ctx context.Context) error {
		verify, cancel := context.WithDeadline(fly.WithoutHTTPRetries(ctx), deadline)
		defer cancel()
		release := true
		err := startReleaseCommandMachine(ctx, func(ctx context.Context) error {
			event, until := check(verify)
			if event == "" || (stopped != "" && stopped != event) {
				return timeout
			}
			stopped = event
			start, cancel := context.WithDeadline(flapsutil.WithSingleStart(ctx, event), until)
			defer cancel()
			if start.Err() != nil || verify.Err() != nil || time.Until(deadline) <= 0 {
				return timeout
			}
			resp, err := md.flapsClient.Start(start, md.app.Name, m.ID, m.LeaseNonce)
			release = isReleaseCommandBuildNotReady(err) || isReleaseCommandStartMigrationFailed(err)
			if err == nil && (resp == nil || resp.PreviousState != fly.MachineStateStopped) {
				return fmt.Errorf("start did not confirm that release_command machine %s was stopped", m.ID)
			}

			return md.checkReleaseCommandStart(ctx, m, err)
		}, time.Until(deadline), true)
		// A lost Start response may leave a guest running. Leave its lease in place.
		if release {
			md.releaseCommandLease(ctx)
		}

		return err
	}, nil
}

// The only change allowed since create is a single update to stopped.
func sameReleaseLaunch(m, fresh *fly.Machine) bool {
	if fresh == nil || fresh.ID != m.ID || fresh.InstanceID != m.InstanceID || fresh.Version != m.Version ||
		fresh.HostStatus != fly.HostStatusOk || fresh.CreatedAt != m.CreatedAt || fresh.ImageRef.Digest != m.ImageRef.Digest ||
		fresh.Config == nil || !fresh.Config.AutoDestroy || fresh.Config.Image != m.Config.Image ||
		!maps.Equal(fresh.Config.Metadata, m.Config.Metadata) || !slices.Equal(fresh.Config.Init.Cmd, m.Config.Init.Cmd) {
		return false
	}
	events := fresh.Events
	if fresh.State == fly.MachineStateStopped && hasOnlyCreationEvents(events) {
		events = events[1:]
	} else if fresh.State != fly.MachineStateCreated || !hasOnlyLaunchEvents(events, "") {
		return false
	}

	return slices.EqualFunc(m.Events, events, func(a, b *fly.MachineEvent) bool { return a.ID == b.ID })
}
