//go:build integration
// +build integration

package preflight

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/test/preflight/testlib"
)

// runIsolatedAppsTestInParallel is only for TestAppsV2 cases whose app,
// configuration, and workdir are test-local. scripts/preflight.sh bounds the
// shard to two concurrent live app lifecycles.
func runIsolatedAppsTestInParallel(t *testing.T) {
	t.Helper()
	t.Parallel()
}

func TestAppsV2Example(t *testing.T) {
	runIsolatedAppsTestInParallel(t)

	f := testlib.NewTestEnvFromEnv(t)
	appName := f.CreateRandomAppName()
	appUrl := fmt.Sprintf("https://%s.fly.dev", appName)

	result := f.Fly(
		"launch --org %s --name %s --region %s --image nginx --internal-port 80 --now --auto-confirm --ha=false",
		f.OrgSlug(), appName, f.PrimaryRegion(),
	)
	require.Contains(f, result.StdOutString(), "Using image nginx")
	require.Contains(f, result.StdOutString(), fmt.Sprintf("Created app '%s' in organization '%s'", appName, f.OrgSlug()))
	require.Contains(f, result.StdOutString(), "Wrote config file fly.toml")

	require.Eventually(t, func() bool {
		resp, err := http.Get(appUrl)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 20*time.Second, 1*time.Second, "GET %s never returned 200 OK response 20 seconds", appUrl)

	machList := f.MachinesList(appName)
	require.Equal(t, len(machList), 1, "There should be exactly one machine")
	firstMachine := machList[0]

	// DisableMachineAutostart is deprecated and should be nil always
	require.Nil(t, firstMachine.Config.DisableMachineAutostart)
	require.Equal(t, 1, len(firstMachine.Config.Services))
	require.NotNil(t, firstMachine.Config.Services[0].Autostart)
	require.True(t, *firstMachine.Config.Services[0].Autostart)

	require.NotNil(t, firstMachine.Config.Services[0].Autostop)
	assert.Equal(
		t, fly.MachineAutostopStop, *firstMachine.Config.Services[0].Autostop,
		"autostop must be enabled",
	)

	secondReg := f.PrimaryRegion()
	if len(f.OtherRegions()) > 0 {
		secondReg = f.OtherRegions()[0]
	}
	f.Fly("m clone --region %s %s", secondReg, firstMachine.ID)

	result = f.Fly("status")
	require.Equal(f, 2, strings.Count(result.StdOutString(), "started"), "expected 2 machines to be started after cloning the original, instead %s showed: %s", result.CmdString(), result.StdOutString())

	thirdReg := secondReg
	if len(f.OtherRegions()) > 1 {
		thirdReg = f.OtherRegions()[1]
	}
	f.Fly("m clone --region %s %s", thirdReg, firstMachine.ID)

	result = f.Fly("status")
	require.Equal(f, 3, strings.Count(result.StdOutString(), "started"), "expected 3 machines to be started after cloning the original, instead %s showed: %s", result.CmdString(), result.StdOutString())

	f.Fly("secrets set PREFLIGHT_TESTING_SECRET=foo")
	result = f.Fly("secrets list")
	require.Contains(f, result.StdOutString(), "PREFLIGHT_TESTING_SECRET")

	f.Fly("apps restart %s", appName)

	dockerfileContent := `FROM nginx:1.23.3

ENV BUILT_BY_DOCKERFILE=true
`
	dockerfilePath := filepath.Join(f.WorkDir(), "Dockerfile")
	err := os.WriteFile(dockerfilePath, []byte(dockerfileContent), 0o644)
	if err != nil {
		f.Fatalf("failed to write dockerfile at %s error: %v", dockerfilePath, err)
	}

	f.Fly("deploy --buildkit --remote-only --detach")
}

func TestAppsV2ConfigChanges(t *testing.T) {
	runIsolatedAppsTestInParallel(t)

	f := testlib.NewTestEnvFromEnv(t)
	appName := f.CreateRandomAppName()
	configFilePath := filepath.Join(f.WorkDir(), appconfig.DefaultConfigFileName)

	f.Fly(
		"launch --org %s --name %s --region %s --image nginx --internal-port 8080 --ha=false --now --env FOO=BAR",
		f.OrgSlug(), appName, f.PrimaryRegion(),
	)

	f.Fly("config save -a %s -y", appName)
	configFileBytes, err := os.ReadFile(configFilePath)
	require.NoError(t, err, "error trying to read %s after running fly config save", configFilePath)

	newConfigFile := strings.Replace(string(configFileBytes), `FOO = 'BAR'`, `BAR = "QUX"`, 1)
	require.Contains(f, newConfigFile, `BAR = "QUX"`)

	err = os.WriteFile(configFilePath, []byte(newConfigFile), 0o666)
	require.NoError(t, err)

	f.Fly("deploy --buildkit --remote-only --detach")

	result := f.Fly("config show -a %s", appName)
	require.Contains(f, result.StdOutString(), `"internal_port": 80`)

	f.Fly("config save -a %s -y", appName)
	configFileBytes, err = os.ReadFile(configFilePath)
	require.NoError(t, err, "error trying to read %s after running fly config save", configFilePath)
	require.Contains(f, string(configFileBytes), `BAR = 'QUX'`)
}

func TestAppsV2ConfigSave_ProcessGroups(t *testing.T) {
	runIsolatedAppsTestInParallel(t)

	f := testlib.NewTestEnvFromEnv(t)
	appName := f.CreateRandomAppMachines()
	configFilePath := filepath.Join(f.WorkDir(), appconfig.DefaultConfigFileName)

	f.Fly("m run -a %s -r %s --env ENV=preflight --  nginx nginx -g 'daemon off;'", appName, f.PrimaryRegion())
	f.Fly("m run -a %s -r %s --env ENV=preflight --  nginx nginx -g 'daemon off;'", appName, f.PrimaryRegion())
	f.Fly("m run -a %s -r %s --env ENV=preflight --  nginx tail -F /dev/null", appName, f.PrimaryRegion())
	f.Fly("m list -a %s", appName)
	result := f.Fly("config save -a %s", appName)
	configFileBytes, err := os.ReadFile(configFilePath)
	if err != nil {
		f.Fatalf("error trying to read %s after running fly config save: %v", configFilePath, err)
	}
	configFileContent := string(configFileBytes)
	require.Contains(f, configFileContent, "[env]")
	require.Contains(f, configFileContent, `ENV = 'preflight'`)
	require.Contains(f, configFileContent, `[processes]`)
	require.Contains(f, configFileContent, `app = "nginx -g 'daemon off;'"`)
	require.Contains(f, result.StdErr().String(), "Found these additional commands on some machines")
	require.Contains(f, result.StdErr().String(), "tail -F /dev/null")
}

func TestAppsV2ConfigSave_OneMachineNoAppConfig(t *testing.T) {
	runIsolatedAppsTestInParallel(t)

	f := testlib.NewTestEnvFromEnv(t)
	appName := f.CreateRandomAppMachines()
	configFilePath := filepath.Join(f.WorkDir(), appconfig.DefaultConfigFileName)

	f.Fly("m run -a %s -r %s --env ENV=preflight --  nginx tail -F /dev/null", appName, f.PrimaryRegion())
	if _, err := os.Stat(configFilePath); !errors.Is(err, os.ErrNotExist) {
		f.Fatalf("config file exists at %s :-(", configFilePath)
	}
	f.Fly("status -a %s", appName)
	f.Fly("config save -a %s", appName)
	configFileBytes, err := os.ReadFile(configFilePath)
	require.NoError(t, err, "error trying to read %s after running fly config save", configFilePath)

	configFileContent := string(configFileBytes)
	require.Contains(f, configFileContent, "[env]")
	require.Contains(f, configFileContent, `ENV = 'preflight'`)
	require.Contains(f, configFileContent, `[processes]`)
	require.Contains(f, configFileContent, `app = 'tail -F /dev/null'`)
}

func TestAppsV2Config_ParseExperimental(t *testing.T) {
	runIsolatedAppsTestInParallel(t)

	f := testlib.NewTestEnvFromEnv(t)
	appName := f.CreateRandomAppName()
	configFilePath := filepath.Join(f.WorkDir(), appconfig.DefaultConfigFileName)

	config := `
	[experimental]
	  auto_rollback = true
	`

	err := os.WriteFile(configFilePath, []byte(config), 0o644)
	require.NoError(t, err, "error trying to write %s", configFilePath)

	result := f.Fly("launch --no-deploy --ha=false --name %s --region ord --copy-config --org %s", appName, f.OrgSlug())
	require.Contains(f, result.StdOutString(), "Created app")
	require.Contains(f, result.StdOutString(), "Wrote config file fly.toml")
}

func TestAppsV2Config_ProcessGroups(t *testing.T) {
	runIsolatedAppsTestInParallel(t)

	f := testlib.NewTestEnvFromEnv(t)
	appName := f.CreateRandomAppMachines()
	configFilePath := filepath.Join(f.WorkDir(), appconfig.DefaultConfigFileName)

	// High level view:
	//  1. Create an app with no process groups
	//     • expected: one "app" machine
	//  2. Deploy with two process groups ("web", "bar_web")
	//     • expected: one "web" machine and one "bar_web" machine
	//  3. Clone the "bar_web" machine. This is to ensure that all
	//     machines in a group are destroyed. If possible, this machine
	//     is spawned in a different region from the others, as well.
	//     • expected: one "web" machine, two "bar_web" machines
	//  4. Deploy with one process group ("web")
	//     • expected: one "web" machine
	//  3. Set a secret. This checks the 'restartOnly' deploy cycle.
	//     We set update the machine with a custom metadata entry, as well,
	//     to verify that these are preserved across deploys.
	//     • expected: one "web" machine

	deployToml := func(toml string) *testlib.FlyctlResult {
		toml = "app = \"" + appName + "\"\n" + toml
		err := os.WriteFile(configFilePath, []byte(toml), 0o666)
		require.NoError(t, err, "error trying to write %s", configFilePath)
		cmd := f.Fly("deploy --buildkit --remote-only --detach --now --image nginx --ha=false")
		cmd.AssertSuccessfulExit()
		return cmd
	}

	expectMachinesInGroups := func(machines []*fly.Machine, expected map[string]int) {
		found := map[string]int{}
		for _, m := range machines {
			if m.Config == nil || m.Config.Metadata == nil {
				f.Fatalf("invalid configuration for machine %s, expected config.metadata != nil", m.ID)
			}
			// When apps machines are deployed, blank process groups should be canonicalized to
			// "app". If they are blank or unset, this is an error state.
			group := "[unspecified]"
			if val, ok := m.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup]; ok {
				group = val
			}
			found[group]++
		}
		if !reflect.DeepEqual(expected, found) {
			err := "groups mismatch:\n"
			for _, group := range []struct {
				name   string
				values map[string]int
			}{
				{name: "expected", values: expected},
				{name: "found", values: found},
			} {
				err += " " + group.name + ":\n"
				for groupName, numMachines := range group.values {
					err += fmt.Sprintf("  %s: %d\n", groupName, numMachines)
				}
				err += "\n"
			}
			f.Fatal(err)
		}
	}

	// Step 1: No process groups defined, should make one "app" machine

	deployOut := deployToml(`
[[services]]
  internal_port = 8080
  protocol = "tcp"

		[[services.ports]]
		port = 80
`)
	require.Contains(t, deployOut.StdOutString(), `create 1 "app" machine`)

	machines := f.MachinesList(appName)

	expectMachinesInGroups(machines, map[string]int{
		"app": 1,
	})

	// Step 2: Process groups "web" and "bar_web" defined.
	//         Should create two new machines for these apps, in the default region,
	//         and destroy the existing machine in the "app" group.

	deployOut = deployToml(`
[processes]
web = "nginx -g 'daemon off;'"
bar_web = "bash -c 'while true; do sleep 10; done'"

[[services]]
  processes = ["web"] # this service only applies to the web process
  internal_port = 8080
  protocol = "tcp"

		[[services.ports]]
		port = 80
`)
	require.Contains(t, deployOut.StdOutString(), `destroy 1 "app" machine`)
	require.Contains(t, deployOut.StdOutString(), `create 1 "web" machine`)
	require.Contains(t, deployOut.StdOutString(), `create 1 "bar_web" machine`)

	machines = f.MachinesList(appName)

	expectMachinesInGroups(machines, map[string]int{
		"web":     1,
		"bar_web": 1,
	})

	webMachId := ""
	barWebMachId := ""
	for _, m := range machines {
		group := m.Config.Metadata[fly.MachineConfigMetadataKeyFlyProcessGroup]
		switch group {
		case "web":
			webMachId = m.ID
			break
		case "bar_web":
			barWebMachId = m.ID
			break
		}
	}
	// This should never be empty; we verified it above in expectMachinesInGroups
	// If you're going to be paranoid anywhere, though, it should be in tests.
	require.NotEmpty(t, webMachId, "could not find 'web' machine. this is a bug in the test.")

	// Step 3: Clone "bar_web" to ensure that all machines get destroyed.
	secondaryRegion := f.PrimaryRegion()
	if len(f.OtherRegions()) > 0 {
		secondaryRegion = f.OtherRegions()[0]
	}

	f.Fly("m clone %s --region %s", barWebMachId, secondaryRegion)
	f.Fly("machine update %s -m ABCD=EFGH -y", webMachId).AssertSuccessfulExit()

	// Step 4: Process group "web" defined.
	//         Should destroy the "bar_web" machines, and keep the same "web" machine.

	deployOut = deployToml(`
[processes]
web = "nginx -g 'daemon off;'"

[[services]]
  processes = ["web"] # this service only applies to the web process
  http_checks = []
  internal_port = 8080
  protocol = "tcp"
  script_checks = []

		[[services.ports]]
		port = 80
`)
	require.Contains(t, deployOut.StdOutString(), `destroy 2 "bar_web" machines`)
	machines = f.MachinesList(appName)

	expectMachinesInGroups(machines, map[string]int{
		"web": 1,
	})

	// The deploy above ran with --detach, so the web machine may still be
	// replacing. Wait for it to settle before issuing another update, otherwise
	// flaps rejects it with "machine is replacing: concurrent update in progress".
	f.Fly("machine wait %s --state settled", webMachId).AssertSuccessfulExit()

	// Step 5: Set secrets, to ensure that machine data is kept during a 'restartOnly' deploy.
	f.Fly("machine update %s -m CUSTOM=META -y", webMachId).AssertSuccessfulExit()
	f.Fly("secrets set 'SOME=MY_SECRET_TEST_STRING' -a %s", appName).AssertSuccessfulExit()

	machines = f.MachinesList(appName)

	expectMachinesInGroups(machines, map[string]int{
		"web": 1,
	})

	// TODO: Is this assumption sound? Are deploys guaranteed to maintain machine IDs?
	idMatchFound := false
	for _, m := range machines {
		if m.ID == webMachId {
			idMatchFound = true
			// Quick check to make sure the rest of the config is there.
			cmd := m.Config.Init.Cmd
			if len(cmd) <= 0 || cmd[0] != "nginx" {
				f.Fatalf(`Expected command "nginx -g 'daemon off;'", got "%s".`, strings.Join(cmd, " "))
			}
			val, ok := m.Config.Metadata["CUSTOM"]
			require.Equal(t, ok, true, "Expected machine to have metadata['CUSTOM']")
			require.Equal(t, val, "META", "Expected metadata['CUSTOM'] == 'META', got '%s'", val)
			val, ok = m.Config.Metadata["ABCD"]
			require.Equal(t, ok, true, "Expected machine to have metadata['ABCD']")
			require.Equal(t, val, "EFGH", "Expected metadata['ABCD'] == 'EFGH', got '%s'", val)
			break
		}
	}
	require.Equal(t, idMatchFound, true, "could not find 'web' machine with matching machine ID")
}

