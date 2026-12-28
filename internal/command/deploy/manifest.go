package deploy

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/sentry"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/iostreams"
)

type DeployManifest struct {
	AppName               string
	DetectedComposeFile   string                    `json:"detected_compose_file,omitempty"`
	StoredRelease         bool                      `json:"stored_release,omitempty"`
	Config                *appconfig.Config         `json:"config"`
	DeploymentImage       string                    `json:"deployment_image,omitempty"`
	ImagePin              string                    `json:"image_pin,omitempty"`
	ExplicitPin           bool                      `json:"explicit_pin,omitempty"`
	Strategy              string                    `json:"strategy,omitempty"`
	EnvFromFlags          []string                  `json:"env_from_flags,omitempty"`
	PrimaryRegionFlag     string                    `json:"primary_region_flag,omitempty"`
	SkipSmokeChecks       bool                      `json:"skip_smoke_checks,omitempty"`
	SkipHealthChecks      bool                      `json:"skip_health_checks,omitempty"`
	SkipDNSChecks         bool                      `json:"skip_dns_checks,omitempty"`
	SkipReleaseCommand    bool                      `json:"skip_release_command,omitempty"`
	MaxUnavailable        *float64                  `json:"max_unavailable,omitempty"`
	RestartOnly           bool                      `json:"restart_only,omitempty"`
	WaitTimeout           *time.Duration            `json:"wait_timeout,omitempty"`
	BluegreenProxyWait    *time.Duration            `json:"bluegreen_proxy_wait,omitempty"`
	StopSignal            string                    `json:"stop_signal,omitempty"`
	LeaseTimeout          *time.Duration            `json:"lease_timeout,omitempty"`
	ReleaseCmdTimeout     *time.Duration            `json:"release_cmd_timeout,omitempty"`
	Guest                 *fly.MachineGuest         `json:"guest,omitempty"`
	OverrideCPUs          int                       `json:"override_cpus,omitempty"`
	OverrideMemoryMB      int                       `json:"override_memory_mb,omitempty"`
	IncreasedAvailability bool                      `json:"increased_availability,omitempty"`
	AllocPublicIP         bool                      `json:"alloc_public_ip,omitempty"`
	UpdateOnly            bool                      `json:"update_only,omitempty"`
	Files                 []*fly.File               `json:"files,omitempty"`
	ExcludeRegions        map[string]bool           `json:"exclude_regions,omitempty"`
	OnlyRegions           map[string]bool           `json:"only_regions,omitempty"`
	ExcludeMachines       map[string]bool           `json:"exclude_machines,omitempty"`
	OnlyMachines          map[string]bool           `json:"only_machines,omitempty"`
	ProcessGroups         map[string]bool           `json:"process_groups,omitempty"`
	MaxConcurrent         int                       `json:"max_concurrent,omitempty"`
	VolumeInitialSize     int                       `json:"volume_initial_size,omitempty"`
	RestartPolicy         *fly.MachineRestartPolicy `json:"restart_policy,omitempty"`
	RestartMaxRetries     int                       `json:"restart_max_retrie,omitempty"`
	DeployRetries         int                       `json:"deploy_retries,omitempty"`
}

