package imgsrc

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v5"
	"github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appsecrets"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/haikunator"
	"github.com/superfly/flyctl/internal/requestauth"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type Provisioner struct {
	orgID                 uint64
	orgSlug               string
	orgTrial              bool
	orgPaidPlan           bool
	orgRemoteBuilderImage string
	useVolume             bool
	buildkitAddr          string
	buildkitImage         string
}

func NewProvisionerUiexOrg(org *uiex.Organization) *Provisioner {
	return &Provisioner{
		orgID:                 org.InternalNumericID,
		orgSlug:               org.Slug,
		orgTrial:              org.BillingStatus == uiex.BillingStatusTrialActive,
		orgPaidPlan:           org.PaidPlan,
		orgRemoteBuilderImage: org.RemoteBuilderImage,
		useVolume:             true,
	}
}

func NewBuildkitProvisioner(org *uiex.Organization, addr, image string) *Provisioner {
	p := NewProvisionerUiexOrg(org)
	p.buildkitAddr = addr
	p.buildkitImage = image
	return p
}

func (p *Provisioner) UseBuildkit() bool {
	return p.buildkitAddr != "" || p.buildkitImage != ""
}

const defaultImage = "docker-hub-mirror.fly.io/flyio/rchab:sha-9346699"
const DefaultBuildkitImage = "docker-hub-mirror.fly.io/flyio/buildkit@sha256:0fe49e6f506f0961cb2fc45d56171df0e852229facf352f834090345658b7e1c"
const appRoleRemoteBuilder = "remote-docker-builder"

const replacementNameCandidates = 5

func (p *Provisioner) image() string {
	if p.buildkitImage != "" {
		return p.buildkitImage
	}
	if p.orgRemoteBuilderImage != "" {
		return p.orgRemoteBuilderImage
	}

	return defaultImage
}

// GetRemoteBuilderApp returns the org's first app with appRoleRemoteBuilder, or nil if it none exist
func (p *Provisioner) GetRemoteBuilderApp(ctx context.Context) (*flaps.App, error) {
	app, replacementName, isReplacement, err := p.findRemoteBuilder(ctx)
	if err != nil || !isReplacement {
		return app, err
	}

	_, app, err = p.ensureDiscoveredBuilder(
		ctx, os.Getenv("FLY_REMOTE_BUILDER_REGION"), false,
		app, replacementName, isReplacement,
	)

	return app, err
}

// findRemoteBuilder also returns a replacement name when only missing builders
// were listed. Concurrent callers use the same name so only one owns creation.
func (p *Provisioner) findRemoteBuilder(ctx context.Context) (*flaps.App, string, bool, error) {
	ctx = requestauth.WithOrganizations(ctx, p.orgID)
	flapsClient := flapsutil.ClientFromContext(ctx)

	apps, err := flapsClient.ListApps(ctx, flaps.ListAppsRequest{
		OrgSlug: p.orgSlug,
		AppRole: appRoleRemoteBuilder,
	})
	if err != nil {
		return nil, "", false, err
	}
	var missing *flaps.App
	for i := range apps {
		app := &apps[i]
		if app.Status == "pending" && app.MachineCount == 0 && app.VolumeCount == 0 {
			_, err := flapsClient.GetApp(ctx, app.Name)
			if errors.Is(err, flaps.ErrFlapsNotFound) {
				if missing == nil || app.InternalNumericID > missing.InternalNumericID {
					missing = app
				}
				continue
			}
			if err != nil {
				return nil, "", false, err
			}

		}

		return app, "", false, nil
	}
	if missing != nil {
		var replacement *flaps.App
		var readyReplacement *flaps.App
		var availableName string
		for i := range replacementNameCandidates {
			replacementName := replacementBuilderName(missing.Name, i)
			candidate, err := flapsClient.GetApp(ctx, replacementName)
			if err == nil {
				if candidate.AppRole == appRoleRemoteBuilder {
					replacement = candidate
					if candidate.MachineCount == 1 && candidate.VolumeCount == 1 {
						readyReplacement = candidate
					}
				}

				continue
			}
			if errors.Is(err, flaps.ErrFlapsNotFound) {
				if availableName == "" {
					availableName = replacementName
				}

				continue
			}
			var flapsErr *flaps.FlapsError
			if errors.As(err, &flapsErr) && flapsErr.ResponseStatusCode == http.StatusForbidden {
				continue
			}
			if err != nil {
				return nil, "", false, err
			}
		}
		if readyReplacement != nil {
			return readyReplacement, availableName, true, nil
		}
		if replacement != nil {
			return replacement, availableName, true, nil
		}
		if availableName != "" {
			return nil, availableName, true, nil
		}

		return nil, "", false, fmt.Errorf("could not find an available replacement name for builder %s", missing.Name)
	}

	return nil, "", false, nil
}

