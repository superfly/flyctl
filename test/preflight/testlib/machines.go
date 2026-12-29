//go:build integration

package testlib

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/stretchr/testify/assert"
	fly "github.com/superfly/fly-go"
)

// WaitForMachines polls successful list results until all caller assertions
// pass. A list command failure ends the wait. Use assert in check and guard
// indexing with assert.Len or assert.NotEmpty.
func (f *FlyctlTestEnv) WaitForMachines(app string, check func(assert.TestingT, []*fly.Machine)) []*fly.Machine {
	f.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), 90*time.Second)
	defer cancel()
	machines, err := f.waitForMachines(ctx, app, check, time.Second)
	if err != nil {
		f.Fatalf("%v", err)
	}

	return machines
}

// WaitForMachineCount waits for complete records. An unreachable host can
// leave a Machine in the list without the config callers need to inspect.
func (f *FlyctlTestEnv) WaitForMachineCount(app string, count int) []*fly.Machine {
	f.Helper()

	return f.WaitForMachines(app, func(t assert.TestingT, machines []*fly.Machine) {
		if !assert.Len(t, machines, count) {
			return
		}
		for i, m := range machines {
			if assert.NotNil(t, m, "Machine at index %d", i) {
				assert.NotNil(t, m.Config, "missing config for Machine %s (host status %s)", m.ID, m.HostStatus)
			}
		}
	})
}

type machineAssertions struct{ errors []string }

func (a *machineAssertions) Errorf(format string, args ...any) {
	a.errors = append(a.errors, fmt.Sprintf(format, args...))
}

func (f *FlyctlTestEnv) waitForMachines(ctx context.Context, app string, check func(assert.TestingT, []*fly.Machine), interval time.Duration) ([]*fly.Machine, error) {
	view := *f
	view.retrying = true
	last := "no list response"
	for ctx.Err() == nil {
		res := view.FlyContextAndConfig(ctx, FlyCmdConfig{NoAssertSuccessfulExit: true, NoAssertDeadline: true}, "machines list --app %s --json", app)
		if res.ExitCode() != 0 {
			err := fmt.Errorf("%s exited %d [stdout]: %s [stderr]: %s", res.CmdString(), res.ExitCode(), res.StdOutString(), res.StdErrString())
			if ctx.Err() != nil {
				return nil, fmt.Errorf("%w\nlast completed list result: %s", errors.Join(err, ctx.Err()), last)
			}
			return nil, err
		}
		var machines []*fly.Machine
		if err := json.Unmarshal(res.StdOut().Bytes(), &machines); err != nil {
			return nil, fmt.Errorf("invalid machine list JSON: %w; output: %s", err, res.StdOutString())
		}
		a := new(machineAssertions)
		check(a, machines)
		if len(a.errors) == 0 && ctx.Err() == nil {
			return machines, nil
		}
		last = strings.Join(a.errors, "\n")

		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}

	return nil, fmt.Errorf("machine list for %s never matched: %w; last result: %s", app, ctx.Err(), last)
}
