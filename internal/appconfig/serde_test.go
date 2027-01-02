package appconfig

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
)

func TestLoadTOMLAppConfigWithAppName(t *testing.T) {
	const path = "./testdata/app-name.toml"

	p, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Equal(t, p.AppName, "test-app")
}

func TestLoadTOMLAppConfigWithBuilderName(t *testing.T) {
	const path = "./testdata/build.toml"

	p, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Equal(t, p.Build.Builder, "builder/name")
}

func TestLoadTOMLAppConfigWithImage(t *testing.T) {
	const path = "./testdata/image.toml"

	p, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Equal(t, p.Build.Image, "image/name")
}

func TestLoadTOMLAppConfigWithDockerfile(t *testing.T) {
	const path = "./testdata/docker.toml"

	p, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Equal(t, p.Build.Dockerfile, "./Dockerfile")
}

func TestLoadTOMLAppConfigWithCompose(t *testing.T) {
	const path = "./testdata/compose.toml"

	p, err := LoadConfig(path)
	require.NoError(t, err)
	require.NotNil(t, p.Build)
	require.NotNil(t, p.Build.Compose)
	assert.Equal(t, p.Build.Compose.File, "docker-compose.yml")
}

func TestLoadTOMLAppConfigWithComposeAutoDetect(t *testing.T) {
	const path = "./testdata/compose-autodetect.toml"

	// Create a temporary compose.yaml file in the testdata directory
	composeFile := "./testdata/compose.yaml"
	err := os.WriteFile(composeFile, []byte("version: '3'\nservices:\n  app:\n    image: test\n"), 0644)
	require.NoError(t, err)
	defer os.Remove(composeFile)

	p, err := LoadConfig(path)
	require.NoError(t, err)
	require.NotNil(t, p.Build)
	require.NotNil(t, p.Build.Compose)
	assert.Equal(t, p.Build.Compose.File, "") // File is empty in config

	// Test the detection
	detected, err := p.DetectComposeFile()
	require.NoError(t, err)
	assert.Equal(t, "./testdata/compose.yaml", filepath.ToSlash(detected))
}

func TestDetectComposeFileWithExplicitFile(t *testing.T) {
	const path = "./testdata/compose.toml"

	p, err := LoadConfig(path)
	require.NoError(t, err)
	require.NotNil(t, p.Build)
	require.NotNil(t, p.Build.Compose)

	// When file is explicitly set, DetectComposeFile should return it
	detected, err := p.DetectComposeFile()
	require.NoError(t, err)
	assert.Equal(t, "docker-compose.yml", detected)
}

func TestDetectComposeFile(t *testing.T) {
	tmpDir := t.TempDir()
	t.Chdir(tmpDir)
	configPath := filepath.Join(tmpDir, "fly.toml")

	// Write a minimal config
	err := os.WriteFile(configPath, []byte("app = 'test'\n[build.compose]\n"), 0644)
	require.NoError(t, err)

	config, err := LoadConfig(configPath)
	require.NoError(t, err)

	// Test each well-known filename
	for _, filename := range WellKnownComposeFilenames {
		t.Run(filename, func(t *testing.T) {
			// Remove any existing compose files
			for _, f := range WellKnownComposeFilenames {
				os.Remove(filepath.Join(tmpDir, f))
			}

			// Create the test file
			composePath := filepath.Join(tmpDir, filename)
			err := os.WriteFile(composePath, []byte("test"), 0644)
			require.NoError(t, err)

			// Test detection
			detected, err := config.DetectComposeFile()
			require.NoError(t, err)
			assert.Equal(t, filename, detected)
		})
	}

	// Test when no compose file exists
	t.Run("no compose file", func(t *testing.T) {
		// Remove all compose files
		for _, f := range WellKnownComposeFilenames {
			os.Remove(filepath.Join(tmpDir, f))
		}

		detected, err := config.DetectComposeFile()
		require.ErrorContains(t, err, "no Compose file found")
		assert.Empty(t, detected)
	})
}