func replacementBuilderName(staleName string, candidate int) string {
	seed := staleName
	if candidate > 0 {
		seed = fmt.Sprintf("%s:%d", staleName, candidate)
	}
	digest := sha256.Sum256([]byte(seed))

	return fmt.Sprintf("fly-builder-%x", digest[:12])
}

func (p *Provisioner) EnsureBuilder(ctx context.Context, region string, recreateBuilder bool) (*fly.Machine, *flaps.App, error) {
	return p.ensureBuilder(ctx, region, recreateBuilder)
}

func (p *Provisioner) ensureBuilder(ctx context.Context, region string, recreateBuilder bool) (*fly.Machine, *flaps.App, error) {
	builderApp, builderName, isReplacement, err := p.findRemoteBuilder(ctx)
	if err != nil {
		return nil, nil, err
	}

	return p.ensureDiscoveredBuilder(ctx, region, recreateBuilder, builderApp, builderName, isReplacement)
}

func (p *Provisioner) ensureDiscoveredBuilder(
	ctx context.Context,
	region string,
	recreateBuilder bool,
	builderApp *flaps.App,
	builderName string,
	isReplacement bool,
) (*fly.Machine, *flaps.App, error) {
	ctx = requestauth.WithOrganizations(ctx, p.orgID)
	ctx, span := tracing.GetTracer().Start(ctx, "ensure_builder")
	defer span.End()

	if !recreateBuilder {
		if builderApp != nil {
			span.SetAttributes(attribute.String("builder_app", builderApp.Name))
		}

		builderMachine, err := p.validateBuilder(ctx, builderApp)
		if err == nil {
			span.AddEvent("builder app already exists and is valid")

			return builderMachine, builderApp, nil
		}

		var validateBuilderErr ValidateBuilderError
		if !errors.As(err, &validateBuilderErr) {
			return nil, nil, err
		}

		waitForProvisioning := builderApp != nil && (isReplacement || builderApp.Status == "pending")
		if waitForProvisioning &&
			(validateBuilderErr == NoBuilderVolume || validateBuilderErr == InvalidMachineCount) {
			builderMachine, err = p.waitForPendingBuilder(ctx, builderApp, err)
			if err == nil {
				return builderMachine, builderApp, nil
			}
			if !errors.As(err, &validateBuilderErr) {
				return nil, nil, err
			}

			return nil, nil, fmt.Errorf(
				"builder app %s is still provisioning: %w; retry, or use --recreate-builder if creation was abandoned",
				builderApp.Name, validateBuilderErr,
			)
		}

		if validateBuilderErr == BuilderMachineNotStarted {
			err := startOrRestartBuilderMachine(ctx, builderApp.Name, builderMachine)
			switch {
			case errors.Is(err, ShouldReplaceBuilderMachine):
				span.AddEvent("recreating builder due to resource reservation error")
			case err != nil:
				tracing.RecordError(ctx, span, err, "error restarting builder machine")

				return nil, nil, fmt.Errorf("failed to restart builder machine %s: %w", builderMachine.ID, err)
			default:
				return builderMachine, builderApp, nil

			}
		}

		if validateBuilderErr != NoBuilderApp {
			span.AddEvent(fmt.Sprintf("deleting existing invalid builder due to %s", validateBuilderErr))
			flapsClient := flapsutil.ClientFromContext(ctx)
			err := flapsClient.DeleteApp(ctx, builderApp.Name)
			if err != nil {
				tracing.RecordError(ctx, span, err, "error deleting invalid builder app")

				return nil, nil, err
			}

			_ = appsecrets.DeleteMinvers(ctx, builderApp.Name)
		}
	} else {
		span.AddEvent("recreating builder")
		if builderApp != nil {
			flapsClient := flapsutil.ClientFromContext(ctx)
			err := flapsClient.DeleteApp(ctx, builderApp.Name)
			if err != nil {
				tracing.RecordError(ctx, span, err, "error deleting existing builder app")

				return nil, nil, err
			}

			_ = appsecrets.DeleteMinvers(ctx, builderApp.Name)
		}
	}

	creatingReplacement := builderName != ""
	if !creatingReplacement {
		builderName = "fly-builder-" + haikunator.Haikunator().Build()
	}
	span.SetAttributes(attribute.String("builder_name", builderName))
	// we want to lauch the machine to the builder
	app, machine, err := p.createBuilder(ctx, region, builderName)
	if err != nil {
		if creatingReplacement && flaps.IsNameTakenError(err) {
			flapsClient := flapsutil.ClientFromContext(ctx)
			if waitErr := flapsClient.WaitForApp(ctx, builderName); waitErr != nil {
				return nil, nil, fmt.Errorf("waiting for replacement builder %s: %w", builderName, waitErr)
			}
			winner, getErr := flapsClient.GetApp(ctx, builderName)
			if getErr != nil {
				return nil, nil, fmt.Errorf("getting replacement builder %s: %w", builderName, getErr)
			}
			if winner.AppRole != appRoleRemoteBuilder {
				return nil, nil, fmt.Errorf("replacement builder name %s is owned by an app with role %q", builderName, winner.AppRole)
			}

			return p.ensureDiscoveredBuilder(ctx, region, false, winner, "", true)
		}
		tracing.RecordError(ctx, span, err, "error creating builder")

		return nil, nil, err
	}

	return machine, app, nil
}

