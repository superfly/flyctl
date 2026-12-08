package deploy

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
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

	assert.Empty(t, machineLimitHint(errors.New("boom"), true))
	assert.Equal(t, "\n"+haLimitHint, machineLimitHint(limit, false))
	assert.Equal(t, "\n"+haLimitHint+"\n"+releaseCommandLimitNote, machineLimitHint(limit, true))
}

func TestReleaseCommandMachineLimitHint(t *testing.T) {
	assert.Empty(t, releaseCommandMachineLimitHint(errors.New("boom")))

	hint := releaseCommandMachineLimitHint(errors.New("The Free plan is limited to 3 Machines."))
	assert.Contains(t, hint, releaseCommandLimitNote)
	assert.Contains(t, hint, "fly scale count 1")
	assert.Contains(t, hint, "--ha=false")
	assert.NotContains(t, hint, "builder")
}