func TestNoPublicIPDeployMachines(t *testing.T) {
	f := testlib.NewTestEnvFromEnv(t)
	appName := f.CreateRandomAppName()
	f.Fly("launch --org %s --name %s --region %s --now --internal-port 80 --ha=false --image nginx --auto-confirm --no-public-ips", f.OrgSlug(), appName, f.PrimaryRegion())
	result := f.Fly("ips list --json")
	// There should be no ips allocated
	require.Equal(f, "[]\n", result.StdOutString())
}

func TestLaunchCpusMem(t *testing.T) {
	runIsolatedLaunchTestInParallel(t)

	f := testlib.NewTestEnvFromEnv(t)
	appName := f.CreateRandomAppName()

	const maxLaunchAttempts = 3
	var launchResult *testlib.FlyctlResult
	for attempt := 1; attempt <= maxLaunchAttempts; attempt++ {
		launchResult = f.FlyAllowExitFailure("launch --org %s --name %s --region %s --now --internal-port 80 --image nginx --auto-confirm --vm-cpus 4 --vm-memory 8192 --vm-cpu-kind performance", f.OrgSlug(), appName, f.PrimaryRegion())
		if launchResult.ExitCode() == 0 {
			break
		}

		// Allow the intermittently slow LimitedAccessTokenConnection query to retry once more.
		if !strings.Contains(launchResult.StdErrString(), "LimitedAccessTokenConnection") {
			launchResult.AssertSuccessfulExit()
		}

		if attempt < maxLaunchAttempts {
			time.Sleep(5 * time.Second)
		}
	}
	launchResult.AssertSuccessfulExit()

	machines := f.MachinesList(appName)
	require.GreaterOrEqual(f, len(machines), 1)

	firstMachineGuest := machines[0].Config.Guest
	require.Equal(f, 4, firstMachineGuest.CPUs)
	require.Equal(f, 8192, firstMachineGuest.MemoryMB)
	require.Equal(f, "performance", firstMachineGuest.CPUKind)
}