func EnsureFlyManagedBuilder(ctx context.Context, orgSlug string, region string) (*fly.Machine, *flaps.App, error) {
	ctx, span := tracing.GetTracer().Start(ctx, "ensure_fly_managed_builder")
	defer span.End()

	app, machine, err := createFlyManagedBuilder(ctx, orgSlug, region)
	if err != nil {
		tracing.RecordError(ctx, span, err, "error creating fly managed builder")

		return nil, nil, err
	}

	return machine, app, nil
}

type ValidateBuilderError int

func (e ValidateBuilderError) Error() string {
	switch e {
	case NoBuilderApp:
		return "no builder app"
	case NoBuilderVolume:
		return "no builder volume"
	case InvalidMachineCount:
		return "invalid machine count"
	case BuilderMachineNotStarted:
		return "builder machine not started"
	case ShouldReplaceBuilderMachine:
		return "should replace builder machine"
	default:
		return "unknown error validating builder"
	}
}

const (
	NoBuilderApp ValidateBuilderError = iota
	NoBuilderVolume
	InvalidMachineCount
	BuilderMachineNotStarted
	ShouldReplaceBuilderMachine

	buildkitGRPCPort = 1234
)

const pendingBuilderWait = 10 * time.Second

func (p *Provisioner) waitForPendingBuilder(ctx context.Context, app *flaps.App, initialErr error) (*fly.Machine, error) {
	ticker := time.NewTicker(time.Second)
	timeout := time.NewTimer(pendingBuilderWait)
	defer ticker.Stop()
	defer timeout.Stop()

	lastErr := initialErr
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timeout.C:
			return nil, lastErr
		case <-ticker.C:
			machine, err := p.validateBuilder(ctx, app)
			if !errors.Is(err, NoBuilderVolume) && !errors.Is(err, InvalidMachineCount) {
				return machine, err
			}
			lastErr = err
		}
	}
}

