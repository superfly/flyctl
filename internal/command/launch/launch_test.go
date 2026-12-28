package launch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	genq "github.com/Khan/genqlient/graphql"

	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command/launch/plan"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/internal/uiex"
	mpgv1 "github.com/superfly/flyctl/internal/uiex/mpg/v1"
	mpgv2 "github.com/superfly/flyctl/internal/uiex/mpg/v2"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/scanner"
)

// A database or storage provider that failed used to be printed and
// dropped, so launch deployed the app without it and exited 0. Launch must
// stop before the deploy, with fly.toml written so `fly deploy` works once
// the failure is fixed.
func TestLaunchStopsBeforeDeployWhenProvisioningFails(t *testing.T) {
	launch := func(t *testing.T, workspace bool, args ...string) (out, errOut *bytes.Buffer, dir string, err error) {
		t.Helper()
		regionsErr := errors.New("regions unavailable")

		ios, _, out, errOut := iostreams.Test()
		ctx := iostreams.NewContext(context.Background(), ios)
		flags := New().Flags()
		require.NoError(t, flags.Parse(args))
		ctx = flagctx.NewContext(ctx, flags)
		ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{})
		ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{
			CreateAppFunc: func(_ context.Context, req flaps.CreateAppRequest) (*flaps.App, error) {
				return &flaps.App{Name: req.Name}, nil
			},
			WaitForAppFunc: func(context.Context, string) error { return nil },
			// Nothing before createDatabases needs regions; Upstash does.
			GetRegionsFunc: func(context.Context) (*flaps.RegionData, error) { return nil, regionsErr },
		})

		dir = t.TempDir()
		info := &scanner.SourceInfo{SkipDeploy: true}
		if workspace {
			info.DeployFromWorkspaceRoot = true
			info.DeployDocs = "Run 'fly deploy' from the workspace root with --config and --dockerfile pointing to this app's files."
			dir = filepath.Join(dir, "my $app & %app%")
			require.NoError(t, os.Mkdir(dir, 0o755))
		}
		state := &launchState{
			workingDir: dir,
			configPath: filepath.Join(dir, "fly.toml"),
			LaunchManifest: LaunchManifest{Plan: &plan.LaunchPlan{
				AppName: "my-app",
				Redis:   plan.RedisPlan{UpstashRedis: &plan.UpstashRedisPlan{}},
			}},
			planBuildCache: planBuildCache{
				appConfig: appconfig.NewConfig(),
				// With SkipDeploy, reaching the deploy step prints
				// "Your app is ready!" instead of deploying.
				sourceInfo: info,
			},
			cache: map[string]any{},
		}

		return out, errOut, dir, state.Launch(ctx)
	}

	t.Run("stops with recovery steps", func(t *testing.T) {
		out, errOut, dir, err := launch(t, false)

		assert.ErrorContains(t, err, "regions unavailable")
		assert.ErrorContains(t, err, "app my-app was created")
		assert.ErrorContains(t, err, "fly deploy")
		// fly deploy never provisions anything, so the error must say how to
		// provision what failed before deploying.
		assert.ErrorContains(t, err, "fly redis create")
		// fly redis create doesn't attach; launch set REDIS_URL itself.
		assert.ErrorContains(t, err, "REDIS_URL")
		// Plan steps stop before fly.toml exists, so name the app.
		assert.ErrorContains(t, err, "-a my-app")
		// A launch with --path writes fly.toml elsewhere; deploy must find it.
		assert.ErrorContains(t, err, deployHint(dir, filepath.Join(dir, "fly.toml")))
		// Redis may exist already; don't send them to create a second one.
		assert.ErrorContains(t, err, "fly redis list")
		assert.Contains(t, errOut.String(), "Error provisioning Upstash Redis: regions unavailable")
		assert.NotContains(t, out.String(), "Your app is ready")
		assert.FileExists(t, filepath.Join(dir, "fly.toml"))
	})

	t.Run("workspace recovery uses the workspace root", func(t *testing.T) {
		_, _, dir, err := launch(t, true)

		require.ErrorContains(t, err, "fly redis create")
		assert.ErrorContains(t, err, "from the workspace root")
		assert.ErrorContains(t, err, "--dockerfile")
		assert.ErrorContains(t, err, "\nSet `--config` to "+filepath.Join(dir, "fly.toml"))
		assert.NotContains(t, err.Error(), "--config "+dir)
	})

	t.Run("a later failure keeps the provisioning error", func(t *testing.T) {
		_, _, _, err := launch(t, false, "--secret", "no-equals-sign")

		assert.ErrorContains(t, err, "invalid secret format")
		assert.ErrorContains(t, err, "regions unavailable")
		assert.ErrorContains(t, err, "fly redis create")
	})
}

// Relaunching over a file a scanner generates (Dockerfile, fly-deploy.yml)
// asks before overwriting it. Without a terminal the file is kept, and the
// output has to say so, or an agent never learns why its change is missing.
func TestScannerCreateFilesKeepsExistingFileHeadless(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "Dockerfile")
	require.NoError(t, os.WriteFile(path, []byte("old"), 0o600))

	ios, _, out, _ := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), ios)
	ctx = flagctx.NewContext(ctx, New().Flags())

	state := &launchState{
		workingDir: dir,
		planBuildCache: planBuildCache{sourceInfo: &scanner.SourceInfo{
			Files: []scanner.SourceFile{{Path: "Dockerfile", Contents: []byte("new")}},
		}},
	}

	require.NoError(t, state.scannerCreateFiles(ctx))

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "old", string(got))
	assert.Contains(t, out.String(), "Not overwriting "+path)
	assert.Contains(t, out.String(), "--yes")
}

