package appconfig

import (
	"context"
	"os"
	"testing"

	getsentry "github.com/getsentry/sentry-go"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/cmdutil/preparers"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/logger"
)

func TestConfigValidateRedactsMalformedDockerfileURL(t *testing.T) {
	dockerfileURL := "https://" + "user:pass@" + "example.com/%zz?token=secret#fragment"
	cfg := &Config{Build: &Build{
		Builder:    "example.com/builder",
		Dockerfile: dockerfileURL,
	}}

	var captured *getsentry.Event
	client, err := getsentry.NewClient(getsentry.ClientOptions{
		BeforeSend: func(event *getsentry.Event, _ *getsentry.EventHint) *getsentry.Event {
			captured = event

			return nil
		},
	})
	require.NoError(t, err)
	hub := getsentry.CurrentHub()
	previousClient := hub.Client()
	hub.BindClient(client)
	t.Cleanup(func() { hub.BindClient(previousClient) })

	err, output := cfg.Validate(context.Background())

	require.NoError(t, err)
	assert.Contains(t, output, `the "invalid URL" dockerfile`)
	assert.NotContains(t, output, "user:pass@")
	assert.NotContains(t, output, "token=secret")
	assert.NotContains(t, output, "#fragment")
	require.NotNil(t, captured)
	require.NotEmpty(t, captured.Exception)
	assert.Contains(t, captured.Exception[0].Value, "invalid URL")
	assert.NotContains(t, captured.Exception[0].Value, "user:pass@")
	assert.NotContains(t, captured.Exception[0].Value, "token=secret")
	assert.NotContains(t, captured.Exception[0].Value, "#fragment")
}

func _getValidationContext(t *testing.T) context.Context {
	ctx := logger.NewContext(context.Background(), logger.New(os.Stderr, logger.Info, false))
	ctx = flag.NewContext(ctx, &pflag.FlagSet{})
	ctx, err := preparers.DetermineConfigDir(ctx)
	require.NoError(t, err)
	ctx, err = preparers.LoadConfig(ctx)
	require.NoError(t, err)
	ctx, err = preparers.InitClient(ctx)
	require.NoError(t, err)

	return ctx
}

func TestValidateMachineConversionReportsGuestError(t *testing.T) {
	cfg := &Config{
		Compute: []*Compute{{Memory: "not-a-size"}},
	}

	extra, err := cfg.validateMachineConversion(t.Context())

	require.ErrorIs(t, err, ErrInvalidApplicationConfig)
	require.Contains(t, extra, "process group 'app'")
	require.Contains(t, extra, "not-a-size")
}

func TestValidateMountProcesses(t *testing.T) {
	cfg := NewConfig()
	cfg.Processes = map[string]string{"worker": "run", "web": "serve"}
	cfg.Mounts = []Mount{{Source: "data", Destination: "/data", Processes: []string{"workre"}}}

	for _, groups := range [][]string{nil, {"worker"}} {
		err, info := cfg.ValidateGroups(t.Context(), groups)
		require.Error(t, err)
		require.Contains(t, info, "workre")
		require.Contains(t, info, "data")

		err, info = cfg.WithoutLocalSources().ValidateGroups(t.Context(), groups)
		require.NoError(t, err, info)
	}

	for _, processes := range [][]string{nil, {""}, {"web", "worker"}} {
		cfg.Mounts[0].Processes = processes
		err, info := cfg.Validate(t.Context())
		require.NoError(t, err, info)
	}
}

func TestConfig_ValidateGroups(t *testing.T) {
	cfg, err := LoadConfig("./testdata/validate-groups.toml")
	require.NoError(t, err)
	require.NoError(t, cfg.SetMachinesPlatform())
	cfg.Deploy = &Deploy{Strategy: "canary"}

	ctx := _getValidationContext(t)
	err, x := cfg.Validate(ctx)
	require.Error(t, err, x)
	require.Contains(t, x, "error canary deployment strategy is not supported when using mounted volumes")

	err, x = cfg.ValidateGroups(ctx, []string{"app"})
	require.Error(t, err, x)

	err, x = cfg.ValidateGroups(ctx, []string{"foo"})
	require.NoErrorf(t, err, x)
}

func TestConfig_ValidateMounts(t *testing.T) {
	cfg, err := LoadConfig("./testdata/validate-mounts.toml")
	require.NoError(t, err)
	require.NoError(t, cfg.SetMachinesPlatform())

	ctx := _getValidationContext(t)
	err, x := cfg.Validate(ctx)
	require.Error(t, err, x)
	require.Contains(t, x, "has an initial_size '15Mb' value which is smaller than 1GB")

	err, x = cfg.ValidateGroups(ctx, []string{"app"})
	require.Error(t, err, x)
	require.Contains(t, x, "group 'app' has more than one [[mounts]] section defined")
}

