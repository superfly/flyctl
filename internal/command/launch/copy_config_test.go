package launch

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command/launch/plan"
	"github.com/superfly/flyctl/internal/flag"
)

const copyConfigBase = `app = 'copied-app'
primary_region = 'iad'
`

const copyConfigWorker = copyConfigBase + `
[processes]
  worker = 'bin/worker'
`

const copyConfigLegacyService = copyConfigBase + `
[processes]
  server = 'bin/server'
  metrics = 'bin/metrics'

[[services]]
  processes = ['server']
  protocol = 'tcp'
  internal_port = 8000
  auto_stop_machines = 'suspend'
  auto_start_machines = true
  min_machines_running = 0
  [[services.ports]]
    port = 80
    handlers = ['http']
    force_https = true
  [[services.ports]]
    port = 443
    handlers = ['tls', 'http']
  [[services.tcp_checks]]
    interval = '15s'
    timeout = '2s'
    grace_period = '1s'
  [services.concurrency]
    type = 'requests'
    soft_limit = 20
    hard_limit = 25
`

const copyConfigMultipleServices = copyConfigLegacyService + `
[[services]]
  processes = ['metrics']
  protocol = 'udp'
  internal_port = 8125
  [[services.ports]]
    port = 8125
`

// Exercise real scanners, then reload the written config. Comparing complete
// service definitions catches dropped ports, process groups, checks and scaling
// settings as well as an unwanted [http_service].
func TestLaunchCopyConfigPreservesServices(t *testing.T) {
	for _, config := range []struct {
		name string
		toml string
	}{
		{name: "default process worker", toml: copyConfigBase},
		{name: "custom process worker", toml: copyConfigWorker},
		{name: "legacy service", toml: copyConfigLegacyService},
		{name: "multiple legacy services", toml: copyConfigMultipleServices},
	} {
		t.Run(config.name, func(t *testing.T) {
			for _, source := range []struct {
				name   string
				files  map[string]string
				config string
				family string
			}{
				{name: "EXPOSE disagrees with services", files: dockerfileApp, family: "Dockerfile"},
				{name: "no EXPOSE", files: map[string]string{"Dockerfile": "FROM nginx\n"}, family: "Dockerfile"},
				{name: "Containerfile", files: map[string]string{"Containerfile": "FROM nginx\nEXPOSE 9000\n"}, family: "Dockerfile"},
				{name: "Go source", files: goApp, family: "Go"},
				{name: "existing build", files: dockerfileApp, config: "\n[build]\n  image = 'nginx:alpine'\n"},
			} {
				t.Run(source.name, func(t *testing.T) {
					env := newManifestEnv()
					res, err := env.buildManifestWithFlyToml(t, source.files, config.toml+source.config, "--copy-config", "--no-deploy")
					require.NoError(t, err)
					original := loadFlyToml(t, res.dir)

					assert.Equal(t, source.family, res.manifest.Plan.ScannerFamily)
					assert.Zero(t, res.manifest.Plan.HttpServicePort)
					assert.False(t, res.manifest.Plan.HttpServicePortSetByScanner)
					if source.family != "" {
						require.NotNil(t, res.cache.sourceInfo)
						assert.Positive(t, res.cache.sourceInfo.Port, "exercise a scanner that would otherwise add an HTTP service")
					}

					_, err = launchPlan(t, res)
					require.NoError(t, err)

					cfg := loadFlyToml(t, res.dir)
					assert.Nil(t, cfg.HTTPService)
					assert.Equal(t, original.Services, cfg.Services)
					assert.Equal(t, original.Processes, cfg.Processes)
					if source.config != "" {
						assert.Equal(t, original.Build, cfg.Build)
					}
					require.NoError(t, cfg.SetMachinesPlatform())
					err, extra := cfg.Validate(res.ctx)
					assert.NoError(t, err, extra)
				})
			}
		})
	}
}