func TestWillCreateManagedPostgresCluster(t *testing.T) {
	tests := []struct {
		name     string
		postgres plan.PostgresPlan
		planStep string
		expected bool
	}{
		{
			name: "new managed postgres",
			postgres: plan.PostgresPlan{
				ManagedPostgres: &plan.ManagedPostgresPlan{},
			},
			expected: true,
		},
		{
			name: "postgres plan step",
			postgres: plan.PostgresPlan{
				ManagedPostgres: &plan.ManagedPostgresPlan{},
			},
			planStep: "postgres",
			expected: true,
		},
		{
			name: "deploy plan step",
			postgres: plan.PostgresPlan{
				ManagedPostgres: &plan.ManagedPostgresPlan{},
			},
			planStep: "deploy",
			expected: false,
		},
		{
			name: "existing managed postgres",
			postgres: plan.PostgresPlan{
				ManagedPostgres: &plan.ManagedPostgresPlan{ClusterID: "mpg_123"},
			},
			expected: false,
		},
		{
			name: "unmanaged postgres",
			postgres: plan.PostgresPlan{
				FlyPostgres: &plan.FlyPostgresPlan{},
			},
			expected: false,
		},
		{
			name:     "no postgres",
			postgres: plan.PostgresPlan{},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := &launchState{
				LaunchManifest: LaunchManifest{
					Plan: &plan.LaunchPlan{Postgres: tt.postgres},
				},
			}

			assert.Equal(t, tt.expected, state.willCreateManagedPostgresCluster(tt.planStep))
		})
	}
}

func TestManagedPostgresCreationPrompt(t *testing.T) {
	state := &launchState{
		LaunchManifest: LaunchManifest{
			Plan: &plan.LaunchPlan{
				AppName:    "my-app",
				RegionCode: "iad",
				Postgres: plan.PostgresPlan{
					ManagedPostgres: &plan.ManagedPostgresPlan{
						Plan: "basic",
					},
				},
			},
		},
	}

	assert.Equal(t,
		`This launch will create a new Managed Postgres database, "my-app-db", on the Basic plan ($38/mo) in iad. This is an additional paid resource. How would you like to proceed?`,
		state.managedPostgresCreationPrompt(),
	)
}

func TestLaunchWithoutManagedPostgresCluster(t *testing.T) {
	state := &launchState{
		LaunchManifest: LaunchManifest{
			Plan: &plan.LaunchPlan{
				Postgres: plan.PostgresPlan{
					ManagedPostgres: &plan.ManagedPostgresPlan{
						Plan: "basic",
					},
				},
			},
		},
	}

	state.launchWithoutManagedPostgresCluster()

	assert.Nil(t, state.Plan.Postgres.ManagedPostgres)
	assert.False(t, state.willCreateManagedPostgresCluster(""))
}

func TestUpdateConfigSuspendAfterPlanEdits(t *testing.T) {
	flags := New().Flags()
	require.NoError(t, flags.Parse([]string{"--auto-stop", "suspend"}))
	ctx := flagctx.NewContext(context.Background(), flags)

	for _, tc := range []struct {
		name   string
		worker *appconfig.Compute
		want   fly.MachineAutostop
	}{
		{"resized app", nil, fly.MachineAutostopSuspend},
		{"large worker", &appconfig.Compute{Size: "performance-2x"}, fly.MachineAutostopStop},
		{"memory_mb wins", &appconfig.Compute{Memory: "1gb", MachineGuest: &fly.MachineGuest{CPUs: 2, MemoryMB: 4096}}, fly.MachineAutostopStop},
		{"GPU with memory override", &appconfig.Compute{Size: "a100-40gb", Memory: "1gb"}, fly.MachineAutostopStop},
		{"invalid memory", &appconfig.Compute{Memory: "invalid"}, fly.MachineAutostopStop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The manifest resized the app from 4GB to 1GB.
			app := &appconfig.Compute{Memory: "4gb", MachineGuest: &fly.MachineGuest{CPUKind: "shared", CPUs: 2}}
			cfg := appconfig.NewConfig()
			if tc.worker != nil {
				cfg.Processes = map[string]string{"app": "run-app", "worker": "run-worker"}
				app.Processes = []string{"app"}
				tc.worker.Processes = []string{"worker"}
			}
			state := &launchState{
				LaunchManifest: LaunchManifest{Plan: &plan.LaunchPlan{
					HttpServicePort: 8080,
					MemoryMB:        1024,
					Compute:         []*appconfig.Compute{app, tc.worker},
				}},
				planBuildCache: planBuildCache{appConfig: cfg},
			}
			state.updateConfig(ctx)
			assert.Equal(t, "1gb", app.Memory)
			assert.Equal(t, new(tc.want), cfg.HTTPService.AutoStopMachines)
		})
	}
}