func NewManifest(AppName string, config *appconfig.Config, args MachineDeploymentArgs) *DeployManifest {
	return &DeployManifest{
		AppName:               AppName,
		Config:                config,
		StoredRelease:         config != nil && config.IsStoredRelease(),
		DeploymentImage:       args.DeploymentImage,
		ImagePin:              args.ImagePin,
		ExplicitPin:           args.ExplicitPin,
		Strategy:              args.Strategy,
		EnvFromFlags:          args.EnvFromFlags,
		PrimaryRegionFlag:     args.PrimaryRegionFlag,
		SkipSmokeChecks:       args.SkipSmokeChecks,
		SkipHealthChecks:      args.SkipHealthChecks,
		SkipDNSChecks:         args.SkipDNSChecks,
		SkipReleaseCommand:    args.SkipReleaseCommand,
		MaxUnavailable:        args.MaxUnavailable,
		RestartOnly:           args.RestartOnly,
		WaitTimeout:           args.WaitTimeout,
		BluegreenProxyWait:    args.BluegreenProxyWait,
		StopSignal:            args.StopSignal,
		LeaseTimeout:          args.LeaseTimeout,
		ReleaseCmdTimeout:     args.ReleaseCmdTimeout,
		Guest:                 args.Guest,
		OverrideCPUs:          args.OverrideCPUs,
		OverrideMemoryMB:      args.OverrideMemoryMB,
		IncreasedAvailability: args.IncreasedAvailability,
		UpdateOnly:            args.UpdateOnly,
		Files:                 args.Files,
		ExcludeRegions:        args.ExcludeRegions,
		OnlyRegions:           args.OnlyRegions,
		ExcludeMachines:       args.ExcludeMachines,
		OnlyMachines:          args.OnlyMachines,
		ProcessGroups:         args.ProcessGroups,
		MaxConcurrent:         args.MaxConcurrent,
		VolumeInitialSize:     args.VolumeInitialSize,
		RestartPolicy:         args.RestartPolicy,
		RestartMaxRetries:     args.RestartMaxRetries,
		DeployRetries:         args.DeployRetries,
	}
}

func manifestFromReader(r io.Reader) (*DeployManifest, error) {
	manifest := &DeployManifest{}
	if err := json.NewDecoder(r).Decode(manifest); err != nil {
		return nil, err
	}

	if manifest.Config != nil {
		if manifest.StoredRelease {
			manifest.Config.MarkStoredRelease()
		} else {
			manifest.Config.DetectedComposeFile = manifest.DetectedComposeFile
		}
	}

	return manifest, nil
}

func manifestFromFile(filename string) (*DeployManifest, error) {
	file, err := os.Open(filename)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = file.Close()
	}()

	return manifestFromReader(file)
}

func (m DeployManifest) Encode(w io.Writer) error {
	// The original fly.toml path isn't serialized. Resume with the same
	// Compose file even if another candidate appears or this one disappears.
	if cfg := m.Config; cfg != nil && !m.StoredRelease && cfg.Build != nil && cfg.Build.Compose != nil && cfg.Build.Compose.File == "" {
		path, err := cfg.DetectComposeFile()
		if err != nil {
			return err
		}
		m.DetectedComposeFile = path
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")

	return enc.Encode(m)
}

func (m *DeployManifest) WriteToFile(filename string) error {
	var buf bytes.Buffer
	if err := m.Encode(&buf); err != nil {
		return err
	}

	return helpers.WriteFileAtomically(filename, buf.Bytes(), 0o600)
}

func (m *DeployManifest) ToBase64() (string, error) {
	buf := new(bytes.Buffer)
	if err := m.Encode(buf); err != nil {
		return "", err
	}
	base64Encoded := base64.StdEncoding.EncodeToString(buf.Bytes())

	return base64Encoded, nil
}

func deployFromManifest(ctx context.Context, manifest *DeployManifest) (err error) {
	// The manifest overrides the app selected during command preparation.
	defer func() {
		err = flapsutil.WithAppAuthorizationHint(ctx, err, manifest.AppName, "--from-manifest")
	}()

	var (
		io = iostreams.FromContext(ctx)
	)

	fmt.Fprintf(io.Out, "Resuming %s deploy from manifest\n", manifest.AppName)

	app, err := flapsutil.GetInitialApp(tracing.WithHTTPAttemptCounter(ctx), manifest.AppName)
	if err != nil {
		sentry.CaptureException(err, sentry.WithTraceID(ctx))

		return command.WithLookupTimeout(ctx, "app", err)
	}

	recordDeployIdentity(ctx, app)

	ctx = appconfig.WithConfig(ctx, manifest.Config)

	args := argsFromManifest(manifest, app)

	md, err := NewMachineDeployment(ctx, args)
	if err != nil {
		sentry.CaptureExceptionWithFlapsAppInfo(ctx, err, "deploy", app)

		return err
	}

	err = md.DeployMachinesApp(ctx)
	if err != nil {
		sentry.CaptureExceptionWithFlapsAppInfo(ctx, err, "deploy", app)

		return err
	}

	return nil
}