func TestLaunchDetach(t *testing.T) {
	runIsolatedLaunchTestInParallel(t)

	f := testlib.NewTestEnvFromEnv(t)
	appName := f.CreateRandomAppName()

	res := f.Fly("launch --org %s --name %s --region %s --now --internal-port 80 --image nginx --auto-confirm --detach", f.OrgSlug(), appName, f.PrimaryRegion())
	require.NotContains(f, res.StdOutString(), "success")

	res = f.Fly("apps destroy --yes %s", appName)

	res = f.Fly("launch --org %s --name %s --region %s --now --internal-port 80 --image nginx --auto-confirm --copy-config", f.OrgSlug(), appName, f.PrimaryRegion())
	require.Contains(f, res.StdOutString(), "success")
}

func TestDeployDetach(t *testing.T) {
	t.Run("Simple", WithParallel(testDeployDetach))
	t.Run("Batching", WithParallel(testDeployDetachBatching))
}

func testDeployDetach(t *testing.T) {
	f := testlib.NewTestEnvFromEnv(t)
	appName := f.CreateRandomAppName()

	// With auto-stop on, the proxy stops these idle machines and deploy
	// leaves them stopped, so they would never reach "started".
	f.Fly("launch --org %s --name %s --region %s --now --internal-port 80 --image nginx --auto-confirm --auto-stop off", f.OrgSlug(), appName, f.PrimaryRegion())

	ml := f.MachinesList(appName)
	require.GreaterOrEqual(f, len(ml), 1)
	m := ml[0]
	waitMachineStarted(f, m.ID)

	res := f.Fly("deploy --detach")
	require.NotContains(f, res.StdOutString(), "started")

	ml = f.MachinesList(appName)
	require.GreaterOrEqual(f, len(ml), 1)
	m = ml[0]
	waitMachineStarted(f, m.ID)

	res = f.Fly("deploy")
	require.Contains(f, res.StdOutString(), "started")
}

