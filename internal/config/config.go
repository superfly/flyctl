package config

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/spf13/pflag"

	"github.com/superfly/fly-go/tokens"
	"github.com/superfly/flyctl/internal/env"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flag/flagnames"
)

const (
	// FileName denotes the name of the config file.
	FileName = "config.yml"

	apiBaseURLEnvKey              = "FLY_API_BASE_URL"
	flapsBaseURLEnvKey            = "FLY_FLAPS_BASE_URL"
	metricsBaseURLEnvKey          = "FLY_METRICS_BASE_URL"
	pagesBaseURLEnvKey            = "FLY_PAGES_BASE_URL"
	syntheticsBaseURLEnvKey       = "FLY_SYNTHETICS_BASE_URL"
	AccessTokenEnvKey             = "FLY_ACCESS_TOKEN"
	InternalAccessTokenFileEnvKey = "FLYCTL_INTERNAL_ACCESS_TOKEN_FILE"
	InternalAccessTokenFilePrefix = "flyctl-access-token-"
	AccessTokenFileKey            = "access_token"
	MetricsTokenEnvKey            = "FLY_METRICS_TOKEN"
	MetricsTokenFileKey           = "metrics_token"
	SendMetricsEnvKey             = "FLY_SEND_METRICS"
	SyntheticsAgentEnvKey         = "FLY_SYNTHETICS_AGENT"
	SendMetricsFileKey            = "send_metrics"
	SyntheticsAgentFileKey        = "synthetics_agent"
	AutoUpdateFileKey             = "auto_update"
	AppSecretsMinverFileKey       = "app_secrets_minvers"
	WireGuardStateFileKey         = "wire_guard_state"
	WireGuardWebsocketsFileKey    = "wire_guard_websockets"
	WireGuardTokenModeFileKey     = "wire_guard_token_mode"
	LastLoginFileKey              = "last_login"
	APITokenEnvKey                = "FLY_API_TOKEN"
	orgEnvKey                     = "FLY_ORG"
	registryHostEnvKey            = "FLY_REGISTRY_HOST"
	organizationEnvKey            = "FLY_ORGANIZATION"
	regionEnvKey                  = "FLY_REGION"
	verboseOutputEnvKey           = "FLY_VERBOSE"
	jsonOutputEnvKey              = "FLY_JSON"
	logGQLEnvKey                  = "FLY_LOG_GQL_ERRORS"
	localOnlyEnvKey               = "FLY_LOCAL_ONLY"

	defaultAPIBaseURL        = "https://api.fly.io"
	defaultFlapsBaseURL      = "https://api.machines.dev"
	defaultRegistryHost      = "registry.fly.io"
	defaultMetricsBaseURL    = "https://flyctl-metrics.fly.dev"
	defaultPagesBaseURL      = "https://flypages-api.fly.dev"
	defaultSyntheticsBaseURL = "https://flynthetics.fly.dev"
)

// Config wraps the functionality of the configuration file.
//
// Instances of Config are safe for concurrent use.
type Config struct {
	mu sync.RWMutex
	// accessTokenFromFile records that a parent flyctl process supplied the
	// token for this invocation, rather than loading a saved login.
	accessTokenFromFile bool
	// accessTokenSource is fixed at load time. It never contains a token or file path.
	accessTokenSource string

	// APIBaseURL denotes the base URL of the API.
	APIBaseURL string

	// FlapsBaseURL denotes base URL for FLAPS (also known as the Machines API).
	FlapsBaseURL string

	// MetricsBaseURL denotes the base URL of the metrics API.
	MetricsBaseURL string

	// PagesBaseURL denotes the base URL of the Fly Pages API.
	PagesBaseURL string

	// SyntheticsBaseURL denotes the base URL of the synthetics API.
	SyntheticsBaseURL string

	// RegistryHost denotes the docker registry host.
	RegistryHost string

	// VerboseOutput denotes whether the user wants the output to be verbose.
	VerboseOutput bool

	// JSONOutput denotes whether the user wants the output to be JSON.
	JSONOutput bool

	// LogGQLErrors denotes whether the user wants the log GraphQL errors.
	LogGQLErrors bool

	// SendMetrics denotes whether the user wants to send metrics.
	SendMetrics bool

	// SyntheticsAgent denotes whether the user wants to run the synthetics monitoring agent.
	SyntheticsAgent bool

	// AutoUpdate denotes whether the user wants to automatically update flyctl.
	AutoUpdate bool

	// Organization denotes the organizational slug the user has selected.
	Organization string

	// Region denotes the region slug the user has selected.
	Region string

	// LocalOnly denotes whether the user wants only local operations.
	LocalOnly bool

	// DisableManagedBuilders will make docker daemon type never be managed
	DisableManagedBuilders bool

	// Tokens is the user's authentication token(s). They are used differently
	// depending on where they need to be sent.
	Tokens *tokens.Tokens

	// MetricsToken denotes the user's metrics token.
	MetricsToken string

	// LastLogin denotes the timestamp of the last successful login.
	LastLogin time.Time
}