func TestLaunchCopyConfigServiceModes(t *testing.T) {
	for _, config := range []struct {
		name string
		toml string
	}{
		{name: "worker", toml: copyConfigWorker},
		{name: "legacy services", toml: copyConfigMultipleServices},
	} {
		t.Run(config.name, func(t *testing.T) {
			for _, mode := range []struct {
				name string
				args []string
			}{
				{name: "copy config", args: []string{"--copy-config"}},
				{name: "short config flag", args: []string{"-c", "fly.toml"}},
				{name: "long config flag", args: []string{"--config", "fly.toml"}},
				{name: "attach", args: []string{"--attach"}},
				{name: "noninteractive yes", args: []string{"--copy-config", "--yes"}},
				{name: "clone mode", args: []string{"--copy-config", "--now"}},
				{name: "explicit Dockerfile", args: []string{"--copy-config", "--dockerfile", "Dockerfile"}},
			} {
				t.Run(mode.name, func(t *testing.T) {
					// --no-create-app also prevents --now from deploying.
					args := append([]string{"--no-deploy", "--no-create-app"}, mode.args...)
					env := newManifestEnv()
					res, err := env.buildManifestWithFlyToml(t, dockerfileApp, config.toml, args...)
					require.NoError(t, err)
					original := loadFlyToml(t, res.dir)
					assert.Equal(t, 3000, res.cache.sourceInfo.Port)
					assert.Zero(t, res.manifest.Plan.HttpServicePort)
					assert.False(t, res.manifest.Plan.HttpServicePortSetByScanner)

					_, err = launchPlan(t, res)
					require.NoError(t, err)
					assert.Empty(t, env.created)
					cfg := loadFlyToml(t, res.dir)
					assert.Nil(t, cfg.HTTPService)
					assert.Equal(t, original.Services, cfg.Services)
					assert.Equal(t, original.Processes, cfg.Processes)
				})
			}
		})
	}
}

// Only the EXPOSE and VOLUME forms launch has always read may replace what a
// copied fly.toml says.
func TestLaunchCopyConfigKeepsPortAndMounts(t *testing.T) {
	const service = copyConfigBase + "\n[http_service]\n  internal_port = 4000\n"
	const mounts = `
[[mounts]]
  source = 'app_storage'
  destination = '/var/lib/my-data'
  initial_size = '10gb'
`
	jsApp := map[string]string{
		"package.json": `{"name": "app", "scripts": {"start": "node server.js"}, "dependencies": {"express": "^5.0.0"}}`,
		"Dockerfile":   "FROM node\nexpose 5000\n",
	}

	for _, tc := range []struct {
		name       string
		files      map[string]string
		config     string
		wantPort   int
		wantMounts []appconfig.Mount
		needsNode  bool
	}{
		{name: "lowercase EXPOSE", files: map[string]string{"Dockerfile": "FROM nginx\nexpose 3000\n"}, config: service, wantPort: 4000},
		{name: "indented EXPOSE", files: map[string]string{"Dockerfile": "FROM nginx\n  EXPOSE 3000\n"}, config: service, wantPort: 4000},
		{name: "lowercase EXPOSE in a JavaScript app", files: jsApp, config: strings.Replace(service, "4000", "3000", 1), wantPort: 3000, needsNode: true},
		{
			name: "mounts", files: map[string]string{"Dockerfile": "FROM nginx\nVOLUME /var/lib/my-data\n"}, config: service + mounts, wantPort: 4000,
			wantMounts: []appconfig.Mount{{Source: "app_storage", Destination: "/var/lib/my-data", InitialSize: "10gb"}},
		},
		// A canary deploy can't use a mount.
		{name: "no mounts", files: map[string]string{"Dockerfile": "FROM nginx\nVOLUME /var/lib/my-data\n"}, config: service + "\n[deploy]\n  strategy = 'canary'\n", wantPort: 4000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := exec.LookPath("node"); tc.needsNode && err != nil {
				t.Skip("node is not installed")
			}

			res, err := newManifestEnv().buildManifestWithFlyToml(t, tc.files, tc.config, "--copy-config", "--no-deploy")
			require.NoError(t, err)
			_, err = launchPlan(t, res)
			require.NoError(t, err)

			cfg := loadFlyToml(t, res.dir)
			assert.Equal(t, tc.wantPort, cfg.HTTPService.InternalPort)
			assert.Equal(t, tc.wantMounts, cfg.Mounts)
			require.NoError(t, cfg.SetMachinesPlatform())
			err, extra := cfg.Validate(res.ctx)
			assert.NoError(t, err, extra)
		})
	}
}