// validateBuilder returns a machine if it is available for building images.
func (p *Provisioner) validateBuilder(ctx context.Context, app *flaps.App) (*fly.Machine, error) {
	machine, err := p.validateBuilderMachine(ctx, app)
	if err != nil && !errors.Is(err, BuilderMachineNotStarted) {
		// validateBuilderMachine returns a machine even if there is an error.
		return machine, err
	}

	if isBuildkitMachine(machine) != p.UseBuildkit() {
		return nil, ShouldReplaceBuilderMachine
	}

	return machine, err
}

func isBuildkitMachine(machine *fly.Machine) bool {
	return machine.Config != nil && len(machine.Config.Services) == 1 && machine.Config.Services[0].InternalPort == buildkitGRPCPort
}

func (p *Provisioner) validateBuilderMachine(ctx context.Context, app *flaps.App) (*fly.Machine, error) {
	var builderAppName string
	if app != nil {
		builderAppName = app.Name
	}
	ctx, span := tracing.GetTracer().Start(ctx, "validate_builder", trace.WithAttributes(attribute.String("builder_app", builderAppName)))
	defer span.End()

	if app == nil {
		tracing.RecordError(ctx, span, NoBuilderApp, "no builder app")

		return nil, NoBuilderApp
	}

	flapsClient := flapsutil.ClientFromContext(ctx)

	if p.useVolume {
		if _, err := validateBuilderVolumes(ctx, flapsClient, app.Name); err != nil {
			tracing.RecordError(ctx, span, err, "error validating builder volumes")

			return nil, err
		}
	}
	machine, err := validateBuilderMachines(ctx, flapsClient, app.Name)
	if err != nil {
		tracing.RecordError(ctx, span, err, "error validating builder machines")

		return nil, err
	}

	if machine.State != "started" {
		tracing.RecordError(ctx, span, BuilderMachineNotStarted, "builder machine not started")

		return machine, BuilderMachineNotStarted
	}

	return machine, nil
}

func validateBuilderVolumes(ctx context.Context, flapsClient flapsutil.FlapsClient, appName string) (*fly.Volume, error) {
	ctx, span := tracing.GetTracer().Start(ctx, "validate_builder_volumes")
	defer span.End()

	var volumes []fly.Volume
	numRetries := 0

	for {
		var err error

		volumes, err = flapsClient.GetVolumes(ctx, appName)
		if err == nil {
			break
		}

		var flapsErr *flaps.FlapsError
		// if it isn't a server error, no point in retrying
		if errors.As(err, &flapsErr) && flapsErr.ResponseStatusCode >= 500 && flapsErr.ResponseStatusCode < 600 {
			span.AddEvent(fmt.Sprintf("non-server error %d", flapsErr.ResponseStatusCode))
			numRetries += 1

			if numRetries >= 3 {
				tracing.RecordError(ctx, span, err, "error getting volumes")

				return nil, err
			}
			time.Sleep(1 * time.Second)
		} else {
			tracing.RecordError(ctx, span, err, "error getting volumes")

			return nil, err
		}
	}

	if len(volumes) == 0 {
		tracing.RecordError(ctx, span, NoBuilderVolume, "the existing builder app has no volume")

		return nil, NoBuilderVolume
	}

	return &volumes[0], nil
}