func testDeployDetachBatching(t *testing.T) {
	f := testlib.NewTestEnvFromEnv(t)
	appName := f.CreateRandomAppName()

	// With auto-stop on, the proxy stops these idle machines and deploy
	// leaves them stopped, so they would never reach "started".
	f.Fly("launch --org %s --name %s --region %s --now --internal-port 80 --image nginx --auto-confirm --auto-stop off", f.OrgSlug(), appName, f.PrimaryRegion())
	const count = 6
	f.Fly("scale count %d --yes", count)

	var pending []string
	t.Cleanup(func() {
		for _, id := range pending {
			status := f.FlyBestEffort(5*time.Second, "machine status %s --app %s", id, appName)
			t.Logf("machine %s status (exit %d):\n%s%s", id, status.ExitCode(), status.StdOutString(), status.StdErrString())
		}
	})
	waitStarted := func(updated bool) {
		f.WaitForMachines(appName, func(t assert.TestingT, machines []*fly.Machine) {
			pending = pending[:0]
			assert.Len(t, machines, count)
			for _, m := range machines {
				started := assert.Equal(t, "started", m.State, "machine %s", m.ID)
				matches := true
				if updated {
					matches = assert.NotNil(t, m.Config, "machine %s", m.ID) &&
						assert.Equal(t, "updated", m.Config.Env["PREFLIGHT_BATCH"], "machine %s", m.ID)
				}
				if !started || !matches {
					pending = append(pending, m.ID)
				}
			}
		})
	}
	waitStarted(false)

	// The marker identifies the detached update even if deploy replaced a Machine.
	res := f.Fly("deploy --detach --env PREFLIGHT_BATCH=updated")
	require.NotContains(f, res.StdOutString(), "started")
	waitStarted(true)

	res = f.Fly("deploy")
	require.Contains(f, res.StdOutString(), "started")
}