func Load(ctx context.Context, path string) (*Config, error) {
	cfg := &Config{
		APIBaseURL:        defaultAPIBaseURL,
		FlapsBaseURL:      defaultFlapsBaseURL,
		RegistryHost:      defaultRegistryHost,
		MetricsBaseURL:    defaultMetricsBaseURL,
		PagesBaseURL:      defaultPagesBaseURL,
		SyntheticsBaseURL: defaultSyntheticsBaseURL,
		Tokens:            new(tokens.Tokens),
	}

	// Apply config from the config file, if it exists
	if err := cfg.applyFile(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}

	// Apply config from the environment, overriding anything from the file
	cfg.applyEnv()

	// Apply a one-shot token handed off by a parent flyctl process. This must
	// override the ordinary environment, just as the --access-token flag did
	// before the handoff moved out of process arguments.
	if err := cfg.applyAccessTokenFile(); err != nil {
		return nil, err
	}

	// Finally, apply command line options, overriding any previous setting
	cfg.applyFlags(flagctx.FromContext(ctx))

	return cfg, nil
}

// applyAccessTokenFile consumes a token file created for this process. Clear
// the environment entry before returning so long-running flyctl processes do
// not pass a stale handoff to descendants.
func (cfg *Config) applyAccessTokenFile() error {
	path, ok := os.LookupEnv(InternalAccessTokenFileEnvKey)
	if !ok {
		return nil
	}
	if err := os.Unsetenv(InternalAccessTokenFileEnvKey); err != nil {
		return err
	}
	if path == "" {
		return nil
	}

	if err := validateInternalAccessTokenFile(path); err != nil {
		return err
	}

	token, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	cfg.Tokens = tokens.Parse(string(token))
	cfg.accessTokenFromFile = true
	cfg.accessTokenSource = "token file"

	return nil
}

func validateInternalAccessTokenFile(path string) error {
	tempDir, err := filepath.Abs(os.TempDir())
	if err != nil {
		return err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return err
	}
	if filepath.Dir(path) != tempDir || !strings.HasPrefix(filepath.Base(path), InternalAccessTokenFilePrefix) {
		return fmt.Errorf("invalid internal access-token handoff path %q", path)
	}

	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("internal access-token handoff %q is not a regular file", path)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		return fmt.Errorf("internal access-token handoff %q has permissions %04o, want 0600", path, info.Mode().Perm())
	}

	return nil
}

// AccessTokenFromFile reports whether this invocation consumed the internal
// one-shot token handoff used for flyctl child processes.
func (cfg *Config) AccessTokenFromFile() bool {
	cfg.mu.RLock()
	defer cfg.mu.RUnlock()

	return cfg.accessTokenFromFile
}

// applyEnv sets the properties of cfg which may be set via environment
// variables to the values these variables contain.
//
// applyEnv does not change the dirty state of config.
func (cfg *Config) applyEnv() {
	cfg.mu.Lock()
	defer cfg.mu.Unlock()

	// An explicitly empty FLY_ACCESS_TOKEN masks FLY_API_TOKEN.
	key := AccessTokenEnvKey
	token, ok := os.LookupEnv(key)
	if !ok {
		key, token = APITokenEnvKey, os.Getenv(APITokenEnvKey)
	}
	if token != "" {
		cfg.Tokens = tokens.Parse(token)
		cfg.accessTokenSource = key
	}

	cfg.VerboseOutput = env.IsTruthy(verboseOutputEnvKey) || cfg.VerboseOutput
	cfg.JSONOutput = env.IsTruthy(jsonOutputEnvKey) || cfg.JSONOutput
	cfg.LogGQLErrors = env.IsTruthy(logGQLEnvKey) || cfg.LogGQLErrors
	cfg.LocalOnly = env.IsTruthy(localOnlyEnvKey) || cfg.LocalOnly

	cfg.Organization = env.FirstOrDefault(cfg.Organization,
		orgEnvKey, organizationEnvKey)
	cfg.Region = env.FirstOrDefault(cfg.Region, regionEnvKey)
	cfg.RegistryHost = env.FirstOrDefault(cfg.RegistryHost, registryHostEnvKey)
	cfg.APIBaseURL = env.FirstOrDefault(cfg.APIBaseURL, apiBaseURLEnvKey)
	cfg.FlapsBaseURL = env.FirstOrDefault(cfg.FlapsBaseURL, flapsBaseURLEnvKey)
	cfg.MetricsBaseURL = env.FirstOrDefault(cfg.MetricsBaseURL, metricsBaseURLEnvKey)
	cfg.PagesBaseURL = env.FirstOrDefault(cfg.PagesBaseURL, pagesBaseURLEnvKey)
	cfg.MetricsToken = env.FirstOrDefault(cfg.MetricsToken, MetricsTokenEnvKey, AccessTokenEnvKey, APITokenEnvKey)
	if env.FirstOrDefault("", SendMetricsEnvKey) != "" {
		cfg.SendMetrics = env.IsTruthy(SendMetricsEnvKey)
	}
	if env.FirstOrDefault("", SyntheticsAgentEnvKey) != "" {
		cfg.SyntheticsAgent = env.IsTruthy(SyntheticsAgentEnvKey)
	}
	cfg.SyntheticsBaseURL = env.FirstOrDefault(cfg.SyntheticsBaseURL, syntheticsBaseURLEnvKey)
}

