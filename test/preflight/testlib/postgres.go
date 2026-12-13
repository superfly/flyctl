//go:build integration

package testlib

import (
	"fmt"
	"slices"
	"strings"
	"testing"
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
		budget := f.postgresBudget(timeout, 3*time.Minute)
		if budget <= 0 {
			return "", fmt.Errorf("insufficient time for pg create and cleanup (attempt %d/%d)", attempt, attempts)
		}

		// Never reuse a deleted name while its deletion is propagating.
		app := f.randomAppName()
		res := f.FlyBestEffort(budget, "pg create --org %s --name %s --region %s %s --vm-size shared-cpu-1x --volume-size 1",
			f.OrgSlug(), app, f.PrimaryRegion(), options)
		f.Logf("pg create %s in %s (attempt %d/%d) exited %d after %s", app, f.PrimaryRegion(), attempt, attempts, res.ExitCode(), res.duration.Round(time.Millisecond))
		if res.ExitCode() == 0 {
			f.Cleanup(func() {
				if err := f.destroyPostgres(app); err != nil {
					f.t.Error(err)
				}
			})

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
		if err := f.destroyPostgres(app); err != nil {
			return "", fmt.Errorf("%w; %v", createErr, err)
		}
		if attempt == attempts || !retryPostgresCreate(res) {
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

func (f *FlyctlTestEnv) postgresBudget(limit, reserve time.Duration) time.Duration {
	if t, ok := f.t.(*testing.T); ok {
		if deadline, ok := t.Deadline(); ok {
			return min(limit, time.Until(deadline)-reserve)
		}
	}

	return limit
}

func (f *FlyctlTestEnv) destroyPostgres(app string) error {
	res := f.FlyBestEffort(f.postgresBudget(defaultFlyctlCommandTimeout, 2*time.Second), "apps destroy --yes %s", app)
	if res.ExitCode() != 0 {
		return fmt.Errorf("cleanup of %s exited %d: %s", app, res.ExitCode(), res.StdErrString())
	}

	return nil
}