func TestLoadTOMLAppConfigWithBuilderNameAndArgs(t *testing.T) {
	const path = "./testdata/build-with-args.toml"

	p, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Equal(t, p.Build.Args, map[string]string{"A": "B", "C": "D"})
}

func TestLoadTOMLAppConfigWithEmptyService(t *testing.T) {
	const path = "./testdata/services-emptysection.toml"

	p, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Nil(t, p.Services)
}

func TestLoadTOMLAppConfigServicePorts(t *testing.T) {
	const path = "./testdata/services-ports.toml"

	p, err := LoadConfig(path)
	require.NoError(t, err)
	want := []Service{{
		Protocol:     "tcp",
		InternalPort: 8080,
		Ports: []fly.MachinePort{
			{
				Port: new(80),
				TLSOptions: &fly.TLSOptions{
					ALPN:     []string{"h2", "http/1.1"},
					Versions: []string{"TLSv1.2", "TLSv1.3"},
				},
				HTTPOptions: &fly.HTTPOptions{
					Compress: new(true),
					Response: &fly.HTTPResponseOptions{
						Headers: map[string]any{
							"fly-request-id": false,
							"fly-wasnt-here": "yes, it was",
							"multi-valued":   []any{"value1", "value2"},
						},
					},
				},
			},
			{
				Port:     new(82),
				Handlers: []string{"proxy_proto"},
				ProxyProtoOptions: &fly.ProxyProtoOptions{
					Version: "v2",
				},
			},
		},
	}}

	assert.Equal(t, want, p.Services)
}

func TestLoadTOMLAppConfigServiceMulti(t *testing.T) {
	const path = "./testdata/services-multi.toml"

	p, err := LoadConfig(path)
	require.NoError(t, err)
	want := []Service{
		{
			Protocol:     "tcp",
			InternalPort: 8081,
			Concurrency: &fly.MachineServiceConcurrency{
				Type:      "requests",
				HardLimit: 22,
				SoftLimit: 13,
			},
		},
		{
			Protocol:     "tcp",
			InternalPort: 9999,
			Concurrency: &fly.MachineServiceConcurrency{
				Type:      "connections",
				HardLimit: 10,
				SoftLimit: 8,
			},
		},
	}
	assert.Equal(t, want, p.Services)
}

func TestLoadTOMLAppConfigInvalidV2(t *testing.T) {
	const path = "./testdata/always-invalid-v2.toml"
	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Error(t, cfg.v2UnmarshalError)
	assert.Equal(t, &Config{
		configFilePath:   "./testdata/always-invalid-v2.toml",
		v2UnmarshalError: fmt.Errorf("Unknown type for service concurrency: int64"),
		AppName:          "unsupported-format",
	}, cfg)
}

func TestLoadTOMLAppConfigExperimental(t *testing.T) {
	const path = "./testdata/experimental-alt.toml"
	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Equal(t, &Config{
		configFilePath:   "./testdata/experimental-alt.toml",
		defaultGroupName: "app",
		AppName:          "foo",
		KillTimeout:      fly.MustParseDuration("3s"),
		Metrics: []*Metrics{{
			MachineMetrics: &fly.MachineMetrics{
				Path: "/foo",
				Port: 9000,
			},
		}},
		Experimental: &Experimental{
			Cmd:        []string{"cmd"},
			Entrypoint: []string{"entrypoint"},
			Exec:       []string{"exec"},
		},
	}, cfg)
}

func TestLoadTOMLAppConfigMountsArray(t *testing.T) {
	const path = "./testdata/mounts-array.toml"
	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Equal(t, &Config{
		configFilePath:   "./testdata/mounts-array.toml",
		defaultGroupName: "app",
		AppName:          "foo",
		Mounts: []Mount{{
			Source:      "pg_data",
			Destination: "/data",
		}},
	}, cfg)
}