// A saved manifest may hold a copied fly.toml, but no longer says so.
func TestLaunchCopyConfigManifestKeepsMounts(t *testing.T) {
	const service = copyConfigBase + "\n[http_service]\n  internal_port = 4000\n"
	for _, tc := range []struct {
		name       string
		config     string
		wantMounts []appconfig.Mount
	}{
		{
			name: "mounts", config: service + "\n[[mounts]]\n  source = 'app_storage'\n  destination = '/var/lib/my-data'\n  initial_size = '10gb'\n",
			wantMounts: []appconfig.Mount{{Source: "app_storage", Destination: "/var/lib/my-data", InitialSize: "10gb"}},
		},
		{name: "no mounts", config: service + "\n[deploy]\n  strategy = 'canary'\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"Dockerfile": "FROM nginx\nexpose 3000\nVOLUME /var/lib/my-data\n"}
			res, err := newManifestEnv().buildManifestWithFlyToml(t, files, tc.config, "--copy-config", "--no-deploy")
			require.NoError(t, err)
			data, err := json.Marshal(res.manifest)
			require.NoError(t, err)
			var loaded LaunchManifest
			require.NoError(t, json.Unmarshal(data, &loaded))

			require.NoError(t, flag.SetString(res.ctx, "from-manifest", "manifest.json"))
			state, err := stateFromManifest(res.ctx, loaded, &planBuildCache{appConfig: loaded.Config}, &recoverableErrorBuilder{})
			require.NoError(t, err)
			require.NoError(t, state.Launch(res.ctx))

			cfg := loadFlyToml(t, res.dir)
			assert.Equal(t, 4000, cfg.HTTPService.InternalPort)
			assert.Equal(t, tc.wantMounts, cfg.Mounts)
		})
	}
}

func TestLaunchDockerfileVolume(t *testing.T) {
	res, _, err := newManifestEnv().launchFrom(t, map[string]string{"Dockerfile": "FROM nginx\nexpose 3000\nVOLUME /var/lib/my-data/\n"})
	require.NoError(t, err)

	cfg := loadFlyToml(t, res.dir)
	assert.Equal(t, 3000, cfg.HTTPService.InternalPort)
	assert.Equal(t, []appconfig.Mount{{Source: "my_data", Destination: "/var/lib/my-data"}}, cfg.Mounts)
	require.NoError(t, cfg.SetMachinesPlatform())
	err, extra := cfg.Validate(res.ctx)
	assert.NoError(t, err, extra)
}

