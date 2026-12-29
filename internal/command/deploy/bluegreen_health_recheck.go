package deploy

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	fly "github.com/superfly/fly-go"
)

// Each worker tracks its own Machine across regular polls and the early recheck.
type greenHealthChecks struct {
	names     map[string]bool
	exact     bool
	startedAt int64
}

// The API numbers checks within each service and uses the service's internal
// port even when the check probes a different port. With collisions or legacy
// names, require each distinct known check but leave polling on its usual schedule.
func configuredGreenChecks(cfg *fly.MachineConfig) greenHealthChecks {
	exact := true
	names := make(map[string]bool)
	for name := range cfg.Checks {
		if name == "" || strings.HasPrefix(name, "bg_deployments") {
			exact = false
			continue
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
				exact = false
				continue
			}
			names[name] = true
		}
	}

	return greenHealthChecks{names: names, exact: exact}
}

// Only report a complete set of results from this run.
// Errors and inconclusive responses leave the regular poll and its retries alone.
func (bg *blueGreen) recheckGreenHealth(ctx context.Context, want *fly.Machine, checks *greenHealthChecks, diagnostics *blueGreenHealthDiagnostics) *fly.HealthCheckStatus {
	if want.ID == "" || blueStopVersion(want) == "" || !checks.exact || len(checks.names) == 0 {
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
	status, verified := checks.status(want, got)
	if !verified {
		return nil
	}

	return status
}

// Return an unchecked status for a pass we cannot use. Both the worker and
// the fleet decide whether to finish from this status. The bool says whether
// the evidence also suffices to advance before the next regular poll.
func (checks *greenHealthChecks) status(want, got *fly.Machine) (*fly.HealthCheckStatus, bool) {
	status := got.AllHealthChecks() // strips compatibility copies of service checks
	// Keep warnings and failures visible even if other results are missing.
	pending := status
	if status.AllPassing() {
		pending = &fly.HealthCheckStatus{}
	}

	version := blueStopVersion(want)
	if want.Version != "" || want.InstanceID != "" {
		if version == "" || blueStopVersion(got) != version || got.ID != want.ID ||
			!hostIsOk(got) || !got.Cordoned || got.State != fly.MachineStateStarted {
			return pending, false
		}
	} else if (got.ID != "" && got.ID != want.ID) || (got.State != "" && got.State != fly.MachineStateStarted) ||
		(got.HostStatus != "" && !hostIsOk(got)) {
		return pending, false
	}

	// A restart doesn't change the version. Metadata events can push the
	// latest start down or out of the response's short event history.
	var start *fly.MachineEvent
	for _, event := range got.Events {
		if event == nil || event.Status != fly.MachineStateStarted {
			return pending, false
		}
		if event.Type == "start" {
			if event.Timestamp <= 0 || event.Timestamp < checks.startedAt {
				return pending, false
			}
			start = event
			checks.startedAt = event.Timestamp

			break
		}
	}

	missing := maps.Clone(checks.names)
	for _, check := range got.Checks {
		if (checks.exact && !missing[check.Name]) ||
			(checks.startedAt > 0 && (check.UpdatedAt == nil || check.UpdatedAt.UnixMilli() < checks.startedAt)) {
			return pending, false
		}
		delete(missing, check.Name)
	}
	if len(missing) != 0 {
		return pending, false
	}

	// Legacy or ambiguous results can only satisfy the regular poll.
	verified := checks.exact && version != "" && got.ID != "" && start != nil && start == got.Events[0]

	return status, verified
}