func TestLoadTOMLAppConfigFormatQuirks(t *testing.T) {
	const path = "./testdata/format-quirks.toml"
	cfg, err := LoadConfig(path)
	require.NoError(t, err)

	assert.Equal(t, &Config{
		configFilePath:   "./testdata/format-quirks.toml",
		defaultGroupName: "app",
		AppName:          "foo",
		Compute: []*Compute{{
			Memory: "512",
		}},
		Mounts: []Mount{{
			Source:            "data",
			Destination:       "/data",
			InitialSize:       "200",
			SnapshotRetention: new(10),
		}},
	}, cfg)
}

func TestLoadTOMLAppConfigEnvList(t *testing.T) {
	const path = "./testdata/env-list.toml"
	cfg, err := LoadConfig(path)
	require.NoError(t, err)

	want := map[string]string{
		"FOO":  "BAR",
		"TWO":  "2",
		"TRUE": "true",
	}
	assert.Equal(t, want, cfg.Env)
}

func TestLoadTOMLAppConfigOldFormat(t *testing.T) {
	const path = "./testdata/old-format.toml"
	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Equal(t, &Config{
		configFilePath:   "./testdata/old-format.toml",
		defaultGroupName: "app",
		AppName:          "foo",
		Build: &Build{
			DockerBuildTarget: "thalayer",
		},
		Env: map[string]string{
			"FOO": "STRING",
			"BAR": "123",
		},
		Mounts: []Mount{{
			Source:      "data",
			Destination: "/data",
		}},
		Metrics: []*Metrics{{
			MachineMetrics: &fly.MachineMetrics{
				Port: 9999,
				Path: "/metrics",
			},
		}},
		Services: []Service{
			{
				InternalPort:     8080,
				AutoStopMachines: fly.Pointer(fly.MachineAutostopOff),
				Ports: []fly.MachinePort{
					{
						Port:     new(80),
						Handlers: []string{"http"},
					},
				},
				Concurrency: &fly.MachineServiceConcurrency{
					Type:      "requests",
					HardLimit: 23,
					SoftLimit: 12,
				},
				TCPChecks: []*ServiceTCPCheck{
					{
						Interval: fly.MustParseDuration("10s"),
						Timeout:  fly.MustParseDuration("2s"),
					},
					{
						Interval: fly.MustParseDuration("20s"),
						Timeout:  fly.MustParseDuration("3s"),
					},
				},
				HTTPChecks: []*ServiceHTTPCheck{
					{
						Interval: fly.MustParseDuration("30s"),
						Timeout:  fly.MustParseDuration("4s"),
						HTTPHeaders: map[string]string{
							"origin": "http://localhost:8000",
						},
					},
					{
						Interval: fly.MustParseDuration("20s"),
						Timeout:  fly.MustParseDuration("3s"),
						HTTPHeaders: map[string]string{
							"fly-healthcheck": "1",
							"metoo":           "true",
							"astring":         "string",
						},
					},
				},
			},
		},
	}, cfg)
}

func TestLoadTOMLAppConfigOldProcesses(t *testing.T) {
	const path = "./testdata/old-processes.toml"
	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Equal(t, &Config{
		configFilePath:   "./testdata/old-processes.toml",
		defaultGroupName: "app",
		Processes: map[string]string{
			"web":    "./web",
			"worker": "./worker",
		},
	}, cfg)
}

func TestLoadTOMLAppConfigOldChecksFormat(t *testing.T) {
	const path = "./testdata/old-pg-checks.toml"
	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Equal(t, &Config{
		configFilePath:   "./testdata/old-pg-checks.toml",
		defaultGroupName: "app",
		AppName:          "foo",
		Checks: map[string]*ToplevelCheck{
			"pg": {
				Port:     new(5500),
				Type:     new("http"),
				HTTPPath: new("/flycheck/pg"),
			},
		},
	}, cfg)
}