func TestWebUIConfirmsManifestMemoryWithoutCompute(t *testing.T) {
	ctx := flagctx.NewContext(t.Context(), New().Flags())
	for _, tc := range []struct {
		name   string
		web    *appconfig.Compute
		reply  string
		wantMB int
	}{
		{"confirm memory", &appconfig.Compute{Memory: "2gb"}, "2048", 2048},
		{"confirm memory_mb", &appconfig.Compute{Memory: "1gb", MachineGuest: &fly.MachineGuest{MemoryMB: 2048}}, "2048", 2048},
		{"resize back", &appconfig.Compute{Memory: "2gb"}, "1024", 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := appconfig.NewConfig()
			cfg.Processes = map[string]string{"web": "serve", "worker": "work"}
			tc.web.Processes = []string{"web"}
			cfg.Compute = []*appconfig.Compute{
				{Processes: []string{"worker"}, MachineGuest: &fly.MachineGuest{CPUs: 1}},
				tc.web,
			}
			state := &launchState{
				originalCompute: &appconfig.Compute{Memory: "1gb"},
				LaunchManifest:  LaunchManifest{Plan: &plan.LaunchPlan{MemoryMB: 1024, Compute: cfg.Compute}},
				planBuildCache:  planBuildCache{appConfig: cfg},
			}
			require.NoError(t, state.prepareWebUIMemory())
			require.Equal(t, 2048, state.Plan.MemoryMB)
			require.NoError(t, state.applyWebUIPlan(ctx, map[string]any{
				"vm_memory": tc.reply, "vm_cpus": 1, "vm_cpu_kind": "shared",
			}))
			require.NoError(t, state.updateComputeFromDeprecatedGuestFields(ctx))
			state.updateConfig(ctx)
			web, err := cfg.ToMachineConfig("web", nil)
			require.NoError(t, err)
			assert.Equal(t, tc.wantMB, web.Guest.MemoryMB)
			worker, err := cfg.ToMachineConfig("worker", nil)
			require.NoError(t, err)
			assert.Equal(t, 1024, worker.Guest.MemoryMB)
		})
	}
}

func TestWebUIMemoryAfterManifestEdit(t *testing.T) {
	flags := New().Flags()
	require.NoError(t, flags.Parse([]string{"--auto-stop", "suspend"}))
	ctx := flagctx.NewContext(t.Context(), flags)

	for _, tc := range []struct {
		name, memory string
		wantMB       int
		wantAutoStop fly.MachineAutostop
	}{
		{"confirm manifest edit", "1024", 1536, fly.MachineAutostopSuspend},
		{"resize to suspend limit", "2048", 2048, fly.MachineAutostopSuspend},
		{"resize above suspend limit", "4096", 4096, fly.MachineAutostopStop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The user edited the VM in the manifest before opening the UI.
			cfg := appconfig.NewConfig()
			cfg.Compute = []*appconfig.Compute{{Memory: "1536mb"}}
			state := &launchState{
				originalCompute: &appconfig.Compute{Memory: "1gb"},
				LaunchManifest:  LaunchManifest{Plan: &plan.LaunchPlan{MemoryMB: 1024, Compute: cfg.Compute}},
				planBuildCache:  planBuildCache{appConfig: cfg},
			}
			require.NoError(t, state.applyWebUIPlan(ctx, map[string]any{
				"compute":           cfg.Compute,
				"vm_memory":         tc.memory,
				"http_service_port": 8080,
			}))
			state.updateConfig(ctx)
			machine, err := cfg.ToMachineConfig("", nil)
			require.NoError(t, err)
			assert.Equal(t, tc.wantMB, machine.Guest.MemoryMB)
			require.NotNil(t, cfg.HTTPService)
			assert.Equal(t, new(tc.wantAutoStop), cfg.HTTPService.AutoStopMachines)
		})
	}
}

// The plan's memory is written as `memory` only: a memory_mb beside it takes
// precedence, so editing `memory` in fly.toml later would have no effect.
func TestUpdateConfigWritesPlanMemoryOnce(t *testing.T) {
	newState := func(compute *appconfig.Compute, memoryMB int) *launchState {
		return &launchState{
			LaunchManifest: LaunchManifest{Plan: &plan.LaunchPlan{
				AppName:  "my-app",
				MemoryMB: memoryMB,
				Compute:  []*appconfig.Compute{compute},
			}},
			planBuildCache: planBuildCache{appConfig: appconfig.NewConfig()},
		}
	}

	t.Run("memory set from a guest", func(t *testing.T) {
		compute := guestToCompute(&fly.MachineGuest{CPUKind: "shared", CPUs: 1, MemoryMB: 1024, KernelArgs: []string{"x"}})
		state := newState(compute, 1024)

		state.updateConfig(context.Background())

		got := state.appConfig.Compute[0]
		assert.Equal(t, "1gb", got.Memory)
		assert.Zero(t, got.MemoryMB)
	})

	t.Run("plan memory without a memory key", func(t *testing.T) {
		compute := &appconfig.Compute{MachineGuest: &fly.MachineGuest{CPUKind: "shared", CPUs: 1}}
		state := newState(compute, 512)

		state.updateConfig(context.Background())

		got := state.appConfig.Compute[0]
		assert.Equal(t, "512mb", got.Memory)
		assert.Zero(t, got.MemoryMB)
	})

	t.Run("unchanged plan keeps both memory keys", func(t *testing.T) {
		compute := &appconfig.Compute{Memory: "2gb", MachineGuest: &fly.MachineGuest{MemoryMB: 1024}}
		state := newState(compute, 1024)
		state.updateConfig(context.Background())
		assert.Equal(t, "2gb", compute.Memory)
		assert.Equal(t, 1024, compute.MemoryMB)
	})

	t.Run("an explicit memory_mb is kept", func(t *testing.T) {
		compute := &appconfig.Compute{MachineGuest: &fly.MachineGuest{CPUKind: "shared", CPUs: 1, MemoryMB: 2048}}
		state := newState(compute, 1024)

		state.updateConfig(context.Background())

		got := state.appConfig.Compute[0]
		assert.Equal(t, 2048, got.MemoryMB)
		assert.Empty(t, got.Memory)
	})

	for _, tc := range []struct {
		name, size, memory string
		planMB             int
		want               string
	}{
		{"edited memory", "shared-cpu-1x", "512mb", 1024, "1gb"},
		{"edit back to preset", "shared-cpu-1x", "512mb", 256, "256mb"},
		{"equivalent memory", "shared-cpu-1x", "1024mb", 1024, "1024mb"},
		{"unknown size has no preset defaults", "unknown", "", 1024, "1gb"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compute := &appconfig.Compute{
				Size:         tc.size,
				Memory:       tc.memory,
				MachineGuest: &fly.MachineGuest{KernelArgs: []string{"quiet"}},
			}
			state := newState(compute, tc.planMB)
			state.updateConfig(context.Background())
			assert.Equal(t, tc.want, compute.Memory)
			assert.Zero(t, compute.MemoryMB)
		})
	}

	t.Run("edited memory on a size-only block", func(t *testing.T) {
		compute := &appconfig.Compute{Size: "shared-cpu-1x"}
		state := newState(compute, 1024)
		state.updateConfig(context.Background())
		assert.Equal(t, "1gb", compute.Memory)
	})
}

