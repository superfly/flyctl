//go:build integration
// +build integration

package preflight

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/test/preflight/testlib"
)

func TestFlyConsole(t *testing.T) {
	f := testlib.NewTestEnvFromEnv(t)
	appName := f.CreateRandomAppMachines()
	targetOutput := "console test in " + appName

	// The image is based on Debian bookworm.
	f.WriteFlyToml(`
app = "%s"
primary_region = "%s"
console_command = "/bin/echo '%s'"

[build]
  image = "nginx:1.29-bookworm"

[processes]
  app = "/bin/sleep inf"
`,
		appName, f.PrimaryRegion(), targetOutput,
	)

	deployResult := f.Fly("deploy --buildkit --remote-only --ha=false")
	f.Logf("Deploy output: %s", deployResult.StdOutString())
	f.Logf("Deploy stderr: %s", deployResult.StdErrString())

	// Wait for machine to be started and ready
	machines := f.WaitForMachines(appName, func(t assert.TestingT, machines []*fly.Machine) {
		if assert.Len(t, machines, 1) {
			assert.Equal(t, "started", machines[0].State)
		}
	})
	appMachineID := machines[0].ID

	t.Run("console_command", func(t *testing.T) {
		f := f.WithTest(t)
		result := f.Fly("console")
		f.Logf("Console output: %s", result.StdOutString())
		f.Logf("Console stderr: %s", result.StdErrString())
		output := result.StdOutString()
		require.Contains(t, output, targetOutput)
	})

	t.Run("dockerfile", func(t *testing.T) {
		f := f.WithTest(t)
		dockerfile := filepath.Join(t.TempDir(), "dockerfile")
		err := os.WriteFile(dockerfile, []byte(`
FROM alpine:latest
CMD ["/bin/sleep", "inf"]
`), 0644)
		require.NoError(t, err)

		result := f.Fly("console -a %s --dockerfile %s", appName, dockerfile)
		f.Logf("Console stderr: %s", result.StdErrString())
		assert.Contains(t, result.StdOutString(), targetOutput, "console_command is still used")

		// Because of the dockerfile, the image here is Alpine.
		result = f.Fly("console -a %s --dockerfile %s --command 'cat /etc/os-release'", appName, dockerfile)
		f.Logf("Console stderr: %s", result.StdErrString())
		assert.Contains(t, result.StdOutString(), "ID=alpine")
	})

	// All the tests above make ephemeral machines. They should be gone eventually.
	f.WaitForMachines(appName, func(t assert.TestingT, machines []*fly.Machine) {
		if len(machines) != 1 {
			listed := make([]string, 0, len(machines))
			for _, machine := range machines {
				listed = append(listed, fmt.Sprintf("%s (%s)", machine.ID, machine.State))
			}
			assert.Fail(t, "ephemeral console Machines should be gone", "listed %v, expected only %s", listed, appMachineID)
			return
		}
		assert.Equal(t, appMachineID, machines[0].ID)
	})
}
