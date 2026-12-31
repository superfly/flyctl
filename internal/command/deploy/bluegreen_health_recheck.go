package deploy

import (
	"context"
	"fmt"
	"maps"
	"math"
	"strings"
	"time"

	fly "github.com/superfly/fly-go"
)

const greenRecentEvents = 5

// Each worker tracks its own Machine across regular polls and the early recheck.
type greenHealthChecks struct {
	names     map[string]bool
	exact     bool
	startedAt int64
	since     int64 // earliest usable check timestamp for this run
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
	status, verified := checks.status(want, got, nil)
	if !verified {
		return nil
	}

	return status
}

// A check can pass before the Machine reports started and keep that
// timestamp while it stays healthy. Use the preceding transition to date
// this run, but compare start events themselves to reject older snapshots.
func (checks *greenHealthChecks) observeStart(events []*fly.MachineEvent) (*fly.MachineEvent, bool) {
	for i, event := range events {
		if event == nil || event.Status != fly.MachineStateStarted {
			return nil, false
		}
		if event.Type != "start" {
			continue
		}
		if event.Timestamp <= 0 || event.Timestamp < checks.startedAt {
			return nil, false
		}
		checks.startedAt = event.Timestamp
		checks.since = greenRunSince(event.Timestamp, events[i+1:], len(events) == greenRecentEvents)

		return event, true
	}

	return nil, true
}

// A zero bound means the preceding transition may be outside the snapshot.
func greenRunSince(startedAt int64, older []*fly.MachineEvent, truncated bool) int64 {
	for _, event := range older {
		if event == nil || event.Timestamp <= 0 || event.Timestamp > startedAt {
			return startedAt
		}
		switch event.Type {
		case "metadata_update", "cordon", "uncordon", "promote", "rootfs_usage":
			continue
		case "launch":
			if event.Status == fly.MachineStateCreated {
				return event.Timestamp
			}
		case "start", "restart":
			if event.Status == "starting" {
				return event.Timestamp
			}
		}

		return startedAt
	}
	if truncated {
		return 0
	}

	return startedAt
}

// Return an unchecked status for a pass we cannot use. Both the worker and
// the fleet decide whether to finish from this status. The bool says whether
// the evidence also suffices to advance before the next regular poll.
func (checks *greenHealthChecks) status(want, got *fly.Machine, history func() []*fly.MachineEvent) (*fly.HealthCheckStatus, bool) {
	status := got.AllHealthChecks() // strips compatibility copies of service checks
	// Keep warnings and failures visible even if other results are missing.
	pending := status
	if status.AllPassing() {
		pending = &fly.HealthCheckStatus{}
	}

	// A deploy script can uncordon a green to test it through Fly Proxy before
	// its checks pass. That doesn't make the results stale, so the regular poll
	// accepts them. Only the early recheck needs the green to be cordoned.
	version := blueStopVersion(want)
	if want.Version != "" || want.InstanceID != "" {
		if version == "" || blueStopVersion(got) != version || got.ID != want.ID ||
			!hostIsOk(got) || got.State != fly.MachineStateStarted {
			return pending, false
		}
	} else if (got.ID != "" && got.ID != want.ID) || (got.State != "" && got.State != fly.MachineStateStarted) ||
		(got.HostStatus != "" && !hostIsOk(got)) {
		return pending, false
	}

	start, ok := checks.observeStart(got.Events)
	if !ok {
		return pending, false
	}

	missing := maps.Clone(checks.names)
	oldest := int64(math.MaxInt64)
	for _, check := range got.Checks {
		if checks.exact && !missing[check.Name] {
			return pending, false
		}
		if version != "" || checks.startedAt > 0 {
			if check.UpdatedAt == nil {
				return pending, false
			}
			oldest = min(oldest, check.UpdatedAt.UnixMilli())
		}
		delete(missing, check.Name)
	}
	if len(missing) != 0 || oldest < checks.since {
		return pending, false
	}

	// Metadata can push the start or its preceding transition out of Get.
	// Read history only when the visible events cannot establish freshness.
	needsHistory := checks.since == 0 && oldest < checks.startedAt
	if version != "" && start == nil && status.AllPassing() {
		if len(got.Events) == 0 {
			return pending, false
		}
		window := got.Events[len(got.Events)-1].Timestamp
		if window <= 0 {
			return pending, false
		}
		needsHistory = needsHistory || oldest < window
	}
	if needsHistory {
		if version == "" || history == nil || !status.AllPassing() {
			return pending, false
		}
		start, ok = checks.observeStart(history())
		if !ok || start == nil || oldest < checks.since {
			return pending, false
		}
	}

	// Legacy or ambiguous results can only satisfy the regular poll.
	verified := checks.exact && version != "" && got.ID != "" && got.Cordoned && start != nil &&
		start == got.Events[0] && oldest >= start.Timestamp

	return status, verified
}

// Get returns the five newest events. Only use older events if the same
// Machine snapshot is still at the head of the history.
func (bg *blueGreen) greenHistory(ctx context.Context, got *fly.Machine, diagnostics *blueGreenHealthDiagnostics) []*fly.MachineEvent {
	reader, ok := bg.flaps.(releaseHistoryReader)
	if !ok || len(got.Events) != greenRecentEvents || got.Events[0].ID == "" {
		return nil
	}
	readCtx, cancel := context.WithTimeout(fly.WithoutHTTPRetries(ctx), time.Second)
	defer cancel()
	var history []*fly.MachineEvent
	diagnostics.pollStarted()
	err := reader.GetMachineEvents(readCtx, bg.app.Name, got.ID, 50, &history)
	if ctx.Err() != nil {
		return nil
	}
	if err == nil {
		err = readCtx.Err()
	}
	diagnostics.pollFinished(err)
	if err != nil || len(history) <= len(got.Events) {
		return nil
	}
	for i, event := range got.Events {
		if event == nil || event.ID == "" || history[i] == nil || history[i].ID != event.ID {
			return nil
		}
	}

	return history
}