func TestValidateOneMountPerProcessGroup(t *testing.T) {
	cfg := NewConfig()
	cfg.Mounts = []Mount{
		{Source: "data", Destination: "/data"},
		{Source: "logs", Destination: "/logs"},
	}
	err, info := cfg.Validate(t.Context())
	require.Error(t, err)
	require.Contains(t, info, "group 'app' has more than one [[mounts]]")

	cfg.Processes = map[string]string{"web": "serve", "worker": "run"}
	cfg.Mounts[0].Processes = []string{"web", "worker"}
	cfg.Mounts[1].Processes = []string{"worker"}
	err, info = cfg.Validate(t.Context())
	require.Error(t, err)
	require.Contains(t, info, "group 'worker' has more than one [[mounts]]")
	err, info = cfg.ValidateGroups(t.Context(), []string{"web"})
	require.NoError(t, err, info)
	err, info = cfg.WithoutLocalSources().Validate(t.Context())
	require.NoError(t, err, info)

	cfg.Mounts[0].Processes = []string{"web"}
	err, info = cfg.Validate(t.Context())
	require.NoError(t, err, info)
}

func TestConfigValidateMountDestination(t *testing.T) {
	cfg := NewConfig()
	cfg.Mounts = []Mount{{Source: "data", Destination: "/data"}}
	info, err := cfg.validateMounts()
	require.NoError(t, err)
	require.Empty(t, info)

	cfg.Mounts = []Mount{{Source: "data"}}
	info, err = cfg.validateMounts()
	require.ErrorIs(t, err, ErrInvalidApplicationConfig)
	require.Contains(t, info, "mount 'data' has no destination")

	restart := cfg.WithoutLocalSources()
	err, info = restart.ValidateGroups(t.Context(), []string{"app"})
	require.NoError(t, err, info)
	require.Equal(t, []Mount{{Source: "data"}}, cfg.Mounts)
	require.Equal(t, cfg.Mounts, restart.Mounts)
}

func TestValidateMountSource(t *testing.T) {
	cfg := NewConfig()
	for _, source := range []string{"", "  "} {
		cfg.Mounts = []Mount{{Source: source, Destination: "/data"}}
		for _, groups := range [][]string{nil, {"app"}} {
			err, info := cfg.ValidateGroups(t.Context(), groups)
			require.Error(t, err)
			require.Contains(t, info, "has no source")
			require.Contains(t, info, "/data")

			err, info = cfg.WithoutLocalSources().ValidateGroups(t.Context(), groups)
			require.NoError(t, err, info)
		}
	}

	cfg.Mounts[0].Source = "data"
	err, info := cfg.Validate(t.Context())
	require.NoError(t, err, info)
}

func TestStoredMountStillValidatesSizeAndRetention(t *testing.T) {
	cfg := NewConfig()
	cfg.Mounts = []Mount{{Source: "data", InitialSize: "bogus", SnapshotRetention: new(61)}}

	err, info := cfg.WithoutLocalSources().Validate(t.Context())
	require.Error(t, err)
	require.Contains(t, info, "initial_size")
	require.Contains(t, info, "snapshot_retention")
	require.NotContains(t, info, "has no destination")
}

func TestConfigValidateServiceChecksWithoutPort(t *testing.T) {
	const (
		warning   = "defines health checks but has no internal_port"
		placement = "[[services.http_checks]] does not inherit the port from [http_service]"
	)
	for _, tc := range []struct {
		name, body        string
		warn, suggestHTTP bool
	}{
		{"mixed sections", `[http_service]
internal_port = 3000
[[services.http_checks]]
path = "/ready"`, true, true},
		{"standalone HTTP", `[[services.http_checks]]
path = "/ready"`, true, false},
		{"TCP", `[http_service]
internal_port = 8080
[[services.tcp_checks]]
interval = "30s"`, true, false},
		{"shorthand", `[http_service]
internal_port = 8080
[[http_service.checks]]
path = "/ready"`, false, false},
		{"explicit public port", `[[services]]
[[services.ports]]
port = 80
[[services.http_checks]]
path = "/ready"`, false, false},
		{"separate service", `[http_service]
internal_port = 8080
[[services]]
internal_port = 8081
[[services.http_checks]]
path = "/ready"`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			require.NoError(t, os.WriteFile("fly.toml", []byte(tc.body), 0o600))
			cfg, err := LoadConfig("fly.toml")
			require.NoError(t, err)
			err, output := cfg.Validate(context.Background())
			require.NoError(t, err, output)
			if tc.warn {
				require.Contains(t, output, warning)
				require.NotContains(t, output, "Service must expose at least one port")
			} else {
				require.NotContains(t, output, warning)
			}
			if tc.suggestHTTP {
				require.Contains(t, output, placement)
				require.Contains(t, output, "use [[http_service.checks]]")
			} else {
				require.NotContains(t, output, placement)
			}
		})
	}
}

func TestConfig_ValidateServices(t *testing.T) {
	cfg, err := LoadConfig("./testdata/validate-services.toml")
	require.NoError(t, err)
	require.NoError(t, cfg.SetMachinesPlatform())

	ctx := _getValidationContext(t)
	err, x := cfg.Validate(ctx)
	require.Error(t, err, x)
	require.Contains(t, x, "Service has no processes set")
	require.Contains(t, x, "Service must expose at least one port")

	err, x = cfg.ValidateGroups(ctx, []string{"success"})
	require.NoErrorf(t, err, x)
}