// The plan's memory comes from the default process group, so it must not
// replace a `memory` another group already has.
func TestUpdateConfigKeepsExistingMemory(t *testing.T) {
	app := guestToCompute(&fly.MachineGuest{CPUKind: "shared", CPUs: 1, MemoryMB: 1024, KernelArgs: []string{"x"}})
	worker := &appconfig.Compute{
		Memory:       "4gb",
		MachineGuest: &fly.MachineGuest{CPUKind: "shared", CPUs: 2},
		Processes:    []string{"worker"},
	}
	verbatim := &appconfig.Compute{
		Memory:       "1024mb",
		MachineGuest: &fly.MachineGuest{CPUKind: "shared", CPUs: 1},
		Processes:    []string{"cron"},
	}
	state := &launchState{
		LaunchManifest: LaunchManifest{Plan: &plan.LaunchPlan{
			AppName:  "my-app",
			MemoryMB: 1024,
			Compute:  []*appconfig.Compute{app, worker, verbatim},
		}},
		planBuildCache: planBuildCache{appConfig: appconfig.NewConfig()},
	}

	state.updateConfig(context.Background())

	got := state.appConfig.Compute
	assert.Equal(t, "1gb", got[0].Memory)
	assert.Equal(t, "4gb", got[1].Memory)
	assert.Equal(t, "1024mb", got[2].Memory)
	for _, c := range got {
		assert.Zero(t, c.MemoryMB)
	}
}

// A vm_memory edited in a manifest (the Launch UI does this, leaving the
// plan's compute as it was) replaces the default group's memory and nothing
// else.
func TestUpdateConfigPlanMemoryOverridesDefaultCompute(t *testing.T) {
	app := guestToCompute(&fly.MachineGuest{CPUKind: "shared", CPUs: 1, MemoryMB: 1024, KernelArgs: []string{"x"}})
	worker := &appconfig.Compute{
		Memory:       "4gb",
		MachineGuest: &fly.MachineGuest{CPUKind: "shared", CPUs: 2},
		Processes:    []string{"worker"},
	}
	state := &launchState{
		LaunchManifest: LaunchManifest{Plan: &plan.LaunchPlan{
			AppName:  "my-app",
			MemoryMB: 2048,
			Compute:  []*appconfig.Compute{app, worker},
		}},
		planBuildCache: planBuildCache{appConfig: appconfig.NewConfig()},
	}

	state.updateConfig(context.Background())

	got := state.appConfig.Compute
	assert.Equal(t, "2gb", got[0].Memory)
	assert.Zero(t, got[0].MemoryMB)
	assert.Equal(t, "4gb", got[1].Memory)
}

// With named process groups, the default group is the first by name, and its
// compute is the one the plan's memory belongs to.
func TestUpdateConfigPlanMemoryWithNamedGroups(t *testing.T) {
	cfg := appconfig.NewConfig()
	cfg.Processes = map[string]string{"web": "serve", "worker": "work"}
	web := &appconfig.Compute{
		Memory:       "1gb",
		MachineGuest: &fly.MachineGuest{CPUKind: "shared", CPUs: 1},
		Processes:    []string{"web"},
	}
	worker := &appconfig.Compute{
		Memory:       "4gb",
		MachineGuest: &fly.MachineGuest{CPUKind: "shared", CPUs: 2},
		Processes:    []string{"worker"},
	}
	state := &launchState{
		LaunchManifest: LaunchManifest{Plan: &plan.LaunchPlan{
			AppName:  "my-app",
			MemoryMB: 2048,
			Compute:  []*appconfig.Compute{worker, web},
		}},
		planBuildCache: planBuildCache{appConfig: cfg},
	}

	state.updateConfig(context.Background())

	assert.Equal(t, "2gb", web.Memory)
	assert.Equal(t, "4gb", worker.Memory)
}

// A nil entry in the plan's compute is skipped, not dereferenced, and
// doesn't stop an edited vm_memory reaching the default group.
func TestUpdateConfigSkipsNilCompute(t *testing.T) {
	app := guestToCompute(&fly.MachineGuest{CPUKind: "shared", CPUs: 1, MemoryMB: 1024, KernelArgs: []string{"x"}})
	state := &launchState{
		LaunchManifest: LaunchManifest{Plan: &plan.LaunchPlan{
			AppName:  "my-app",
			MemoryMB: 2048,
			Compute:  []*appconfig.Compute{nil, app},
		}},
		planBuildCache: planBuildCache{appConfig: appconfig.NewConfig()},
	}

	assert.NotPanics(t, func() { state.updateConfig(context.Background()) })
	assert.Equal(t, "2gb", app.Memory)
}