func TestErrOutput(t *testing.T) {
	f := testlib.NewTestEnvFromEnv(t)

	appName := f.CreateRandomAppName()

	f.Fly("launch --org %s --name %s --region %s --now --internal-port 80 --image nginx --auto-confirm --ha=false", f.OrgSlug(), appName, f.PrimaryRegion())
	machList := f.WaitForMachineCount(appName, 1)
	firstMachine := machList[0]

	res := f.FlyAllowExitFailure("machine update --vm-cpus 3 %s --yes", firstMachine.ID)
	require.NotZero(f, res.ExitCode())
	require.Contains(f, res.StdErrString(), "invalid number of CPUs")

	res = f.FlyAllowExitFailure("machine update --vm-memory 10 %s --yes", firstMachine.ID)
	require.NotZero(f, res.ExitCode())
	require.Contains(f, res.StdErrString(), "invalid memory size")

	res = f.FlyAllowExitFailure("machine update --vm-cpus 4 --vm-memory 256 %s --yes", firstMachine.ID)
	require.NotZero(f, res.ExitCode())
	require.Contains(f, res.StdErrString(), "memory size for config is too low")

	res = f.FlyAllowExitFailure("machine update --vm-cpus 4 --vm-memory 16384 %s --yes", firstMachine.ID)
	require.NotZero(f, res.ExitCode())
	require.Contains(f, res.StdErrString(), "memory size for config is too high")
}