func validateBuilderMachines(ctx context.Context, flapsClient flapsutil.FlapsClient, appName string) (*fly.Machine, error) {
	ctx, span := tracing.GetTracer().Start(ctx, "validate_builder_machines")
	defer span.End()

	var machines []*fly.Machine
	numRetries := 0
	for {
		var err error

		machines, err = flapsClient.List(ctx, appName, "")
		if err == nil {
			break
		}

		var flapsErr *flaps.FlapsError
		// if it isn't a server error, no point in retrying
		if errors.As(err, &flapsErr) && flapsErr.ResponseStatusCode >= 500 && flapsErr.ResponseStatusCode < 600 {
			span.AddEvent(fmt.Sprintf("non-server error %d", flapsErr.ResponseStatusCode))
			numRetries += 1

			if numRetries >= 3 {
				tracing.RecordError(ctx, span, err, "error listing machines")

				return nil, err
			}
			time.Sleep(1 * time.Second)
		} else {
			tracing.RecordError(ctx, span, err, "error listing machines")

			return nil, err
		}
	}

	if len(machines) != 1 {
		span.AddEvent(fmt.Sprintf("invalid machine count %d", len(machines)))
		tracing.RecordError(ctx, span, InvalidMachineCount, "the existing builder app has an invalid number of machines")

		return nil, InvalidMachineCount
	}

	return machines[0], nil
}

