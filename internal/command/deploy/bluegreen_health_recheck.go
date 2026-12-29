package deploy

import (
	"context"
	"fmt"
	"strings"
	"time"

	fly "github.com/superfly/fly-go"
)

// The API numbers checks within each service and uses the service's internal
// port even when the check probes a different port. A collision makes the
// result ambiguous, so leave those Machines on the normal polling schedule.
func greenCheckNames(cfg *fly.MachineConfig) map[string]bool {
	names := make(map[string]bool)
	for name := range cfg.Checks {
		if name == "" || strings.HasPrefix(name, "bg_deployments") {
			return nil
		}
		names[name] = true
	}
	for _, svc := range cfg.Services {
		port := svc.InternalPort
		if port == 0 {
			port = 8080
		}
		for i, check := range svc.Checks {
			kind := "tcp"
			if check.Type != nil {
				kind = *check.Type
			}
			name := fmt.Sprintf("servicecheck-%02d-%s-%d", i, kind, port)
			if names[name] || (kind != "tcp" && kind != "http") {
				return nil
			}
			names[name] = true
		}
	}

	return names
}

// Only report a complete set of results from this run.
// Errors and inconclusive responses leave the regular poll and its retries alone.
func (bg *blueGreen) recheckGreenHealth(ctx context.Context, entry *machineUpdateEntry, diagnostics *blueGreenHealthDiagnostics) *fly.HealthCheckStatus {
	want := entry.leasableMachine.Machine()
	version := blueStopVersion(want)
	names := greenCheckNames(entry.launchInput.Config)
	if want.ID == "" || version == "" || len(names) == 0 {
		return nil
	}
	select {
	case <-ctx.Done():
		return nil
	case <-time.After(time.Second):
	}
	if ctx.Err() != nil {
		return nil
	}

	readCtx, cancel := context.WithTimeout(fly.WithoutHTTPRetries(ctx), time.Second)
	defer cancel()
	diagnostics.pollStarted()
	got, err := bg.flaps.Get(readCtx, bg.app.Name, want.ID)
	if ctx.Err() != nil {
		return nil
	}
	if err == nil {
		err = readCtx.Err()
	}
	diagnostics.pollFinished(err)
	if err != nil || got == nil {
		return nil
	}
	status := got.AllHealthChecks() // strips compatibility copies of service checks
	if !verifiedGreenChecks(want, got, names) {
		return nil
	}

	return status
}

// Call after AllHealthChecks. A version can restart, so each passing result
// must also be at least as recent as the current start event.
func verifiedGreenChecks(want, got *fly.Machine, names map[string]bool) bool {
	version := blueStopVersion(want)
	if want.ID == "" || got.ID != want.ID || version == "" || blueStopVersion(got) != version ||
		!hostIsOk(got) || !got.Cordoned || got.State != fly.MachineStateStarted ||
		len(got.Events) == 0 || len(names) == 0 || len(got.Checks) != len(names) {
		return false
	}
	start := got.Events[0]
	if start == nil || start.Type != "start" || start.Status != fly.MachineStateStarted || start.Timestamp <= 0 {
		return false
	}
	for _, check := range got.Checks {
		if !names[check.Name] || check.UpdatedAt == nil || check.UpdatedAt.Before(start.Time()) {
			return false
		}
		delete(names, check.Name)
	}

	return true
}
