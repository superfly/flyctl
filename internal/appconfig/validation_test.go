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

func TestConfigValidateServiceChecksHavePort(t *testing.T) {
	newConfig := func() *Config {
		return &Config{
			HTTPService: &HTTPService{InternalPort: 8080},
			Services: []Service{{
				HTTPChecks: []*ServiceHTTPCheck{{}},
			}},
		}
	}

	// A service that only carries health checks and has no port of its own is
	// the shape produced by mixing [[services.http_checks]] into a config that
	// already has [http_service]. Validation must reject it instead of silently
	// producing a broken machine service.
	cfg := newConfig()
	err, output := cfg.Validate(context.Background())
	require.Error(t, err, output)
	require.Contains(t, output, "defines health checks but has no internal_port or ports")

	// A service with its own internal_port is fine.
	cfg = newConfig()
	cfg.Services[0].InternalPort = 8081
	err, output = cfg.Validate(context.Background())
	require.NoError(t, err, output)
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