func TestMemoryString(t *testing.T) {
	assert.Equal(t, "1gb", memoryString(1024))
	assert.Equal(t, "4gb", memoryString(4096))
	assert.Equal(t, "256mb", memoryString(256))
	assert.Equal(t, "1536mb", memoryString(1536))
}

func TestDeployHintKeepsPathsOutOfTheCommand(t *testing.T) {
	// PowerShell expands $app inside double quotes and cmd.exe %app%, so a
	// path can't be pasted into a command safely for every shell.
	dir := filepath.Join(t.TempDir(), "my $app")

	assert.Equal(t, "`fly deploy` in "+dir, deployHint(dir, filepath.Join(dir, "fly.toml")))
	assert.Equal(t, "`fly deploy` in "+dir+"\nSet `--config` to staging.toml", deployHint(dir, filepath.Join(dir, "staging.toml")))
	special := "test $app & %app%.toml"
	assert.Equal(t, "`fly deploy` in "+dir+"\nSet `--config` to "+special, deployHint(dir, filepath.Join(dir, special)))
	// The source directory is the build context, wherever the config lives.
	assert.Equal(t, "`fly deploy` in "+dir+"\nSet `--config` to "+filepath.Join("deploy", "staging.toml"), deployHint(dir, filepath.Join(dir, "deploy", "staging.toml")))
}

// A cluster that exists but failed to attach may already have the app's
// database and default user: retrying needs --yes and a new user.
func TestPostgresAttachRetry(t *testing.T) {
	retry := postgresAttachRetry("my-app-db", "my-app", false)
	assert.Contains(t, retry, "--superuser=false")
	assert.Contains(t, postgresAttachRetry("my-app-db", "my-app", true), "--superuser=true")

	assert.Contains(t, retry, "fly postgres attach --app my-app my-app-db")
	assert.Contains(t, retry, "--yes")
	assert.Regexp(t, `--database-user my-app-db-\d+`, retry)

	err := attachFailed(errors.New("secrets unavailable"), retry)
	assert.ErrorIs(t, err, errPostgresAttach)
	assert.ErrorContains(t, err, retry)
	assert.ErrorContains(t, err, "if DATABASE_URL is unset and there is no attachment")
}