func TestLoadTOMLAppConfigReferenceFormat(t *testing.T) {
	const path = "./testdata/full-reference.toml"
	cfg, err := LoadConfig(path)
	require.NoError(t, err)

	assert.Equal(t, &Config{
		CacheDisks:       []CacheDisk{{Size: "1gb", Path: "/cache", Processes: []string{"web"}}},
		configFilePath:   "./testdata/full-reference.toml",
		defaultGroupName: "app",
		AppName:          "foo",
		KillSignal:       new("SIGTERM"),
		KillTimeout:      fly.MustParseDuration("3s"),
		SwapSizeMB:       new(512),
		PrimaryRegion:    "sea",
		ConsoleCommand:   "/bin/bash",
		HostDedicationID: "06031957",
		Compute: []*Compute{
			{
				Size:   "shared-cpu-1x",
				Memory: "8gb",
				MachineGuest: &fly.MachineGuest{
					CPUKind:          "performance",
					CPUs:             8,
					MemoryMB:         8192,
					GPUs:             2,
					GPUKind:          "a100-pcie-40gb",
					HostDedicationID: "isolated-xxx",
					KernelArgs:       []string{"quiet"},
				},
				Processes: []string{"app"},
			},
			{
				MachineGuest: &fly.MachineGuest{
					MemoryMB: 4096,
				},
			},
		},
		Experimental: &Experimental{
			Cmd:          []string{"cmd"},
			Entrypoint:   []string{"entrypoint"},
			Exec:         []string{"exec"},
			AutoRollback: true,
			EnableConsul: true,
			EnableEtcd:   true,
		},

		Restart: []Restart{
			{
				Policy:     "always",
				MaxRetries: 3,
				Processes:  []string{"web"},
			},
		},

		Build: &Build{
			Builder:           "dockerfile",
			Image:             "foo/fighter",
			Builtin:           "whatisthis",
			Dockerfile:        "Dockerfile",
			Ignorefile:        ".gitignore",
			DockerBuildTarget: "target",
			Buildpacks:        []string{"packme", "well"},
			Settings: map[string]any{
				"foo":   "bar",
				"other": float64(2),
			},

			Args: map[string]string{
				"param1": "value1",
				"param2": "value2",
			},
		},

		Deploy: &Deploy{
			Strategy:              "rolling-eyes",
			MaxUnavailable:        new(0.2),
			ReleaseCommand:        "release command",
			ReleaseCommandTimeout: fly.MustParseDuration("3m"),
			ReleaseCommandCompute: &Compute{
				Size:   "performance-2x",
				Memory: "8g",
			},
		},

		Env: map[string]string{
			"FOO": "BAR",
		},

		Metrics: []*Metrics{
			{
				MachineMetrics: &fly.MachineMetrics{
					Port: 9999,
					Path: "/metrics",
				},
			},
			{
				MachineMetrics: &fly.MachineMetrics{
					Port: 9998,
					Path: "/metrics",
				},
				Processes: []string{"web"},
			},
		},

		HTTPService: &HTTPService{
			InternalPort:       8080,
			ForceHTTPS:         true,
			AutoStartMachines:  new(false),
			AutoStopMachines:   fly.Pointer(fly.MachineAutostopOff),
			MinMachinesRunning: new(0),
			Concurrency: &fly.MachineServiceConcurrency{
				Type:      "donuts",
				HardLimit: 10,
				SoftLimit: 4,
			},
			TLSOptions: &fly.TLSOptions{
				ALPN:              []string{"h2", "http/1.1"},
				Versions:          []string{"TLSv1.2", "TLSv1.3"},
				DefaultSelfSigned: new(false),
			},
			HTTPOptions: &fly.HTTPOptions{
				Compress:    new(true),
				IdleTimeout: new(uint32(600)),
				Response: &fly.HTTPResponseOptions{
					Headers: map[string]any{
						"fly-request-id": false,
						"fly-wasnt-here": "yes, it was",
						"multi-valued":   []any{"value1", "value2"},
					},
				},
			},
			HTTPChecks: []*ServiceHTTPCheck{
				{
					Interval:          fly.MustParseDuration("81s"),
					Timeout:           fly.MustParseDuration("7s"),
					GracePeriod:       fly.MustParseDuration("2s"),
					HTTPMethod:        new("GET"),
					HTTPPath:          new("/"),
					HTTPProtocol:      new("https"),
					HTTPTLSSkipVerify: new(true),
					HTTPTLSServerName: new("sni2.com"),
					HTTPHeaders: map[string]string{
						"My-Custom-Header": "whatever",
					},
				},
			},
			MachineChecks: []*ServiceMachineCheck{
				{
					Command:     []string{"curl", "https://fly.io"},
					Entrypoint:  []string{"/bin/sh"},
					Image:       "curlimages/curl",
					KillSignal:  new("SIGKILL"),
					KillTimeout: fly.MustParseDuration("5s"),
				},
			},
		},

		MachineChecks: []*ServiceMachineCheck{
			{
				Command:     []string{"curl", "https://fly.io"},
				Entrypoint:  []string{"/bin/sh"},
				Image:       "curlimages/curl",
				KillSignal:  new("SIGKILL"),
				KillTimeout: fly.MustParseDuration("5s"),
			},
		},

		Statics: []Static{
			{
				GuestPath:     "/path/to/statics",
				UrlPrefix:     "/static-assets",
				TigrisBucket:  "example-bucket",
				IndexDocument: "index.html",
			},
		},

		Files: []File{
			{
				GuestPath: "/path/to/hello.txt",
				RawValue:  "aGVsbG8gd29ybGQK",
			},
			{
				GuestPath:  "/path/to/secret.txt",
				SecretName: "SUPER_SECRET",
			},
			{
				GuestPath: "/path/to/config.yaml",
				LocalPath: "/local/path/config.yaml",
				Processes: []string{"web"},
			},
		},

		Mounts: []Mount{{
			Source:             "data",
			Destination:        "/data",
			InitialSize:        "30gb",
			SnapshotRetention:  new(17),
			ScheduledSnapshots: new(true),
		}},

		Processes: map[string]string{
			"web":  "run web",
			"task": "task all day",
		},

		Checks: map[string]*ToplevelCheck{
			"status": {
				Port:              new(2020),
				Type:              new("http"),
				Interval:          fly.MustParseDuration("10s"),
				Timeout:           fly.MustParseDuration("2s"),
				GracePeriod:       fly.MustParseDuration("27s"),
				HTTPMethod:        new("GET"),
				HTTPPath:          new("/status"),
				HTTPProtocol:      new("https"),
				HTTPTLSSkipVerify: new(true),
				HTTPTLSServerName: new("sni3.com"),
				HTTPHeaders: map[string]string{
					"Content-Type":  "application/json",
					"Authorization": "super-duper-secret",
				},
			},
		},

		Services: []Service{
			{
				InternalPort:       8081,
				Protocol:           "tcp",
				Processes:          []string{"app"},
				AutoStartMachines:  new(false),
				AutoStopMachines:   fly.Pointer(fly.MachineAutostopOff),
				MinMachinesRunning: new(1),

				Concurrency: &fly.MachineServiceConcurrency{
					Type:      "requests",
					HardLimit: 22,
					SoftLimit: 13,
				},

				Ports: []fly.MachinePort{
					{
						Port:       new(80),
						StartPort:  new(100),
						EndPort:    new(200),
						Handlers:   []string{"https"},
						ForceHTTPS: true,
						HTTPOptions: &fly.HTTPOptions{
							IdleTimeout: new(uint32(600)),
						},
					},
				},

				TCPChecks: []*ServiceTCPCheck{
					{
						Interval:    fly.MustParseDuration("21s"),
						Timeout:     fly.MustParseDuration("4s"),
						GracePeriod: fly.MustParseDuration("1s"),
					},
				},

				HTTPChecks: []*ServiceHTTPCheck{
					{
						Interval:          fly.MustParseDuration("81s"),
						Timeout:           fly.MustParseDuration("7s"),
						GracePeriod:       fly.MustParseDuration("2s"),
						HTTPMethod:        new("GET"),
						HTTPPath:          new("/"),
						HTTPProtocol:      new("https"),
						HTTPTLSSkipVerify: new(true),
						HTTPTLSServerName: new("sni.com"),
						HTTPHeaders: map[string]string{
							"My-Custom-Header": "whatever",
						},
					},
					{
						Interval:   fly.MustParseDuration("33s"),
						Timeout:    fly.MustParseDuration("10s"),
						HTTPMethod: new("POST"),
						HTTPPath:   new("/check2"),
					},
				},
				MachineChecks: []*ServiceMachineCheck{
					{
						Command:     []string{"curl", "https://fly.io"},
						Entrypoint:  []string{"/bin/sh"},
						Image:       "curlimages/curl",
						KillSignal:  new("SIGKILL"),
						KillTimeout: fly.MustParseDuration("5s"),
					},
				},
			},
		},
	}, cfg)
}