func TestConfig_ValidateServicesOneProcessGroup(t *testing.T) {
	cfg, err := LoadConfig("./testdata/validate-services-one-group.toml")
	require.NoError(t, err)
	require.NoError(t, cfg.SetMachinesPlatform())

	err, x := cfg.Validate(_getValidationContext(t))
	require.NoErrorf(t, err, x)

	mConfig, err := cfg.ToMachineConfig("web", nil)
	require.NoError(t, err)
	require.Len(t, mConfig.Services, 2)
	assert.Equal(t, 8080, mConfig.Services[0].InternalPort)
	assert.Equal(t, 9000, mConfig.Services[1].InternalPort)
}

func TestConfig_ValidateServicesTwoProcessGroups(t *testing.T) {
	cfg, err := LoadConfig("./testdata/validate-services-two-groups.toml")
	require.NoError(t, err)
	require.NoError(t, cfg.SetMachinesPlatform())

	err, x := cfg.Validate(_getValidationContext(t))
	require.Error(t, err, x)
	require.Contains(t, x, "Service has no processes set but app has 2 processes defined")
}

func TestCacheDiskValidation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		disks []CacheDisk
		want  string
	}{
		{"missing size", []CacheDisk{{Path: "/cache"}}, "cache_disk.size"},
		{"zero size", []CacheDisk{{Size: "0mib", Path: "/cache"}}, "cache_disk.size must be greater than zero"},
		{"negative size", []CacheDisk{{Size: "-1mib", Path: "/cache"}}, "invalid cache_disk.size"},
		{"unitless size", []CacheDisk{{Size: "1024", Path: "/cache"}}, "requires an explicit unit"},
		{"fractional unitless size", []CacheDisk{{Size: "1.5", Path: "/cache"}}, "requires an explicit unit"},
		{"invalid size", []CacheDisk{{Size: "invalid", Path: "/cache"}}, "invalid cache_disk.size"},
		{"missing path", []CacheDisk{{Size: "1024mib"}}, "path is required"},
		{"overlap", []CacheDisk{{Size: "1024mib", Path: "/a"}, {Size: "1024mib", Path: "/b", Processes: []string{"app"}}}, `process group "app" has more than one [[cache_disk]] entry; only one cache disk is allowed per Machine`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := NewConfig()
			cfg.CacheDisks = tc.disks
			_, err := cfg.ToMachineConfig("app", nil)
			require.ErrorContains(t, err, tc.want)
		})
	}
	cfg := NewConfig()
	cfg.CacheDisks = []CacheDisk{{Size: "1024mib", Path: "/cache", Processes: []string{"missing"}}}
	info, err := cfg.validateCacheDisks()
	require.Error(t, err)
	require.Contains(t, info, "unknown process group")
	// Limits and path rules belong to the server, including future changes.
	cfg.CacheDisks = []CacheDisk{{Size: "1mib", Path: "/cache"}}
	_, err = cfg.ToMachineConfig("app", nil)
	require.NoError(t, err)
	cfg.CacheDisks[0].Size = "100000mib"
	_, err = cfg.ToMachineConfig("app", nil)
	require.NoError(t, err)
}

func TestValidateComputeMemoryWarnsWhenMemoryAndMemoryMBDiffer(t *testing.T) {
	for _, tc := range []struct {
		name    string
		compute *Compute
		warn    bool
	}{
		{
			"both set and different",
			&Compute{Memory: "1gb", MachineGuest: &fly.MachineGuest{MemoryMB: 512}},
			true,
		},
		{
			"both set and equal",
			&Compute{Memory: "512mb", MachineGuest: &fly.MachineGuest{MemoryMB: 512}},
			false,
		},
		{
			"memory only",
			&Compute{Memory: "1gb"},
			false,
		},
		{
			"memory_mb only",
			&Compute{MachineGuest: &fly.MachineGuest{MemoryMB: 512}},
			false,
		},
		{
			"unparsable memory is left to machine conversion",
			&Compute{Memory: "not-a-size", MachineGuest: &fly.MachineGuest{MemoryMB: 512}},
			false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{Compute: []*Compute{tc.compute}}

			info, err := cfg.validateComputeMemory()

			require.NoError(t, err)
			if tc.warn {
				require.Contains(t, info, "memory_mb takes precedence")
				require.Contains(t, info, "memory_mb = 512")
			} else {
				require.Empty(t, info)
			}
		})
	}
}

func TestValidateComputeMemoryWarningDoesNotFailValidation(t *testing.T) {
	cfg := &Config{Compute: []*Compute{
		{Memory: "1gb", MachineGuest: &fly.MachineGuest{MemoryMB: 512}},
	}}

	err, info := cfg.Validate(context.Background())

	require.NoError(t, err)
	require.Contains(t, info, "memory_mb takes precedence")
	require.Contains(t, info, "Configuration is valid")
}