func (p *Provisioner) createBuilder(ctx context.Context, region, builderName string) (app *flaps.App, mach *fly.Machine, retErr error) {
	ctx = requestauth.WithOrganizations(ctx, p.orgID)
	buildkit := p.UseBuildkit()

	ctx, span := tracing.GetTracer().Start(ctx, "create_builder")
	defer span.End()

	flapsClient := flapsutil.ClientFromContext(ctx)

	app, retErr = flapsClient.CreateApp(ctx, flaps.CreateAppRequest{
		Org:       p.orgSlug,
		Name:      builderName,
		AppRoleID: appRoleRemoteBuilder,
	})
	if retErr != nil {
		tracing.RecordError(ctx, span, retErr, "error creating app")

		return nil, nil, retErr
	}

	defer func() {
		if retErr != nil {
			span.AddEvent("cleaning up new builder app due to error")
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			_ = flapsClient.DeleteApp(cleanupCtx, builderName)
			_ = appsecrets.DeleteMinvers(cleanupCtx, builderName)
		}
	}()

	ipType := flaps.IPAssignmentTypeSharedV4
	if buildkit {
		ipType = flaps.IPAssignmentTypePrivateV6
	}
	_, retErr = flapsClient.AssignIP(ctx, app.Name, flaps.AssignIPRequest{Type: ipType})
	if retErr != nil {
		tracing.RecordError(ctx, span, retErr, "error allocating ip address")

		return nil, nil, retErr
	}

	guest := fly.MachineGuest{
		CPUKind:  "shared",
		CPUs:     4,
		MemoryMB: 4096,
	}
	if p.orgTrial && buildkit {
		// Flaps grants the four-core trial exception to the classic builder image.
		guest.CPUs = 2
	} else if p.orgPaidPlan && !p.orgTrial {
		guest = fly.MachineGuest{
			CPUKind:  "shared",
			CPUs:     8,
			MemoryMB: 8192,
		}
	}

	retErr = flapsClient.WaitForApp(ctx, app.Name)
	if retErr != nil {
		tracing.RecordError(ctx, span, retErr, "error waiting for builder")

		return nil, nil, fmt.Errorf("waiting for app %s: %w", app.Name, retErr)
	}

	config := &fly.MachineConfig{
		Env: map[string]string{
			"ALLOW_ORG_SLUG": p.orgSlug,
			"LOG_LEVEL":      "debug",
		},
		Guest: &guest,
		Image: p.image(),
	}

	if buildkit {
		config.Services = []fly.MachineService{
			{
				InternalPort: 1234,
				Ports:        []fly.MachinePort{{Port: new(1234)}},
				Autostart:    new(true),
				Autostop:     fly.Pointer(fly.MachineAutostopStop),
			},
		}
	} else {
		config.Services = []fly.MachineService{
			{
				Protocol:           "tcp",
				InternalPort:       8080,
				Autostop:           fly.Pointer(fly.MachineAutostopOff),
				Autostart:          new(true),
				MinMachinesRunning: new(0),
				Ports: []fly.MachinePort{
					{
						Port:       new(80),
						Handlers:   []string{"http"},
						ForceHTTPS: true,
						HTTPOptions: &fly.HTTPOptions{
							H2Backend: new(true),
						},
					},
					{
						Port:     new(443),
						Handlers: []string{"tls"},
						TLSOptions: &fly.TLSOptions{
							ALPN: []string{"http/1.1"},
						},
					},
				},
				ForceInstanceKey: nil,
			},
		}
	}

	if p.useVolume {
		var volume *fly.Volume
		numRetries := 0
		for {
			volume, retErr = flapsClient.CreateVolume(ctx, builderName, fly.CreateVolumeRequest{
				Name:                "machine_data",
				SizeGb:              new(50),
				AutoBackupEnabled:   new(false),
				ComputeRequirements: &guest,
				Region:              region,
			})
			if retErr == nil {
				region = volume.Region

				break
			}

			var flapsErr *flaps.FlapsError
			if errors.As(retErr, &flapsErr) && flapsErr.ResponseStatusCode >= 500 && flapsErr.ResponseStatusCode < 600 {
				span.AddEvent(fmt.Sprintf("non-server error %d", flapsErr.ResponseStatusCode))
				numRetries += 1

				if numRetries >= 5 {
					tracing.RecordError(ctx, span, retErr, "error creating volume")

					return nil, nil, retErr
				}
				time.Sleep(1 * time.Second)
			} else {
				tracing.RecordError(ctx, span, retErr, "error creating volume")

				return nil, nil, retErr
			}
		}

		defer func() {
			if retErr != nil {
				span.AddEvent("cleaning up new volume due to error")
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				defer cancel()
				_, _ = flapsClient.DeleteVolume(cleanupCtx, builderName, volume.ID)
			}
		}()

		if buildkit {
			config.Mounts = append(config.Mounts, fly.MachineMount{
				Path:   "/var/lib/buildkit",
				Volume: volume.ID,
				Name:   app.Name,
			})
		} else {
			config.Env["DATA_DIR"] = "/data"
			config.Mounts = append(config.Mounts, fly.MachineMount{
				Path:   "/data",
				Volume: volume.ID,
				Name:   app.Name,
			})
		}
	}

	minvers, err := appsecrets.GetMinvers(app.Name)
	if err != nil {
		return nil, nil, err
	}
	mach, retErr = flapsClient.Launch(ctx, builderName, fly.LaunchMachineInput{
		Region:            region,
		Config:            config,
		MinSecretsVersion: minvers,
	})
	if retErr != nil {
		tracing.RecordError(ctx, span, retErr, "error launching builder machine")

		return nil, nil, fmt.Errorf("launching builder machine for %s: %w", builderName, retErr)
	}

	retErr = flapsClient.Wait(ctx, builderName, mach.ID, flaps.WithWaitStates("started"), flaps.WithWaitTimeout(180*time.Second)) // 3 minutes for machine start + DNS propagation
	if retErr != nil {
		tracing.RecordError(ctx, span, retErr, "error waiting for builder machine to start")

		return nil, nil, fmt.Errorf("waiting for builder machine %s to start: %w", mach.ID, retErr)
	}

	return
}

func createFlyManagedBuilder(ctx context.Context, orgSlug string, region string) (app *flaps.App, mach *fly.Machine, retErr error) {
	ctx, span := tracing.GetTracer().Start(ctx, "create_builder")
	defer span.End()

	uiexClient := uiexutil.ClientFromContext(ctx)

	response, error := uiexClient.CreateFlyManagedBuilder(ctx, orgSlug, region)
	if error != nil {
		tracing.RecordError(ctx, span, retErr, "error creating managed builder")

		return nil, nil, retErr
	}

	builderApp := &flaps.App{
		Name: response.Data.AppName,
	}

	machine := &fly.Machine{
		ID: response.Data.MachineID,
	}

	return builderApp, machine, nil
}