func TestIsSameTOMLAppConfigReferenceFormat(t *testing.T) {
	const path = "./testdata/full-reference.toml"
	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	require.NoError(t, cfg.SetMachinesPlatform())

	flyToml := filepath.Join(t.TempDir(), "fly.toml")
	cfg.WriteToFile(flyToml)

	actual, err := LoadConfig(flyToml)
	require.NoError(t, err)
	require.NoError(t, actual.SetMachinesPlatform())

	cfg.configFilePath = ""
	actual.configFilePath = ""
	require.Equal(t, cfg, actual)
}

func TestIsSameJSONAppConfigReferenceFormat(t *testing.T) {
	const TOMLpath = "./testdata/full-reference.toml"
	TOMLcfg, err := LoadConfig(TOMLpath)
	require.NoError(t, err)

	JSONpath := filepath.Join(t.TempDir(), "full-reference.json")
	err = TOMLcfg.WriteToFile(JSONpath)
	require.NoError(t, err)

	JSONcfg, err := LoadConfig(JSONpath)
	require.NoError(t, err)

	TOMLcfg.configFilePath = ""
	JSONcfg.configFilePath = ""
	require.Equal(t, TOMLcfg, JSONcfg)
}

func TestIsSameYAMLAppConfigReferenceFormat(t *testing.T) {
	const TOMLpath = "./testdata/full-reference.toml"
	TOMLcfg, err := LoadConfig(TOMLpath)
	require.NoError(t, err)

	YAMLpath := filepath.Join(t.TempDir(), "full-reference.yaml")
	err = TOMLcfg.WriteToFile(YAMLpath)
	require.NoError(t, err)

	YAMLcfg, err := LoadConfig(YAMLpath)
	require.NoError(t, err)

	TOMLcfg.configFilePath = ""
	YAMLcfg.configFilePath = ""
	require.Equal(t, TOMLcfg, YAMLcfg)
}