// Launching onto an existing Managed Postgres cluster sets the URL `fly mpg
// attach` sets, on the plan's database. The v1 API has no credentials for a
// v2 cluster, so reading them there set DATABASE_URL to just "/my-app-db".
func TestAttachExistingManagedPostgres(t *testing.T) {
	attach := func(t *testing.T, flapsClient *mock.FlapsClient, v1 *mock.MpgV1Client, v2 *mock.MpgV2Client) (map[string]*string, error) {
		t.Helper()
		var secrets map[string]*string
		flapsClient.GetAppFunc = func(context.Context, string) (*flaps.App, error) {
			return &flaps.App{Name: "my-app", Organization: flaps.AppOrganizationInfo{Slug: "my-org"}}, nil
		}
		flapsClient.UpdateAppSecretsFunc = func(_ context.Context, _ string, values map[string]*string) (*fly.UpdateAppSecretsResp, error) {
			secrets = values

			return &fly.UpdateAppSecretsResp{Version: 1}, nil
		}

		// Setting secrets saves their version to the config file, whose lock
		// lands in the working directory when no config dir is set.
		dir := t.TempDir()
		t.Chdir(dir)
		previous := viper.Get(flyctl.ConfigAppSecretsMinvers)
		t.Cleanup(func() { viper.Set(flyctl.ConfigAppSecretsMinvers, previous) })

		ios, _, _, _ := iostreams.Test()
		ctx := iostreams.NewContext(context.Background(), ios)
		ctx = mpgv2.WithWakeWait(ctx, mpgv2.WakeWait{Timeout: 20 * time.Millisecond, Interval: time.Millisecond})
		ctx = state.WithConfigDirectory(ctx, dir)
		ctx = flapsutil.NewContextWithClient(ctx, flapsClient)
		ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
			GetOrganizationFunc: func(context.Context, string) (*uiex.Organization, error) {
				return &uiex.Organization{RawSlug: "my-org"}, nil
			},
		})
		ctx = mpgv1.NewContextWithClient(ctx, v1)
		ctx = mpgv2.NewContextWithClient(ctx, v2)

		launch := &launchState{LaunchManifest: LaunchManifest{Plan: &plan.LaunchPlan{
			AppName:  "my-app",
			Postgres: plan.PostgresPlan{ManagedPostgres: &plan.ManagedPostgresPlan{DbName: "my-app-db", ClusterID: "cluster-id"}},
		}}}
		err := launch.createManagedPostgres(ctx)

		return secrets, err
	}

	// v2Cluster stubs a v2 cluster whose credentials carry databaseURL and
	// the pooled pgbouncerURI. The v1 API finds the cluster but, as for any
	// v2 cluster, has no credentials.
	v2Cluster := func(databaseURL, pgbouncerURI string) (*mock.FlapsClient, *mock.MpgV1Client, *mock.MpgV2Client) {
		flapsClient := &mock.FlapsClient{
			GetManagedPostgresClusterFunc: func(_ context.Context, id string) (flaps.ManagedPostgresCluster, error) {
				return flaps.ManagedPostgresCluster{ID: id, Organization: flaps.ManagedPostgresOrganization{Slug: "my-org"}}, nil
			},
		}
		v1 := &mock.MpgV1Client{
			GetManagedClusterByIdFunc: func(_ context.Context, id string) (mpgv1.GetManagedClusterResponse, error) {
				return mpgv1.GetManagedClusterResponse{Data: mpgv1.ManagedCluster{Id: id, Version: 2, Organization: fly.Organization{Slug: "my-org"}}}, nil
			},
		}
		v2 := &mock.MpgV2Client{
			GetClusterByIdFunc: func(_ context.Context, id string) (mpgv2.GetClusterResponse, error) {
				return mpgv2.GetClusterResponse{
					Data: mpgv2.ManagedCluster{Id: id, Organization: fly.Organization{Slug: "my-org"}},
					Credentials: mpgv2.GetClusterCredentialsResponse{
						User:          "fly-user",
						Password:      "secret",
						DBName:        "fly-db",
						ConnectionUri: pgbouncerURI,
						DatabaseURL:   databaseURL,
					},
				}, nil
			},
		}

		return flapsClient, v1, v2
	}

	t.Run("v2 cluster", func(t *testing.T) {
		flapsClient, v1, v2 := v2Cluster(
			"postgresql://fly-user:secret@direct.cluster-id.flympg.net/fly-db",
			"postgresql://fly-user:secret@pgbouncer.cluster-id.flympg.net/fly-db",
		)
		secrets, err := attach(t, flapsClient, v1, v2)

		require.NoError(t, err)
		require.Contains(t, secrets, "DATABASE_URL")
		assert.Equal(t, "postgresql://fly-user:secret@direct.cluster-id.flympg.net/my-app-db", *secrets["DATABASE_URL"])
	})

	// A ui-ex without database_url sends only the pooled URI.
	t.Run("v2 cluster without database_url", func(t *testing.T) {
		flapsClient, v1, v2 := v2Cluster("", "postgresql://fly-user:secret@pgbouncer.cluster-id.flympg.net/fly-db")
		secrets, err := attach(t, flapsClient, v1, v2)

		require.NoError(t, err)
		require.Contains(t, secrets, "DATABASE_URL")
		assert.Equal(t, "postgresql://fly-user:secret@pgbouncer.cluster-id.flympg.net/my-app-db", *secrets["DATABASE_URL"])
	})

	t.Run("v2 cluster without credentials yet", func(t *testing.T) {
		flapsClient, v1, v2 := v2Cluster("", "")
		secrets, err := attach(t, flapsClient, v1, v2)

		assert.ErrorContains(t, err, "connection URI is empty")
		assert.Nil(t, secrets)
	})

	t.Run("v2 cluster waking from a pause", func(t *testing.T) {
		flapsClient, v1, v2 := v2Cluster("postgresql://fly-user:secret@direct.cluster-id.flympg.net/fly-db", "")
		awake := v2.GetClusterByIdFunc
		calls := 0
		v2.GetClusterByIdFunc = func(ctx context.Context, id string) (mpgv2.GetClusterResponse, error) {
			calls++
			if calls == 1 {
				return mpgv2.GetClusterResponse{
					Credentials: mpgv2.GetClusterCredentialsResponse{Status: mpgv2.CredentialsStatusWaking},
				}, nil
			}

			return awake(ctx, id)
		}
		secrets, err := attach(t, flapsClient, v1, v2)

		require.NoError(t, err)
		require.Contains(t, secrets, "DATABASE_URL")
		assert.Equal(t, 2, calls)
	})

	// The wait for a waking cluster is its own retry, so the lookup isn't repeated.
	t.Run("v2 cluster that stays paused", func(t *testing.T) {
		flapsClient, v1, v2 := v2Cluster("", "")
		calls := 0
		v2.GetClusterByIdFunc = func(context.Context, string) (mpgv2.GetClusterResponse, error) {
			calls++

			return mpgv2.GetClusterResponse{
				Credentials: mpgv2.GetClusterCredentialsResponse{Status: mpgv2.CredentialsStatusPaused},
			}, nil
		}
		secrets, err := attach(t, flapsClient, v1, v2)

		assert.ErrorIs(t, err, mpgv2.ErrClusterPaused)
		assert.NotContains(t, err.Error(), "All attempts fail")
		assert.Equal(t, 1, calls)
		assert.Nil(t, secrets)
	})

	t.Run("v2 cluster still waking after the wait", func(t *testing.T) {
		flapsClient, v1, v2 := v2Cluster("", "")
		v2.GetClusterByIdFunc = func(context.Context, string) (mpgv2.GetClusterResponse, error) {
			return mpgv2.GetClusterResponse{
				Credentials: mpgv2.GetClusterCredentialsResponse{Status: mpgv2.CredentialsStatusWaking},
			}, nil
		}
		secrets, err := attach(t, flapsClient, v1, v2)

		assert.ErrorIs(t, err, mpgv2.ErrClusterWaking)
		assert.NotContains(t, err.Error(), "All attempts fail")
		assert.Nil(t, secrets)
	})

	// The lookup that finds the cluster names its organization, so a cluster
	// of another one is refused before its credentials are read.
	t.Run("v2 cluster of another organization", func(t *testing.T) {
		flapsClient, v1, v2 := v2Cluster("postgresql://fly-user:secret@direct.cluster-id.flympg.net/fly-db", "")
		flapsClient.GetManagedPostgresClusterFunc = func(_ context.Context, id string) (flaps.ManagedPostgresCluster, error) {
			return flaps.ManagedPostgresCluster{ID: id, Organization: flaps.ManagedPostgresOrganization{Slug: "other-org"}}, nil
		}
		calls := 0
		awake := v2.GetClusterByIdFunc
		v2.GetClusterByIdFunc = func(ctx context.Context, id string) (mpgv2.GetClusterResponse, error) {
			calls++

			return awake(ctx, id)
		}
		secrets, err := attach(t, flapsClient, v1, v2)

		assert.ErrorContains(t, err, "They must be in the same organization")
		assert.NotContains(t, err.Error(), "failed retrieving cluster")
		assert.Equal(t, 0, calls)
		assert.Nil(t, secrets)
	})

	t.Run("v1 cluster", func(t *testing.T) {
		flapsClient := &mock.FlapsClient{
			GetManagedPostgresClusterFunc: func(context.Context, string) (flaps.ManagedPostgresCluster, error) {
				return flaps.ManagedPostgresCluster{}, flaps.ErrFlapsNotFound
			},
		}
		v1 := &mock.MpgV1Client{
			GetManagedClusterByIdFunc: func(_ context.Context, id string) (mpgv1.GetManagedClusterResponse, error) {
				return mpgv1.GetManagedClusterResponse{
					Data:        mpgv1.ManagedCluster{Id: id, Version: 1, Organization: fly.Organization{Slug: "my-org"}},
					Credentials: mpgv1.GetManagedClusterCredentialsResponse{ConnectionUri: "postgresql://fly-user:secret@pgbouncer.v1.flympg.net/fly-db"},
				}, nil
			},
		}
		v2 := &mock.MpgV2Client{
			GetClusterByIdFunc: func(context.Context, string) (mpgv2.GetClusterResponse, error) {
				return mpgv2.GetClusterResponse{}, errors.New("v2 API asked about a v1 cluster")
			},
		}
		secrets, err := attach(t, flapsClient, v1, v2)

		require.NoError(t, err)
		require.Contains(t, secrets, "DATABASE_URL")
		assert.Equal(t, "postgresql://fly-user:secret@pgbouncer.v1.flympg.net/my-app-db", *secrets["DATABASE_URL"])
	})
}