// An existing HTTP service must still receive scanner ports, retaining its
// process group and other settings. This also covers a zero scanner port when
// an existing build or --image bypasses source scanning.
func TestLaunchCopyConfigExistingHTTPService(t *testing.T) {
	const config = copyConfigMultipleServices + `
[http_service]
  internal_port = 4000
  processes = ['metrics']
  force_https = true
  auto_stop_machines = 'off'
  auto_start_machines = false
  min_machines_running = 1
  [http_service.concurrency]
    type = 'requests'
    soft_limit = 10
    hard_limit = 15
  [[http_service.checks]]
    interval = '15s'
    timeout = '2s'
    method = 'GET'
    path = '/health'
`
	for _, tc := range []struct {
		name     string
		files    map[string]string
		config   string
		args     []string
		wantPort int
		wantScan bool
	}{
		{name: "EXPOSE overrides port", files: dockerfileApp, wantPort: 3000, wantScan: true},
		{name: "no EXPOSE keeps port", files: map[string]string{"Dockerfile": "FROM nginx\n"}, wantPort: 4000, wantScan: true},
		{name: "Go scanner port", files: goApp, wantPort: 8080, wantScan: true},
		{name: "existing build keeps port", files: dockerfileApp, config: "\n[build]\n  image = 'nginx:alpine'\n", wantPort: 4000},
		{name: "image flag keeps port", files: dockerfileApp, args: []string{"--image", "nginx:alpine"}, wantPort: 4000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"--copy-config", "--no-deploy"}, tc.args...)
			res, err := newManifestEnv().buildManifestWithFlyToml(t, tc.files, config+tc.config, args...)
			require.NoError(t, err)
			original := loadFlyToml(t, res.dir)
			require.NotNil(t, original.HTTPService)
			assert.Equal(t, tc.wantPort, res.manifest.Plan.HttpServicePort)
			assert.Equal(t, tc.wantScan, res.manifest.Plan.HttpServicePortSetByScanner)

			_, err = launchPlan(t, res)
			require.NoError(t, err)
			cfg := loadFlyToml(t, res.dir)
			original.HTTPService.InternalPort = tc.wantPort
			assert.Equal(t, original.HTTPService, cfg.HTTPService)
			assert.Equal(t, original.Services, cfg.Services)
			assert.Equal(t, original.Processes, cfg.Processes)
		})
	}
}

func TestLaunchCopyConfigManifestWithoutCache(t *testing.T) {
	for _, tc := range []struct {
		name string
		toml string
	}{
		{name: "worker", toml: copyConfigWorker},
		{name: "legacy services", toml: copyConfigMultipleServices},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := newManifestEnv().buildManifestWithFlyToml(t, dockerfileApp, tc.toml, "--copy-config", "--no-deploy")
			require.NoError(t, err)
			original := loadFlyToml(t, res.dir)
			data, err := json.Marshal(res.manifest)
			require.NoError(t, err)
			var loaded LaunchManifest
			require.NoError(t, json.Unmarshal(data, &loaded))
			assert.Zero(t, loaded.Plan.HttpServicePort)
			assert.False(t, loaded.Plan.HttpServicePortSetByScanner)

			// A saved manifest has no planning cache. Reload the original
			// config independently, then force stateFromManifest to rescan.
			res.ctx = appconfig.WithConfig(res.ctx, loadFlyToml(t, res.dir))
			state, err := stateFromManifest(res.ctx, loaded, nil, &recoverableErrorBuilder{})
			require.NoError(t, err)
			require.NotNil(t, state.sourceInfo)
			assert.Equal(t, 3000, state.sourceInfo.Port)
			require.NoError(t, state.Launch(res.ctx))
			cfg := loadFlyToml(t, res.dir)
			assert.Nil(t, cfg.HTTPService)
			assert.Equal(t, original.Services, cfg.Services)
			assert.Equal(t, original.Processes, cfg.Processes)
		})
	}
}

func TestLaunchCopyConfigManifestRescanUsesLegacyServicePort(t *testing.T) {
	flyToml := `app = 'example-app'
primary_region = 'iad'

[[services]]
  internal_port = 9000
  protocol = "tcp"
  [[services.ports]]
    handlers = ["http"]
    port = 80
`
	res, err := newManifestEnv().buildManifestWithFlyToml(t, djangoApp, flyToml, "--copy-config", "--no-deploy")
	require.NoError(t, err)
	assert.Zero(t, res.manifest.Plan.HttpServicePort)

	data, err := json.Marshal(res.manifest)
	require.NoError(t, err)
	var loaded LaunchManifest
	require.NoError(t, json.Unmarshal(data, &loaded))

	res.ctx = appconfig.WithConfig(res.ctx, loadFlyToml(t, res.dir))
	res.ctx = context.WithValue(res.ctx, plan.PlanStepKey, "generate")
	state, err := stateFromManifest(res.ctx, loaded, nil, &recoverableErrorBuilder{})
	require.NoError(t, err)
	require.NotNil(t, state.sourceInfo)
	assert.Equal(t, 9000, state.sourceInfo.Port)
	assert.Equal(t, "9000", state.sourceInfo.Env["PORT"])

	var dockerfile string
	for _, file := range state.sourceInfo.Files {
		if file.Path == "Dockerfile" {
			dockerfile = string(file.Contents)
			break
		}
	}
	require.NotEmpty(t, dockerfile)
	assert.Contains(t, dockerfile, "EXPOSE 9000")
	assert.Contains(t, dockerfile, "0.0.0.0:9000")
}