func TestJSONPrettyPrint(t *testing.T) {
	const path = "./testdata/full-reference.toml"
	cfg, err := LoadConfig(path)
	require.NoError(t, err)

	JSONpath := filepath.Join(t.TempDir(), "full-reference.json")
	err = cfg.WriteToFile(JSONpath)
	require.NoError(t, err)

	buf, err := os.ReadFile(JSONpath)
	require.NoError(t, err)

	assert.Contains(t, string(buf), "{\n  \"app\": \"foo\",\n")
	assert.Contains(t, string(buf), ",\n\n  \"experimental\": {\n    \"cmd\": [\n")
	assert.Contains(t, string(buf), ",\n\n      \"processes\": [\n        \"web\"\n      ]\n    }\n  ]\n}\n")
}

func TestYAMLPrettyPrint(t *testing.T) {
	const path = "./testdata/full-reference.toml"
	cfg, err := LoadConfig(path)
	require.NoError(t, err)

	YAMLpath := filepath.Join(t.TempDir(), "full-reference.yaml")
	err = cfg.WriteToFile(YAMLpath)
	require.NoError(t, err)

	buf, err := os.ReadFile(YAMLpath)
	require.NoError(t, err)

	assert.Contains(t, string(buf), "\napp: foo\n")
	assert.Contains(t, string(buf), "\n\nexperimental:\n  cmd:\n    - cmd\n")
	assert.Contains(t, string(buf), "\n    processes:\n      - web\n")
}