func TestImageLabel(t *testing.T) {
	f := testlib.NewTestEnvFromEnv(t)
	appName := f.CreateRandomAppName()

	dockerfileContent := `FROM nginx:1.23.3

ENV BUILT_BY_DOCKERFILE=true
`
	dockerfilePath := filepath.Join(f.WorkDir(), "Dockerfile")
	err := os.WriteFile(dockerfilePath, []byte(dockerfileContent), 0o644)
	if err != nil {
		f.Fatalf("failed to write dockerfile at %s error: %v", dockerfilePath, err)
	}

	f.Fly("launch --org %s --name %s --region %s --now --internal-port 80 --ha=false --auto-confirm", f.OrgSlug(), appName, f.PrimaryRegion())
	f.Fly("deploy --buildkit --remote-only --label Z=ZZZ -a %s", appName)
	res := f.Fly("image show -a %s --json", appName)

	var machineImages []map[string]string
	res.StdOutJSON(&machineImages)
	require.NotEmpty(f, machineImages)

	for _, image := range machineImages {
		require.Contains(f, image["Labels"], `"Z":"ZZZ"`)
	}
}

// waitMachineStarted waits up to a minute for the machine to be started. When
// it isn't, the failure includes the machine's event log, so a machine that
// was stopped (and by what) shows up in the test output rather than just
// "currently stopped".
func waitMachineStarted(f *testlib.FlyctlTestEnv, machineID string) {
	f.Helper()
	res := f.FlyAllowExitFailure("machine wait %s --state started --wait-timeout 60s", machineID)
	if res.ExitCode() == 0 {
		return
	}
	status := f.FlyAllowExitFailure("machine status %s", machineID)
	f.Fatalf("machine %s did not start: %s\n%s%s", machineID, strings.TrimSpace(res.StdErrString()), status.StdOutString(), status.StdErrString())
}