func TestLaunchCopyConfigFalseCreatesHTTPService(t *testing.T) {
	res, err := newManifestEnv().buildManifestWithFlyToml(t, dockerfileApp, copyConfigMultipleServices, "--copy-config=false", "--no-deploy")
	require.NoError(t, err)
	assert.Equal(t, 3000, res.manifest.Plan.HttpServicePort)
	assert.True(t, res.manifest.Plan.HttpServicePortSetByScanner)

	_, err = launchPlan(t, res)
	require.NoError(t, err)
	cfg := loadFlyToml(t, res.dir)
	require.NotNil(t, cfg.HTTPService)
	assert.Equal(t, 3000, cfg.HTTPService.InternalPort)
	assert.Equal(t, []string{"app"}, cfg.HTTPService.Processes)
	assert.Empty(t, cfg.Services)
	assert.Empty(t, cfg.Processes)
}

// A copied size must still control the Machine after a later size edit.
// Extra guest fields used to cause launch to pin the default group's sizing.
func TestLaunchCopyConfigPreservesVMSize(t *testing.T) {
	const config = copyConfigBase + `
[processes]
  app = "bin/web"
  worker = "bin/worker"

[[vm]]
  processes = ["app"]
  size = "shared-cpu-1x"
  kernel_args = ["quiet"]

[[vm]]
  processes = ["worker"]
  size = "performance-4x"
  cpus = 4
`
	res, err := newManifestEnv().buildManifestWithFlyToml(t, dockerfileApp, config, "--copy-config", "--no-deploy")
	require.NoError(t, err)
	original := loadFlyToml(t, res.dir)
	_, err = launchPlan(t, res)
	require.NoError(t, err)

	cfg := loadFlyToml(t, res.dir)
	assert.Equal(t, original.Compute, cfg.Compute)
	worker, err := cfg.ToMachineConfig("worker", nil)
	require.NoError(t, err)
	assert.Equal(t, "performance", worker.Guest.CPUKind)
	assert.Equal(t, 8192, worker.Guest.MemoryMB)

	cfg.ComputeForGroup("app").Size = "performance-2x"
	app, err := cfg.ToMachineConfig("app", nil)
	require.NoError(t, err)
	assert.Equal(t, "performance", app.Guest.CPUKind)
	assert.Equal(t, 2, app.Guest.CPUs)
	assert.Equal(t, 4096, app.Guest.MemoryMB)
}

func TestLaunchCopyConfigResizeFromManifest(t *testing.T) {
	const config = copyConfigBase + "\n[[vm]]\nsize = 'shared-cpu-1x'\n"
	env := newManifestEnv()
	env.region = "iad"
	res, err := env.buildManifestWithFlyToml(t, dockerfileApp, config, "--copy-config", "--no-deploy")
	require.NoError(t, err)
	data, err := json.Marshal(res.manifest)
	require.NoError(t, err)
	var loaded LaunchManifest
	require.NoError(t, json.Unmarshal(data, &loaded))
	require.Nil(t, loaded.Plan.Compute[0].MachineGuest)
	loaded.Plan.CPUKind, loaded.Plan.CPUs, loaded.Plan.MemoryMB = "performance", 2, 4096
	loaded.Plan.VmSize = "performance-2x"

	state, err := stateFromManifest(res.ctx, loaded, res.cache, &recoverableErrorBuilder{})
	require.NoError(t, err)
	summary, err := state.PlanSummary(res.ctx)
	require.NoError(t, err)
	assert.Contains(t, summary, "performance-2x, 4GB RAM")
	assert.Nil(t, loaded.Plan.Compute[0].MachineGuest)
	require.NoError(t, state.Launch(res.ctx))
	machine, err := loadFlyToml(t, res.dir).ToMachineConfig("app", nil)
	require.NoError(t, err)
	assert.Equal(t, "performance", machine.Guest.CPUKind)
	assert.Equal(t, 2, machine.Guest.CPUs)
	assert.Equal(t, 4096, machine.Guest.MemoryMB)
}