func TestLoadYAMLAppConfigWithNonStringKeys(t *testing.T) {
	for _, tt := range []struct {
		name   string
		config string
	}{
		{"integer", "env:\n  1: one\n"},
		{"boolean", "env:\n  true: yes\n"},
		{"null", "env:\n  null: value\n"},
		{"colliding string", "env:\n  0x1: one\n  \"1\": another\n"},
		{"nested array", "services:\n  - ports:\n      - 1: one\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "fly.yaml")
			require.NoError(t, os.WriteFile(path, []byte("app: foo\n"+tt.config), 0o600))

			t.Run("LoadConfig", func(t *testing.T) {
				cfg, err := LoadConfig(path)
				require.ErrorContains(t, err, "keys must be strings")
				assert.Nil(t, cfg)
			})

			t.Run("LoadConfigAsMap", func(t *testing.T) {
				raw, err := LoadConfigAsMap(path)
				require.ErrorContains(t, err, "keys must be strings")
				assert.Nil(t, raw)
			})
		})
	}
}

func TestLoadYAMLAppConfigWithQuotedKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fly.yaml")
	require.NoError(t, os.WriteFile(path, []byte("app: foo\nenv:\n  \"1\": one\n  \"true\": yes\n"), 0o600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"1": "one", "true": "yes"}, cfg.Env)

	raw, err := LoadConfigAsMap(path)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"1": "one", "true": "yes"}, raw["env"])
}

func TestLoadYAMLAppConfigWithIntegerDurations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fly.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`app: foo
kill_timeout: 120
checks:
  status:
    type: tcp
    port: 8080
    interval: 15000
    timeout: 2000
    grace_period: 5000
`), 0o600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Equal(t, fly.MustParseDuration("120s"), cfg.KillTimeout)
	require.Contains(t, cfg.Checks, "status")
	assert.Equal(t, fly.MustParseDuration("15s"), cfg.Checks["status"].Interval)
	assert.Equal(t, fly.MustParseDuration("2s"), cfg.Checks["status"].Timeout)
	assert.Equal(t, fly.MustParseDuration("5s"), cfg.Checks["status"].GracePeriod)
}

func TestHTTPServiceCheckDurations(t *testing.T) {
	for format, input := range map[string]string{
		"toml": `[http_service]
internal_port = 8080
[[http_service.checks]]
interval = 15000
timeout = 2000
grace_period = 5000`,
		"json": `{"http_service":{"internal_port":8080,"checks":[{"interval":15000,"timeout":2000,"grace_period":5000}]}}`,
		"yaml": `http_service:
  internal_port: 8080
  checks:
    - interval: 15000
      timeout: 2000
      grace_period: 5000`,
	} {
		t.Run(format, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "fly."+format)
			require.NoError(t, os.WriteFile(path, []byte(input), 0o600))
			cfg, err := LoadConfig(path)
			require.NoError(t, err)
			err, info := cfg.Validate(t.Context())
			require.NoError(t, err, info)
			machine, err := cfg.ToMachineConfig("app", nil)
			require.NoError(t, err)
			require.Len(t, machine.Services, 1)
			require.Len(t, machine.Services[0].Checks, 1)
			check := machine.Services[0].Checks[0]
			assert.Equal(t, fly.MustParseDuration("15s"), check.Interval)
			assert.Equal(t, fly.MustParseDuration("2s"), check.Timeout)
			assert.Equal(t, fly.MustParseDuration("5s"), check.GracePeriod)
		})
	}
}