// applyFile sets the properties of cfg which may be set via configuration file
// to the values the file at the given path contains.
func (cfg *Config) applyFile(path string) (err error) {
	cfg.mu.Lock()
	defer cfg.mu.Unlock()

	var w struct {
		AccessToken            string    `yaml:"access_token"`
		MetricsToken           string    `yaml:"metrics_token"`
		SendMetrics            bool      `yaml:"send_metrics"`
		AutoUpdate             bool      `yaml:"auto_update"`
		SyntheticsAgent        bool      `yaml:"synthetics_agent"`
		DisableManagedBuilders bool      `yaml:"disable_managed_builders"`
		LastLogin              time.Time `yaml:"last_login"`
	}
	w.SendMetrics = true
	w.AutoUpdate = true
	w.SyntheticsAgent = true
	w.DisableManagedBuilders = false

	if err = unmarshal(path, &w); err == nil {
		cfg.Tokens = tokens.ParseFromFile(w.AccessToken, path)
		if w.AccessToken != "" {
			cfg.accessTokenSource = "saved login"
		}
		cfg.MetricsToken = w.MetricsToken
		cfg.SendMetrics = w.SendMetrics
		cfg.AutoUpdate = w.AutoUpdate
		cfg.SyntheticsAgent = w.SyntheticsAgent
		cfg.DisableManagedBuilders = w.DisableManagedBuilders
		cfg.LastLogin = w.LastLogin
	}

	return
}

// applyFlags sets the properties of cfg which may be set via command line flags
// to the values the flags of the given FlagSet may contain.
func (cfg *Config) applyFlags(fs *pflag.FlagSet) {
	cfg.mu.Lock()
	defer cfg.mu.Unlock()

	applyStringFlags(fs, map[string]*string{
		flagnames.Org:    &cfg.Organization,
		flagnames.Region: &cfg.Region,
	})

	applyBoolFlags(fs, map[string]*bool{
		flagnames.Verbose:    &cfg.VerboseOutput,
		flagnames.JSONOutput: &cfg.JSONOutput,
		flagnames.LocalOnly:  &cfg.LocalOnly,
	})

	if fs.Changed(flagnames.AccessToken) {
		if v, err := fs.GetString(flagnames.AccessToken); err != nil {
			panic(err)
		} else {
			cfg.Tokens = tokens.Parse(v)
			cfg.accessTokenSource = "--access-token"
		}
	}
}

func (cfg *Config) MetricsBaseURLIsProduction() bool {
	return cfg.MetricsBaseURL == defaultMetricsBaseURL
}

func (cfg *Config) SyntheticsBaseURLIsProduction() bool {
	return cfg.SyntheticsBaseURL == defaultSyntheticsBaseURL
}

func applyStringFlags(fs *pflag.FlagSet, flags map[string]*string) {
	for name, dst := range flags {
		if !fs.Changed(name) {
			continue
		}

		if v, err := fs.GetString(name); err != nil {
			panic(err)
		} else {
			*dst = v
		}
	}
}

func applyBoolFlags(fs *pflag.FlagSet, flags map[string]*bool) {
	for name, dst := range flags {
		if !fs.Changed(name) {
			continue
		}

		if v, err := fs.GetBool(name); err != nil {
			panic(err)
		} else {
			*dst = v
		}
	}
}