func TestLaunchCopyConfigManifestMemory(t *testing.T) {
	const config = copyConfigBase + `
[processes]
  web = "serve"
  worker = "work"

[[vm]]
  memory = "4gb"

[[vm]]
  processes = ["web"]
`
	for _, tc := range []struct {
		name, fields, edit string
	}{
		{"memory only", "memory = '1gb'", "vm_memory"},
		{"edit compute memory", "memory = '1gb'", "memory"},
		{"edit compute memory_mb", "memory = '1gb'\nmemory_mb = 1024", "memory_mb"},
		{"both keys", "memory = '1gb'\nmemory_mb = 1024", "vm_memory"},
		{"memory already matches the edit", "memory = '2gb'\nmemory_mb = 1024", "vm_memory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newManifestEnv()
			env.region = "iad"
			res, err := env.buildManifestWithFlyToml(t, dockerfileApp, config+tc.fields, "--copy-config", "--no-deploy")
			require.NoError(t, err)
			data, err := json.Marshal(res.manifest)
			require.NoError(t, err)
			var loaded LaunchManifest
			require.NoError(t, json.Unmarshal(data, &loaded))
			require.Equal(t, 1024, loaded.Plan.MemoryMB)
			switch tc.edit {
			case "vm_memory":
				loaded.Plan.MemoryMB = 2048
			case "memory":
				loaded.Plan.Compute[1].Memory = "2gb"
			case "memory_mb":
				loaded.Plan.Compute[1].MemoryMB = 2048
			}

			saved, err := json.Marshal(loaded)
			require.NoError(t, err)
			state, err := stateFromManifest(res.ctx, loaded, &planBuildCache{appConfig: loaded.Config}, &recoverableErrorBuilder{})
			require.NoError(t, err)
			summary, err := state.PlanSummary(res.ctx)
			require.NoError(t, err)
			assert.Contains(t, summary, "2GB RAM")
			require.NoError(t, state.Launch(res.ctx))

			cfg := loadFlyToml(t, res.dir)
			web, err := cfg.ToMachineConfig("web", nil)
			require.NoError(t, err)
			assert.Equal(t, 2048, web.Guest.MemoryMB)
			worker, err := cfg.ToMachineConfig("worker", nil)
			require.NoError(t, err)
			assert.Equal(t, 4096, worker.Guest.MemoryMB)

			// Replaying the plan reads the fly.toml we just wrote. It must
			// still compare the edit against the config saved in the manifest.
			var replay LaunchManifest
			require.NoError(t, json.Unmarshal(saved, &replay))
			ctx := context.WithValue(res.ctx, plan.PlanStepKey, "generate")
			ctx = appconfig.WithConfig(ctx, cfg)
			again, err := stateFromManifest(ctx, replay, nil, &recoverableErrorBuilder{})
			require.NoError(t, err)
			require.NoError(t, again.Launch(ctx))
			cfg = loadFlyToml(t, res.dir)
			web, err = cfg.ToMachineConfig("web", web)
			require.NoError(t, err)
			assert.Equal(t, 2048, web.Guest.MemoryMB)

			// Only an explicitly edited memory_mb should win on the next deploy.
			cfg.ComputeForGroup("web").Memory = "1536mb"
			web, err = cfg.ToMachineConfig("web", web)
			require.NoError(t, err)
			if tc.edit == "memory_mb" {
				assert.Equal(t, 2048, web.Guest.MemoryMB)
			} else {
				assert.Equal(t, 1536, web.Guest.MemoryMB)
			}
		})
	}
}