func TestHTTPServiceCheckDurationCompatibility(t *testing.T) {
	cfg, err := unmarshalTOML([]byte(`
[[http_service.checks]]
interval = 999999
timeout = 500
grace_period = 0
[[http_service.checks]]
interval = 15000000000
timeout = 1000000
grace_period = "15us"
`))
	require.NoError(t, err)
	require.NoError(t, cfg.SetMachinesPlatform())
	require.Len(t, cfg.HTTPService.HTTPChecks, 2)
	first, second := cfg.HTTPService.HTTPChecks[0], cfg.HTTPService.HTTPChecks[1]
	assert.Equal(t, fly.MustParseDuration("999999ms"), first.Interval)
	assert.Equal(t, fly.MustParseDuration("500ms"), first.Timeout)
	assert.Equal(t, fly.MustParseDuration("0s"), first.GracePeriod)
	assert.Equal(t, fly.MustParseDuration("15s"), second.Interval)
	assert.Equal(t, fly.MustParseDuration("1ms"), second.Timeout)
	assert.Equal(t, fly.MustParseDuration("15us"), second.GracePeriod)
}

func TestInvalidHTTPServiceChecks(t *testing.T) {
	for _, check := range []string{`null`, `{"timeout":true}`, `{"interval":""}`} {
		cfg, err := unmarshalJSON([]byte(`{"http_service":{"checks":[` + check + `]}}`))
		require.NoError(t, err)
		require.Error(t, cfg.SetMachinesPlatform(), check)
	}
}

func TestNormalizeNestedYAMLMaps(t *testing.T) {
	input := map[any]any{
		"items": []any{map[any]any{"name": "worker", "enabled": true}},
		"empty": map[any]any{},
	}
	got, err := stringifyYAMLMapKeys(input)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"items": []any{map[string]any{"name": "worker", "enabled": true}},
		"empty": map[string]any{},
	}, got)

	for _, input := range []any{
		map[any]any{"nested": map[any]any{1: "invalid"}},
		map[string]any{"nested": map[any]any{true: "invalid"}},
		[]any{map[any]any{nil: "invalid"}},
	} {
		got, err := stringifyYAMLMapKeys(input)
		require.ErrorContains(t, err, "keys must be strings")
		assert.Nil(t, got)
	}
}

func TestCacheDiskSizeUnits(t *testing.T) {
	for _, tc := range []struct {
		name    string
		size    string
		wantMB  uint64
		wantErr string
	}{
		{name: "bare number", size: "1024", wantErr: "explicit unit"},
		{name: "unitless string", size: `"1024"`, wantErr: "explicit unit"},
		{name: "MiB", size: `"512mib"`, wantMB: 512},
		{name: "GiB", size: `"1gib"`, wantMB: 1024},
		{name: "CLI compatible gb", size: `"1gb"`, wantMB: 1024},
		{name: "fractional GiB", size: `"1.5gib"`, wantMB: 1536},
		{name: "large disk", size: `"50gib"`, wantMB: 51200},
		{name: "server validates limit", size: `"51gib"`, wantMB: 52224},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := unmarshalTOML([]byte(fmt.Sprintf("[[cache_disk]]\nsize = %s\npath = \"/cache\"\n", tc.size)))
			require.NoError(t, err)
			if cfg.v2UnmarshalError != nil {
				require.NotEmpty(t, tc.wantErr)
				require.ErrorContains(t, cfg.v2UnmarshalError, tc.wantErr)
				return
			}
			machine, err := cfg.ToMachineConfig("app", nil)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantMB, machine.CacheDrive.SizeMB)
		})
	}
}

func TestLoadConfigKeepsLargeNumbersInStrings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fly.json")
	require.NoError(t, os.WriteFile(path, []byte(`{
  "env": {"MAX_UPLOAD_BYTES": 10485760, "LIMIT": 1000000, "RATIO": 0.5},
  "services": [{"internal_port": 8080, "http_checks": [{"headers": {"X-Max-Bytes": 10485760}}]}]
}`), 0o600))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	require.NoError(t, cfg.v2UnmarshalError)
	assert.Equal(t, map[string]string{"MAX_UPLOAD_BYTES": "10485760", "LIMIT": "1000000", "RATIO": "0.5"}, cfg.Env)
	assert.Equal(t, map[string]string{"X-Max-Bytes": "10485760"}, cfg.Services[0].HTTPChecks[0].HTTPHeaders)
}