// Phoenix and others generate secrets, set on the app before fly.toml is
// written. --no-create-app has no app to set them on: say which to set
// later instead of failing the config-only launch.
func TestScannerCreateSecretsWithoutApp(t *testing.T) {
	ios, _, out, _ := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), ios)
	flags := New().Flags()
	require.NoError(t, flags.Parse([]string{"--no-create-app"}))
	ctx = flagctx.NewContext(ctx, flags)
	// No stubs: any secrets call on the missing app panics.
	ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{})

	state := &launchState{
		LaunchManifest: LaunchManifest{Plan: &plan.LaunchPlan{AppName: "my-app"}},
		planBuildCache: planBuildCache{sourceInfo: &scanner.SourceInfo{Secrets: []scanner.Secret{{
			Key:      "SECRET_KEY_BASE",
			Generate: func() (string, error) { return "generated", nil },
		}}}},
	}

	require.NoError(t, state.scannerCreateSecrets(ctx))
	assert.Contains(t, out.String(), "SECRET_KEY_BASE")
	assert.Contains(t, out.String(), "fly secrets set")
	assert.NotContains(t, out.String(), "generated")
}

// fakeGenqClient answers every GraphQL request with data, or fails with err.
func fakeGenqClient(data string, err error) genq.Client {
	return mock.GraphQLClient(func(_ context.Context, _ *genq.Request, resp *genq.Response) error {
		if err != nil {
			return err
		}

		return json.Unmarshal([]byte(data), resp.Data)
	})
}

