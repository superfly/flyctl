package deploy

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/iostreams"
)

func TestIsMachineLimitError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"trial", errors.New("failed to launch VM: Your $1 Fly.io trial is limited to 3 Machines. Add a credit card and choose Pay As You Go to raise the limit: https://fly.io/dashboard/acme/billing"), true},
		{"free plan", errors.New("The Free plan is limited to 3 Machines. Upgrade to Pay As You Go to raise the limit: https://fly.io/dashboard/acme/billing"), true},
		{"other organizations", errors.New("Your organization has reached its machine limit. Please contact billing@fly.io"), true},
		{"limit of one", errors.New("The Free plan is limited to 1 Machine. Upgrade to Pay As You Go to raise the limit"), true},
		{"wrapped", fmt.Errorf("failed to launch VM: %w", errors.New("The Free plan is limited to 10 Machines.")), true},
		{"cpu limit", errors.New("Your $1 Fly.io trial is limited to 8 CPU cores per Machine. Add a credit card to raise the limit"), false},
		{"memory limit", errors.New("Your $1 Fly.io trial is limited to 2048 MB of memory per Machine"), false},
		{"unrelated", errors.New("insufficient resources to create new machine"), false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isMachineLimitError(tc.err))
		})
	}
}

func TestMachineLimitHint(t *testing.T) {
	limit := errors.New("Your $1 Fly.io trial is limited to 3 Machines.")

	assert.Empty(t, machineLimitHint(errors.New("boom"), haLimitHint, true))
	assert.Equal(t, "\n"+haLimitHint, machineLimitHint(limit, haLimitHint, false))
	assert.Equal(t, "\n"+haLimitHint+"\n"+releaseCommandLimitNote, machineLimitHint(limit, haLimitHint, true))
	assert.Equal(t, "\n"+canaryLimitHint, machineLimitHint(limit, canaryLimitHint, false))
	// Without advice from the caller, --ha=false isn't suggested.
	assert.Empty(t, machineLimitHint(limit, "", false))
	assert.Equal(t, "\n"+releaseCommandLimitNote, machineLimitHint(limit, "", true))
}

func TestReleaseCommandMachineLimitHint(t *testing.T) {
	limit := errors.New("The Free plan is limited to 3 Machines.")

	assert.Empty(t, releaseCommandMachineLimitHint(errors.New("boom"), "acme", []string{"app"}))

	hint := releaseCommandMachineLimitHint(limit, "acme", []string{"app"})
	assert.Contains(t, hint, releaseCommandLimitNote)
	assert.Contains(t, hint, "\n  fly scale count 1 --yes -a acme\n")
	assert.Contains(t, hint, "--ha=false")
	assert.NotContains(t, hint, "builder")

	// fly scale count rejects a group the app doesn't have, "app" included.
	hint = releaseCommandMachineLimitHint(limit, "acme", []string{"web", "worker"})
	assert.Contains(t, hint, "\n  fly scale count web=1 worker=1 --yes -a acme\n")

	// A first deploy has no Machines to scale down.
	hint = releaseCommandMachineLimitHint(limit, "acme", nil)
	assert.Equal(t, "\n"+releaseCommandLimitNote+"\n"+orgWideLimitNote, hint)
	assert.NotContains(t, hint, "fly scale count")
}

func TestWithMachineLimitAdvice(t *testing.T) {
	boom := errors.New("boom")
	assert.Same(t, boom, withMachineLimitAdvice(boom, bluegreenLimitHint))
	assert.NoError(t, withMachineLimitAdvice(nil, bluegreenLimitHint))

	limit := errors.New("Your $1 Fly.io trial is limited to 3 Machines.")
	err := withMachineLimitAdvice(limit, bluegreenLimitHint)
	assert.ErrorIs(t, err, limit)
	assert.Equal(t, limit.Error()+"\n"+bluegreenLimitHint, err.Error())
}

// The hints have to reach the errors the deploy returns.
func TestMachineLimitHintWiring(t *testing.T) {
	const appName = "acme"
	limit := errors.New("failed to launch VM: Your $1 Fly.io trial is limited to 3 Machines.")
	ios, _, _, _ := iostreams.Test()
	client := &mockFlapsClient{LaunchFunc: func(context.Context, string, fly.LaunchMachineInput) (*fly.Machine, error) {
		return nil, limit
	}}
	group := func(name string) *fly.Machine {
		return &fly.Machine{Config: &fly.MachineConfig{Metadata: map[string]string{fly.MachineConfigMetadataKeyFlyProcessGroup: name}}}
	}
	newDeployment := func(machines ...*fly.Machine) *machineDeployment {
		return &machineDeployment{
			app:                   &flaps.App{Name: appName},
			appConfig:             &appconfig.Config{AppName: appName, Deploy: &appconfig.Deploy{ReleaseCommand: "true"}},
			flapsClient:           client,
			img:                   "registry.example.invalid/acme:fixture",
			io:                    ios,
			colorize:              ios.ColorScheme(),
			machineSet:            machine.NewMachineSet(client, ios, appName, machines, false),
			releaseCommandMachine: machine.NewMachineSet(client, ios, appName, nil, false),
			waitTimeout:           time.Second,
		}
	}
	ctx := context.Background()

	t.Run("app Machine", func(t *testing.T) {
		md := newDeployment()

		_, err := md.spawnMachineInGroup(ctx, "app", withLimitAdvice(haLimitHint))
		require.ErrorIs(t, err, limit)
		assert.Contains(t, err.Error(), "\n"+haLimitHint)
		// The release command is configured, but its Machine doesn't exist.
		assert.NotContains(t, err.Error(), releaseCommandLimitNote)

		_, err = md.spawnMachineInGroup(ctx, "app")
		require.ErrorIs(t, err, limit)
		assert.NotContains(t, err.Error(), "--ha=false")

		md.releaseCommandMachine = machine.NewMachineSet(client, ios, appName, []*fly.Machine{{ID: "release"}}, false)
		_, err = md.spawnMachineInGroup(ctx, "app")
		require.ErrorIs(t, err, limit)
		assert.Contains(t, err.Error(), "\n"+releaseCommandLimitNote)
	})

	t.Run("release command Machine", func(t *testing.T) {
		_, err := newDeployment(group("web"), group("web"), group("worker")).createReleaseCommandMachine(ctx, "release")
		require.ErrorIs(t, err, limit)
		assert.Contains(t, err.Error(), "\n"+releaseCommandLimitNote)
		assert.Contains(t, err.Error(), "fly scale count web=1 --yes -a "+appName)

		_, err = newDeployment().createReleaseCommandMachine(ctx, "release")
		require.ErrorIs(t, err, limit)
		assert.Contains(t, err.Error(), orgWideLimitNote)
		assert.NotContains(t, err.Error(), "fly scale count")
	})

	t.Run("planned Machine", func(t *testing.T) {
		_, err := newDeployment().launchPlannedMachine(ctx, fly.LaunchMachineInput{})
		require.ErrorIs(t, err, limit)
		assert.Contains(t, err.Error(), "\n"+orgWideLimitNote)
	})
}
