package machine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/sourcegraph/conc/pool"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/iostreams"
)

const maxConcurrentLeases = 20

type releaseLeaseFunc func()

// AcquireAllLeases works to acquire/attach a lease for each active machine.
func AcquireAllLeases(ctx context.Context, appName string) ([]*fly.Machine, releaseLeaseFunc, error) {
	machines, err := ListActive(ctx, appName)
	if err != nil {
		return nil, func() {}, err
	}

	return AcquireLeases(ctx, appName, machines)
}

type acquiredLease struct {
	machine   *fly.Machine
	expiresAt time.Time
}

func acquireLeases(ctx context.Context, appName string, machines []*fly.Machine) ([]acquiredLease, error) {
	// WithCollectErrored keeps every task's result. Without it the pool drops
	// results after a failed task, and those Machines' leases would never be
	// released. A failed task still returns its Machine when it holds a lease.
	acquirePool := pool.NewWithResults[acquiredLease]().
		WithErrors().
		WithCollectErrored().
		WithMaxGoroutines(maxConcurrentLeases)

	for _, m := range machines {
		acquirePool.Go(func() (acquiredLease, error) {
			// Skip leasing for unreachable machines
			if m.HostStatus != fly.HostStatusOk {
				return acquiredLease{machine: m}, nil
			}

			return acquireLease(ctx, appName, m)
		})
	}

	return acquirePool.Wait()
}

// AcquireLeases works to acquire/attach a lease for each machine specified.
func AcquireLeases(ctx context.Context, appName string, machines []*fly.Machine) ([]*fly.Machine, releaseLeaseFunc, error) {
	results, err := acquireLeases(ctx, appName, machines)
	leaseHoldingMachines := make([]*fly.Machine, 0, len(results))
	for _, r := range results {
		if r.machine != nil {
			leaseHoldingMachines = append(leaseHoldingMachines, r.machine)
		}
	}

	releaseFunc := func() {
		p := pool.New()
		for _, m := range leaseHoldingMachines {
			p.Go(func() { releaseLease(ctx, appName, m) })
		}
		p.Wait()
	}

	return leaseHoldingMachines, releaseFunc, err
}

// AcquireRenewableLeases keeps the grant expiry through config re-reads.
// Release the returned set even on error, using the same owners that renew it.
func AcquireRenewableLeases(ctx context.Context, appName string, machines []*fly.Machine) ([]*fly.Machine, MachineSet, error) {
	results, err := acquireLeases(ctx, appName, machines)
	leased := make([]*fly.Machine, 0, len(results))
	set := &machineSet{}
	for _, r := range results {
		if r.machine == nil {
			continue
		}
		leased = append(leased, r.machine)
		if r.machine.LeaseNonce != "" {
			owner := NewLeasableMachineWithExpiry(flapsutil.ClientFromContext(ctx), iostreams.FromContext(ctx), appName, r.machine, false, r.expiresAt)
			set.machines = append(set.machines, owner)
		}
	}

	return leased, set, err
}

func releaseLease(ctx context.Context, appName string, machine *fly.Machine) {
	if machine == nil || machine.LeaseNonce == "" {
		return
	}

	io := iostreams.FromContext(ctx)
	flapsClient := flapsutil.ClientFromContext(ctx)

	// remove the cancel from ctx so we can still releases leases if the command was aborted
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(context.WithoutCancel(ctx), 5*time.Second, fmt.Errorf("releasing machine lease during cleanup: %w", context.DeadlineExceeded))
		defer cancel()

		fmt.Fprintf(io.Out, "Releasing lease for machine %s...\n", machine.ID)
	}

	if err := flapsClient.ReleaseLease(ctx, appName, machine.ID, machine.LeaseNonce); err != nil {
		if !strings.Contains(err.Error(), "lease not found") {
			fmt.Fprintf(io.Out, "failed to release lease for machine %s: %s\n", machine.ID, err.Error())
		}
	}
}

// AcquireLease works to acquire/attach a lease for the specified machine.
// WARNING: Make sure you defer the lease release process.
func AcquireLease(ctx context.Context, appName string, machine *fly.Machine) (*fly.Machine, releaseLeaseFunc, error) {
	grant, err := acquireLease(ctx, appName, machine)

	return grant.machine, func() { releaseLease(ctx, appName, grant.machine) }, err
}

func acquireLease(ctx context.Context, appName string, machine *fly.Machine) (acquiredLease, error) {
	// if we haven't gotten the lease after 2s, we print a message so users
	// aren't left wondering.
	abortStatusUpdate := make(chan struct{})
	defer close(abortStatusUpdate)
	go func() {
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()

		select {
		case <-timer.C:
			io := iostreams.FromContext(ctx)
			fmt.Fprintf(io.Out, "Waiting on lease for machine %s...\n", machine.ID)
		case <-abortStatusUpdate:
		}
	}()

	flapsClient := flapsutil.ClientFromContext(ctx)

	lease, err := flapsClient.AcquireLease(ctx, appName, machine.ID, new(120))
	if err != nil {
		return acquiredLease{}, fmt.Errorf("failed to obtain lease: %w", err)
	}
	if lease == nil || lease.Data == nil || lease.Data.Nonce == "" {
		return acquiredLease{}, fmt.Errorf("failed to obtain lease on machine %s: %s", machine.ID, describeMissingLease(lease))
	}

	// Set lease nonce before we re-fetch the Machines latest configuration.
	// This will ensure the lease can still be released in the event the upcoming GET fails.
	machine.LeaseNonce = lease.Data.Nonce
	grant := acquiredLease{machine: machine, expiresAt: time.Unix(lease.Data.ExpiresAt, 0)}

	// Return earlier if the lease's machine version matches the machine's version we have
	if machine.Version == lease.Data.Version {
		return grant, nil
	}

	// Re-query machine post-lease acquisition to ensure we are working against the latest configuration.
	updatedMachine, err := flapsClient.Get(ctx, appName, machine.ID)
	if err != nil {
		return grant, err
	}

	updatedMachine.LeaseNonce = lease.Data.Nonce
	grant.machine = updatedMachine

	return grant, nil
}

// describeMissingLease says why a lease response holds no usable lease,
// including the status, code and message the API sent with it.
func describeMissingLease(lease *fly.MachineLease) string {
	if lease == nil {
		return "the response was empty"
	}
	msg := "the response had no lease"
	if lease.Status != "" {
		msg += " (status " + lease.Status
		if lease.Code != "" {
			msg += ", code " + lease.Code
		}
		msg += ")"
	}
	if lease.Message != "" {
		msg += ": " + lease.Message
	}

	return msg
}