// The deploy token for GitHub Actions is made after the app exists. A token
// that can't create tokens (a deploy token, say) used to fail the launch at
// that point; now any failure says how to set the secret by hand, with the
// right token, and launch carries on. Only cancellation still stops it.
func TestSetupGitHubActionsToken(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake gh is a shell script")
	}

	const token = "FlyV1 fm2_deploy"
	errNotAuthorized := errors.New("input:3:2: createLimitedAccessToken Not authorized to access this createlimitedaccesstoken")

	for _, tc := range []struct {
		name       string
		genqErr    error
		ghExit     int
		envToken   bool
		planStep   string
		cancel     bool
		wantErr    bool
		wantSecret bool
		wantOut    []string
		wantErrOut []string
		notErrOut  []string
	}{
		{
			name:       "token set",
			wantSecret: true,
			wantOut:    []string{"Setting FLY_API_TOKEN secret"},
		},
		{
			name:       "token not allowed to create tokens",
			genqErr:    errNotAuthorized,
			wantErrOut: []string{"Couldn't create a deploy token for GitHub Actions: the token you're using isn't allowed to create tokens", "Logged in as yourself (`fly auth login`)", "fly tokens create deploy -x 999999h"},
		},
		{
			name:       "token from the environment",
			genqErr:    errNotAuthorized,
			envToken:   true,
			wantErrOut: []string{"FLY_API_TOKEN is set; without it, logged in as yourself", "fly tokens create deploy -x 999999h"},
		},
		{
			name:       "other failure",
			genqErr:    errors.New("503 Service Unavailable"),
			wantErrOut: []string{"Couldn't create a deploy token for GitHub Actions: 503 Service Unavailable", "fly tokens create deploy -x 999999h"},
			notErrOut:  []string{"fly auth login"},
		},
		{
			name:       "gh fails",
			ghExit:     1,
			wantSecret: true,
			wantErrOut: []string{"gh: not logged in", "Couldn't set the FLY_API_TOKEN secret", "fly tokens create deploy -x 999999h"},
		},
		{
			name:       "plan step warns without the steps",
			genqErr:    errNotAuthorized,
			planStep:   "generate",
			wantErrOut: []string{"Couldn't create a deploy token for GitHub Actions"},
			notErrOut:  []string{"fly tokens create deploy"},
		},
		{name: "canceled", cancel: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			secret := filepath.Join(bin, "secret")
			gh := fmt.Sprintf("#!/bin/sh\ncat > %q\n[ %d -eq 0 ] || { echo 'gh: not logged in' >&2; exit %d; }\n", secret, tc.ghExit, tc.ghExit)
			require.NoError(t, os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0o755))
			t.Setenv("PATH", bin+":/bin:/usr/bin")
			t.Setenv("FLY_ACCESS_TOKEN", "")
			t.Setenv("FLY_API_TOKEN", "")
			if tc.envToken {
				t.Setenv("FLY_API_TOKEN", token)
			}

			ios, _, out, errOut := iostreams.Test()
			ctx, cancel := context.WithCancel(iostreams.NewContext(context.Background(), ios))
			defer cancel()
			if tc.planStep != "" {
				ctx = context.WithValue(ctx, plan.PlanStepKey, tc.planStep)
			}
			ctx = flagctx.NewContext(ctx, New().Flags())
			ctx = uiexutil.NewContextWithClient(ctx, &mock.UiexClient{
				GetOrganizationFunc: func(_ context.Context, slug string) (*uiex.Organization, error) {
					return &uiex.Organization{ID: "org-1", Slug: slug}, nil
				},
			})
			ctx = flyutil.NewContextWithClient(ctx, &mock.Client{
				GenqClientFunc: func() genq.Client {
					if tc.cancel {
						cancel()

						return fakeGenqClient("", context.Canceled)
					}

					return fakeGenqClient(`{"createLimitedAccessToken":{"limitedAccessToken":{"tokenHeader":"`+token+`"}}}`, tc.genqErr)
				},
			})

			state := &launchState{
				LaunchManifest: LaunchManifest{Plan: &plan.LaunchPlan{OrgSlug: "personal"}},
				planBuildCache: planBuildCache{sourceInfo: &scanner.SourceInfo{
					GitHubActions: scanner.GitHubActionsStruct{Deploy: true, Secrets: true},
				}},
				cache: map[string]any{},
			}

			err := state.setupGitHubActions(ctx, "my-app")

			if tc.wantErr {
				require.ErrorIs(t, err, context.Canceled)

				return
			}
			require.NoError(t, err)

			got, readErr := os.ReadFile(secret)
			if tc.wantSecret {
				require.NoError(t, readErr)
				assert.Equal(t, token, string(got), "gh gets the token on stdin")
			} else {
				assert.True(t, os.IsNotExist(readErr), "gh not run")
			}
			for _, want := range tc.wantOut {
				assert.Contains(t, out.String(), want)
			}
			for _, want := range tc.wantErrOut {
				assert.Contains(t, errOut.String(), want)
			}
			for _, unwanted := range tc.notErrOut {
				assert.NotContains(t, errOut.String(), unwanted)
			}
		})
	}
}

// FLYCTL-12T0: launching from a manifest leaves sourceInfo nil, and building
// the Tigris request dereferenced it, crashing `fly launch` with a nil
// pointer panic instead of creating the bucket.
func TestTigrisExtensionParamsWithoutSourceInfo(t *testing.T) {
	state := &launchState{
		LaunchManifest: LaunchManifest{Plan: &plan.LaunchPlan{
			AppName:    "my-app",
			RegionCode: "iad",
			ObjectStorage: plan.ObjectStoragePlan{
				TigrisObjectStorage: &plan.TigrisObjectStoragePlan{Name: "my-bucket"},
			},
		}},
	}

	params := state.tigrisExtensionParams(nil)
	assert.Equal(t, "tigris", params.Provider)
	assert.Equal(t, "my-bucket", *params.OverrideName)
	assert.Nil(t, params.OverrideExtensionSecretKeyNames)

	// Scanners like Laravel rename the Tigris secrets; keep passing that through.
	overrides := map[string]map[string]string{"tigris": {"BUCKET_NAME": "AWS_BUCKET"}}
	state.sourceInfo = &scanner.SourceInfo{OverrideExtensionSecretKeyNames: overrides}
	assert.Equal(t, overrides, state.tigrisExtensionParams(nil).OverrideExtensionSecretKeyNames)
}

// With nobody to ask, the launch creates the cluster anyway, as scripts rely
// on, but it says what that costs and how to skip it.
func TestConfirmManagedPostgresCreationWithoutPrompt(t *testing.T) {
	for _, tc := range []struct {
		yes  bool
		db   string
		hint bool
	}{
		{hint: true},
		{yes: true, hint: true},
		{db: "true", hint: true},
		// Asked for by name: no point saying how to avoid it.
		{db: "mpg"},
	} {
		ios, _, _, errOut := iostreams.Test()
		ctx := iostreams.NewContext(context.Background(), ios)

		flagSet := pflag.NewFlagSet("test", pflag.ContinueOnError)
		flagSet.Bool("yes", tc.yes, "")
		flagSet.String("db", tc.db, "")
		ctx = flagctx.NewContext(ctx, flagSet)

		state := &launchState{
			LaunchManifest: LaunchManifest{
				Plan: &plan.LaunchPlan{
					AppName:    "my-app",
					RegionCode: "iad",
					Postgres: plan.PostgresPlan{
						ManagedPostgres: &plan.ManagedPostgresPlan{Plan: "basic"},
					},
				},
			},
		}

		require.NoError(t, state.confirmManagedPostgresCreation(ctx, "my-app", ""))
		assert.NotNil(t, state.Plan.Postgres.ManagedPostgres, "the cluster is still created")
		assert.Contains(t, errOut.String(), "($38/mo)")
		assert.Equal(t, tc.hint, strings.Contains(errOut.String(), "--no-db"), "%+v: %s", tc, errOut.String())
		if tc.hint {
			assert.Contains(t, errOut.String(), "--db=upg for Unmanaged Postgres instead")
		}
	}
}
