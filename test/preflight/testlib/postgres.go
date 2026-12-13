//go:build integration

package testlib

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/superfly/flyctl/internal/flyerr"
)

// CreatePostgres retries provisioning only. The caller still exercises the
// created cluster, including the real failover on the three-node path.
func (f *FlyctlTestEnv) CreatePostgres(options string) (string, error) {
	return f.createPostgres(options, defaultFlyctlCommandTimeout)
}

func (f *FlyctlTestEnv) createPostgres(options string, timeout time.Duration) (string, error) {
	const attempts = 3
	for attempt := 1; ; attempt++ {
		if err := f.t.Context().Err(); err != nil {
			return "", err
		}
		// The single-node shard has ten minutes total. Leave room for the
		// remaining assertions and the two-minute app delete request.
		budget := f.commandBudget(timeout, 3*time.Minute)
		if budget <= 0 {
			return "", fmt.Errorf("insufficient time for pg create and cleanup (attempt %d/%d)", attempt, attempts)
		}

		// Never reuse a deleted name while its deletion is propagating.
		app := f.randomAppName()
		ctx, cancel := context.WithTimeout(f.t.Context(), budget)
		cfg := FlyCmdConfig{NoAssertSuccessfulExit: true, NoAssertDeadline: true}
		var watch pgStartup
		if attempt == 1 && strings.Contains(options, "--flex") {
			var stop context.CancelCauseFunc
			ctx, stop = context.WithCancelCause(ctx)
			watch.stop = stop
			cfg.stderrObserver = &watch
		}
		res := f.FlyContextAndConfig(ctx, cfg, "pg create --org %s --name %s --region %s %s --vm-size shared-cpu-1x --volume-size 1",
			f.OrgSlug(), app, f.PrimaryRegion(), options)
		cancel()
		f.Logf("pg create %s in %s (attempt %d/%d) exited %d after %s", app, f.PrimaryRegion(), attempt, attempts, res.ExitCode(), res.duration.Round(time.Millisecond))
		if res.ExitCode() == 0 {
			f.CleanupApp(app)

			return app, nil
		}

		stderr := strings.TrimSpace(res.StdErrString())
		createErr := fmt.Errorf("pg create %s failed (attempt %d/%d): %s", app, attempt, attempts, stderr)
		// The launcher confirms CreateApp before waiting for propagation.
		// A name collision alone must never trigger a delete. Do not log
		// stdout, which can contain the generated database password.
		if !slices.Contains(strings.Split(res.StdOutString(), "\n"), "Created app "+app) {
			return "", fmt.Errorf("%w (app creation unconfirmed, check for leftovers)", createErr)
		}
		if err := f.destroyApp(app, defaultFlyctlCommandTimeout); err != nil {
			return "", fmt.Errorf("%w; %v", createErr, err)
		}
		restarting := watch.stalled && res.ExitCode() == -1
		if attempt == attempts || (!restarting && !retryPostgresCreate(res)) {
			return "", createErr
		}
		f.Logf("%v, retrying with a fresh app", createErr)
	}
}

func retryPostgresCreate(res *FlyctlResult) bool {
	stderr := res.StdErrString()
	return res.ExitCode() == flyerr.ExitCodeDeadlineExceeded ||
		strings.Contains(stderr, "context deadline exceeded") ||
		strings.Contains(stderr, "volume not found") ||
		strings.Contains(stderr, "failed to run enable_postgres_consul: server returned a non-200 status code: 504") ||
		strings.Contains(stderr, "failed to run enable_postgres_consul: Timeout on EnablePostgresConsul.consulUrl")
}

// Observe the CLI's existing health polls without issuing extra requests.
// Only count fresh departures from started on a node that never passed a check.
// Only the first Flex attempt can give way to a fresh cluster early.
type pgStartup struct {
	stop     context.CancelCauseFunc
	pending  string
	machines map[string]*pgStartupMachine
	stalled  bool
}

type pgStartupMachine struct {
	started         bool
	polls, restarts int
}

var pgHealthLine = regexp.MustCompile(`^Waiting for ([a-f0-9]+) to become healthy \((\w+), ([0-9]+/[0-9]+)\)$`)

// Write runs on os/exec's stderr copy goroutine. Wait joins it before
// the caller reads stalled. Unrecognized output leaves the CLI in charge.
func (w *pgStartup) Write(p []byte) (int, error) {
	w.pending += string(p)
	for {
		line, rest, ok := strings.Cut(w.pending, "\n")
		if !ok {
			return len(p), nil
		}
		w.pending = rest
		match := pgHealthLine.FindStringSubmatch(strings.TrimSpace(line))
		if match == nil || w.stalled {
			continue
		}
		id, state, passing := match[1], match[2], match[3]
		if w.machines == nil {
			w.machines = make(map[string]*pgStartupMachine)
		}
		m, seen := w.machines[id]
		if !seen {
			m = &pgStartupMachine{}
			w.machines[id] = m
		}
		if passing != "0/3" {
			// Never recycle a node that has made progress.
			w.machines[id] = nil
			continue
		}
		if m == nil {
			continue
		}
		m.polls++
		leftStarted := m.started && (state == "stopped" || state == "starting")
		m.started = state == "started"
		if !leftStarted {
			continue
		}
		m.restarts++
		// The CLI waits at least a second between polls. Require a fresh
		// third (or later) restart after at least a minute of observations.
		if m.polls >= 61 && m.restarts >= 3 {
			w.stalled = true
			w.stop(fmt.Errorf("machine %s left started %d times with 0/3 checks over %d polls", id, m.restarts, m.polls))
		}
	}
}