func startOrRestartBuilderMachine(ctx context.Context, appName string, builderMachine *fly.Machine) error {
	ctx, span := tracing.GetTracer().Start(ctx, "restart_builder_machine")
	defer span.End()

	flapsClient := flapsutil.ClientFromContext(ctx)

	var err error
	switch builderMachine.State {
	case "starting":
		// The builder is already booting. Join the readiness wait below.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Minute)
		defer cancel()
	case "stopping":
		// Another caller may finish the stop and start the builder before we
		// observe it. Start is idempotent for a started Machine.
		var cancel context.CancelFunc
		// Bound stop, start retries and readiness together. Each API wait caps at 60s.
		ctx, cancel = context.WithTimeout(ctx, 180*time.Second)
		defer cancel()
		if err := flapsClient.Wait(ctx, appName, builderMachine.ID, flaps.WithWaitStates("stopped", "started"), flaps.WithWaitTimeout(180*time.Second)); err != nil {
			tracing.RecordError(ctx, span, err, "error waiting for builder machine to stop")
			return fmt.Errorf("waiting for builder machine %s to stop: %w", builderMachine.ID, err)
		}
		_, err = backoff.Retry(ctx, func() (*fly.MachineStartResponse, error) {
			if err := ctx.Err(); err != nil {
				return nil, backoff.Permanent(err)
			}
			response, err := flapsClient.Start(ctx, appName, builderMachine.ID, "")
			if err == nil {
				return response, nil
			}
			var flapsErr *flaps.FlapsError
			if errors.As(err, &flapsErr) {
				message := err.Error()
				if flapsErr.ResponseStatusCode == http.StatusPreconditionFailed &&
					(strings.Contains(message, "machine still stopping, refusing to start") ||
						strings.Contains(message, "machine still active, refusing to start") ||
						strings.Contains(message, "unable to start machine from current state: 'stopping'")) {
					return nil, err // The stopped event can precede stop cleanup.
				}
			}

			return nil, backoff.Permanent(err)
		}, backoff.WithBackOff(backoff.NewConstantBackOff(time.Second)))
	case "stopped":
		_, err = flapsClient.Start(ctx, appName, builderMachine.ID, "")
	default:
		err = flapsClient.Restart(ctx, appName, fly.RestartMachineInput{
			ID: builderMachine.ID,
		}, "")
	}
	if err != nil && (builderMachine.State == "stopped" || builderMachine.State == "stopping") {
		var apiErr *flaps.FlapsError
		if errors.As(err, &apiErr) && apiErr.ResponseStatusCode == http.StatusConflict &&
			strings.TrimPrefix(apiErr.Error(), "aborted: ") == "machine still attempting to start" {
			err = nil // A start is already in progress. Wait for readiness below.
		}
	}
	if err != nil {
		if strings.Contains(err.Error(), "could not reserve resource for machine") ||
			strings.Contains(err.Error(), "deploys to this host are temporarily disabled") {
			tracing.RecordErrorEvent(ctx, span, err)

			return ShouldReplaceBuilderMachine
		}

		tracing.RecordError(ctx, span, err, "error restarting builder machine")

		return err
	}

	if err := flapsClient.Wait(ctx, appName, builderMachine.ID, flaps.WithWaitStates("started"), flaps.WithWaitTimeout(time.Second*180)); err != nil {
		tracing.RecordError(ctx, span, err, "error waiting for builder machine to start")

		return fmt.Errorf("waiting for builder machine %s to start: %w", builderMachine.ID, err)
	}

	return nil
}
