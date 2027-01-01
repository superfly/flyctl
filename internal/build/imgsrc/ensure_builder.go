package imgsrc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/azazeal/pause"
	"github.com/cenkalti/backoff/v5"
	"github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appsecrets"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyerr"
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
	preserveExisting      bool
	session               *BuilderSession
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

func (p *Provisioner) image() string {
	if p.buildkitImage != "" {
		return p.buildkitImage
	}
	if p.orgRemoteBuilderImage != "" {
		return p.orgRemoteBuilderImage
	}

	return defaultImage
}

func (p *Provisioner) remoteBuilderApps(ctx context.Context) ([]flaps.App, error) {
	return flapsutil.ClientFromContext(ctx).ListApps(requestauth.WithOrganizations(ctx, p.orgID), flaps.ListAppsRequest{
		OrgSlug: p.orgSlug,
		AppRole: appRoleRemoteBuilder,
	})
}

// GetRemoteBuilderApp returns the org's first remote builder, if any.
func (p *Provisioner) GetRemoteBuilderApp(ctx context.Context) (*flaps.App, error) {
	apps, err := p.remoteBuilderApps(ctx)
	if err != nil || len(apps) == 0 {
		return nil, err
	}

	return &apps[0], nil
}

func (p *Provisioner) EnsureBuilder(ctx context.Context, region string, replacement *BuilderReplacement) (machine *fly.Machine, app *flaps.App, err error) {
	ctx = requestauth.WithOrganizations(ctx, p.orgID)
	ctx, span := tracing.GetTracer().Start(ctx, "ensure_builder")
	defer span.End()

	if p.preserveExisting {
		// Automatic Depot fallback must never force a replacement.
		replacement = nil
	}
	var builderApp *flaps.App
	var disappeared bool
	if replacement != nil {
		if p.orgID == 0 || p.orgID != replacement.orgID {
			return nil, nil, fmt.Errorf("%w: the builder organization changed, retry the deploy", ErrBuilderReplacement)
		}
		if replacement.started.Load() {
			return replacement.reuse(ctx, p)
		}
		builderApp, err = p.singleBuilder(ctx, "")
	} else {
		builderApp, err = p.GetRemoteBuilderApp(ctx)
	}
	if err != nil {
		return nil, nil, err
	}

	if replacement == nil {
		if builderApp != nil {
			span.SetAttributes(attribute.String("builder_app", builderApp.Name))
		}

		builderMachine, err := p.validateBuilder(ctx, builderApp)
		if !p.preserveExisting && (err == NoBuilderVolume || err == NoBuilderMachine) {
			waitCtx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			builderMachine, err = p.waitForBuilder(waitCtx, builderApp)
			if err != nil {
				err = fmt.Errorf("%w %s: %w", ErrWaitingForBuilder, builderApp.Name, err)
				if waitCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
					err = flyerr.WithSuggestion(err, "Retry the deploy. If the builder is still incomplete and no other builds are running, use --recreate-builder to replace it and discard its cache.")
				}
				tracing.RecordError(waitCtx, span, err, "error waiting for shared builder")

				return nil, nil, err
			}
		}
		// A failed check or start can trigger transport failover before
		// Docker gets a client. Remember this selection even on failure.
		preserve := p.preserveExisting
		if p.session != nil && builderApp != nil && !p.session.selectBuilder(dockerBuilderIdentity(builderApp, builderMachine)) {
			preserve = true
		}
		if err == nil {
			span.AddEvent("builder app already exists and is valid")

			return builderMachine, builderApp, nil
		}

		var validateBuilderErr ValidateBuilderError
		if isAppNotFound(err) {
			span.AddEvent("builder app disappeared during validation")
			disappeared = true
			validateBuilderErr = NoBuilderApp
		} else if !errors.As(err, &validateBuilderErr) {
			return nil, nil, err
		}

		if validateBuilderErr == BuilderMachineNotStarted {
			err := startOrRestartBuilderMachine(ctx, builderApp.Name, builderMachine)
			switch {
			case errors.Is(err, ShouldReplaceBuilderMachine):
				validateBuilderErr = ShouldReplaceBuilderMachine
				span.AddEvent("recreating builder due to resource reservation error")
			case err != nil:
				tracing.RecordError(ctx, span, err, "error restarting builder machine")

				return nil, nil, fmt.Errorf("failed to restart builder machine %s: %w", builderMachine.ID, err)
			default:
				return builderMachine, builderApp, nil

			}
		}

		if validateBuilderErr != NoBuilderApp {
			if preserve {
				err := fmt.Errorf("Docker fallback would replace shared builder %s: %w", builderApp.Name, validateBuilderErr)
				tracing.RecordError(ctx, span, err, "docker fallback can't replace shared builder")

				return nil, nil, err
			}
			span.AddEvent(fmt.Sprintf("deleting existing invalid builder due to %s", validateBuilderErr))
		}
	}

	if builderApp != nil && !builderInOrg(builderApp, p.orgID) {
		return nil, nil, fmt.Errorf("%w: cannot confirm the builder organization", ErrBuilderReplacement)
	}
	if replacement != nil {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		// A failed lookup can be retried. Once we start a write even a
		// lost response must not let a transport retry replace another app.
		if !replacement.started.CompareAndSwap(false, true) {
			return replacement.reuse(ctx, p)
		}
		span.AddEvent("recreating builder")
		if builderApp != nil {
			replacement.previousAppID = builderApp.ID
		}
	}

	// A transport retry must not repeat an automatic or explicit replacement.
	if replacement != nil || builderApp != nil {
		defer func() {
			if err != nil && !errors.Is(err, ErrBuilderReplacement) {
				err = fmt.Errorf("%w: %w", ErrBuilderReplacement, err)
			}
			if replacement != nil {
				replacement.err = err
				close(replacement.done)
			}
		}()
	}
	if disappeared {
		if err := p.checkForSuccessor(ctx, builderApp.ID); err != nil {
			return nil, nil, err
		}
	} else if builderApp != nil {
		if err := p.deletePrevious(ctx, builderApp); err != nil {
			tracing.RecordError(ctx, span, err, "error deleting existing builder app")

			return nil, nil, err
		}
		_ = appsecrets.DeleteMinvers(ctx, builderApp.Name)
	}

	builderName := "fly-builder-" + haikunator.Haikunator().Build()
	span.SetAttributes(attribute.String("builder_name", builderName))
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	app, machine, err = p.createBuilder(ctx, region, builderName, replacement)
	if err != nil {
		tracing.RecordError(ctx, span, err, "error creating builder")

		return nil, nil, err
	}

	if replacement != nil {
		replacement.appName, replacement.appID = app.Name, app.ID
		replacement.machineID, replacement.volumeID = machine.ID, builderVolume(machine)
	}

	return machine, app, nil
}

// ErrWaitingForBuilder means a transport retry would repeat the same setup wait.
var ErrWaitingForBuilder = errors.New("waiting for shared builder")

// ErrBuilderIdentity means creation may have succeeded. A transport retry
// could provision a second builder before the first one becomes visible.
var ErrBuilderIdentity = errors.New("cannot confirm the new builder identity")

// createBuilder publishes the app before creating its volume and Machine.
// An empty listing can't tell us whether the creator has abandoned the app,
// even after a timeout. Never send this caller down the replacement path.
func (p *Provisioner) waitForBuilder(ctx context.Context, app *flaps.App) (*fly.Machine, error) {
	for {
		pause.For(ctx, 2*time.Second)
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		machine, err := p.validateBuilder(ctx, app)
		if err == NoBuilderVolume || err == NoBuilderMachine {
			continue
		}
		if err == BuilderMachineNotStarted {
			// The creator owns the launch. Only wait for it to finish.
			err = flapsutil.ClientFromContext(ctx).Wait(ctx, app.Name, machine.ID, flaps.WithWaitStates("started"))
		}
		if err != nil {
			return nil, err
		}

		// Validation reads by name. Check the org still has the same builder
		// before using the Machine we found.
		current, err := p.GetRemoteBuilderApp(ctx)
		if err != nil {
			return nil, err
		}
		if current == nil || current.Name != app.Name || current.ID != app.ID {
			return nil, errors.New("the shared builder changed during setup, retry the deploy")
		}

		return machine, nil
	}
}

func isAppNotFound(err error) bool {
	var flapsErr *flaps.FlapsError

	return errors.As(err, &flapsErr) && flapsErr.ResponseStatusCode == http.StatusNotFound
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
	case NoBuilderMachine:
		return "no builder machine"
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
	NoBuilderMachine

	buildkitGRPCPort = 1234
)

// validateBuilder returns a machine if it is available for building images.
func (p *Provisioner) validateBuilder(ctx context.Context, app *flaps.App) (*fly.Machine, error) {
	return p.validateBuilderWithVolume(ctx, app, nil)
}

func (p *Provisioner) validateBuilderWithVolume(ctx context.Context, app *flaps.App, replacement *BuilderReplacement) (*fly.Machine, error) {
	machine, err := p.validateBuilderMachine(ctx, app, replacement)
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

func (p *Provisioner) validateBuilderMachine(ctx context.Context, app *flaps.App, replacement *BuilderReplacement) (*fly.Machine, error) {
	var builderAppName string
	if app != nil {
		builderAppName = app.Name
	}
	ctx, span := tracing.GetTracer().Start(ctx, "validate_builder", trace.WithAttributes(attribute.String("builder_app", builderAppName)))
	defer span.End()

	if app == nil {
		// Not a failure: the org has no builder yet, and the caller creates one.
		span.AddEvent("no builder app")

		return nil, NoBuilderApp
	}

	flapsClient := flapsutil.ClientFromContext(ctx)

	if p.useVolume {
		volume, err := validateBuilderVolumes(ctx, flapsClient, app.Name)
		if err != nil {
			tracing.RecordError(ctx, span, err, "error validating builder volumes")

			return nil, err
		}
		if replacement != nil {
			if volume.ID != replacement.volumeID {
				return nil, errors.New("the replacement builder volume changed, retry the deploy")
			}
			// Attachment can lag the Machine's mount in the volume listing.
			if volume.AttachedMachine == nil {
				return nil, errBuilderVolumeUnattached
			}
			if *volume.AttachedMachine != replacement.machineID {
				return nil, errors.New("the replacement builder volume is attached to a different Machine, retry the deploy")
			}
		}
	}
	machine, err := validateBuilderMachines(ctx, flapsClient, app.Name)
	if err != nil {
		tracing.RecordError(ctx, span, err, "error validating builder machines")

		return nil, err
	}

	span.SetAttributes(attribute.String("builder_machine_state", machine.State))
	if machine.State != "started" {
		// Not a failure: builders stop when idle, and the caller decides what to
		// do with this one. The state is recorded above.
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
			pause.For(ctx, time.Second)
			if err := ctx.Err(); err != nil {
				return nil, err
			}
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
			pause.For(ctx, time.Second)
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		} else {
			tracing.RecordError(ctx, span, err, "error listing machines")

			return nil, err
		}
	}

	if len(machines) == 0 {
		return nil, NoBuilderMachine
	}
	if len(machines) != 1 {
		span.AddEvent(fmt.Sprintf("invalid machine count %d", len(machines)))
		tracing.RecordError(ctx, span, InvalidMachineCount, "the existing builder app has an invalid number of machines")

		return nil, InvalidMachineCount
	}

	return machines[0], nil
}

func (p *Provisioner) createBuilder(ctx context.Context, region, builderName string, replacement *BuilderReplacement) (app *flaps.App, mach *fly.Machine, retErr error) {
	ctx = requestauth.WithOrganizations(ctx, p.orgID)
	buildkit := p.UseBuildkit()

	ctx, span := tracing.GetTracer().Start(ctx, "create_builder")
	defer span.End()

	flapsClient := flapsutil.ClientFromContext(ctx)

	app, retErr = flapsutil.CreateApp(ctx, flaps.CreateAppRequest{
		Org:       p.orgSlug,
		Name:      builderName,
		AppRoleID: appRoleRemoteBuilder,
	}, "remote builder")
	if retErr != nil {
		tracing.RecordError(ctx, span, retErr, "error creating app")

		return nil, nil, retErr
	}

	// Don't provision or delete by name if the create response doesn't
	// identify the app we requested.
	identityErr := fmt.Errorf("%w for %s", ErrBuilderIdentity, builderName)
	if app == nil {
		return nil, nil, identityErr
	}
	if replacement != nil && (!builderInOrg(app, replacement.orgID) || app.Name != builderName || app.ID == replacement.previousAppID) {
		return nil, nil, identityErr
	}
	created := *app // The named result is cleared on failure.
	var volumeID string
	defer func() {
		if retErr == nil {
			return
		}
		retErr = flapsutil.WithAppAuthorizationHint(ctx, retErr, builderName, "remote builder")
		if err := p.cleanupBuilder(ctx, builderName, created, volumeID); err != nil {
			tracing.RecordErrorEvent(ctx, span, err)
			if !errors.Is(retErr, ErrBuilderIdentity) {
				retErr = fmt.Errorf("%w (cleanup incomplete: %w)", retErr, identityErr)
			}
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
				if replacement != nil && (volume == nil || volume.ID == "") {
					return nil, nil, identityErr
				}
				volumeID = volume.ID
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
	input := fly.LaunchMachineInput{
		Region:            region,
		Config:            config,
		MinSecretsVersion: minvers,
	}
	mach, retErr = backoff.Retry(ctx, func() (*fly.Machine, error) {
		machine, err := flapsClient.Launch(ctx, builderName, input)
		if err == nil {
			return machine, nil
		}
		// The new volume can take a moment to reach the launcher. Only
		// repeat an explicit rejection, never a lost launch response.
		var apiErr *flaps.FlapsError
		if p.useVolume && errors.As(err, &apiErr) && apiErr.Error() == "volume not found" {
			switch apiErr.ResponseStatusCode {
			case http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
				return nil, err
			}
		}

		return nil, backoff.Permanent(err)
	}, backoff.WithMaxTries(5), backoff.WithBackOff(backoff.NewConstantBackOff(time.Second)))
	if retErr != nil {
		tracing.RecordError(ctx, span, retErr, "error launching builder machine")

		return nil, nil, fmt.Errorf("launching builder machine for %s: %w", builderName, retErr)
	}

	if replacement != nil && (mach == nil || mach.ID == "" || volumeID == "" || builderVolume(mach) != volumeID) {
		return nil, nil, identityErr
	}

	retErr = flapsClient.Wait(ctx, builderName, mach.ID, flaps.WithWaitStates("started"), flaps.WithWaitTimeout(180*time.Second)) // 3 minutes for machine start + DNS propagation
	if retErr != nil {
		tracing.RecordError(ctx, span, retErr, "error waiting for builder machine to start")

		return nil, nil, fmt.Errorf("waiting for builder machine %s to start: %w", mach.ID, retErr)
	}

	return
}

// The name may change hands during provisioning or even during volume cleanup.
// Check the original identity before each delete and never replay a delete.
func (p *Provisioner) cleanupBuilder(ctx context.Context, name string, created flaps.App, volumeID string) error {
	client := flapsutil.ClientFromContext(ctx)
	orgID := created.Organization.InternalNumericID
	if created.Name != name || created.ID == "" || orgID <= 0 || uint64(orgID) != p.orgID {
		return ErrBuilderIdentity
	}
	confirmed := func() bool {
		if ctx.Err() != nil {
			return false
		}
		current, err := client.GetApp(ctx, name)
		return err == nil && ctx.Err() == nil && current != nil && current.Name == name &&
			current.ID == created.ID && current.Organization.InternalNumericID == orgID
	}
	if volumeID != "" {
		if !confirmed() {
			return ErrBuilderIdentity
		}
		client.DeleteVolume(fly.WithoutHTTPRetries(ctx), name, volumeID)
	}
	if !confirmed() {
		return ErrBuilderIdentity
	}
	if err := flapsutil.DeleteApp(ctx, name); err != nil {
		return err
	}
	_ = appsecrets.DeleteMinvers(ctx, name)

	return nil
}

func createFlyManagedBuilder(ctx context.Context, orgSlug string, region string) (app *flaps.App, mach *fly.Machine, retErr error) {
	ctx, span := tracing.GetTracer().Start(ctx, "create_builder")
	defer span.End()

	uiexClient := uiexutil.ClientFromContext(ctx)

	response, retErr := uiexClient.CreateFlyManagedBuilder(ctx, orgSlug, region)
	if retErr != nil {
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
	case fly.MachineStateCreated, "starting":
		// Another caller can see the builder before Launch finishes booting it.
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
	case fly.MachineStateStopped:
		_, err = flapsClient.Start(flapsutil.WithSingleStart(ctx, ""), appName, builderMachine.ID, "")
		apiErr, ok := errors.AsType[*flaps.FlapsError](err)
		ambiguous := !ok || apiErr.ResponseStatusCode >= 500 || apiErr.ResponseStatusCode == http.StatusRequestTimeout
		stillActive := ok && apiErr.ResponseStatusCode == http.StatusPreconditionFailed &&
			strings.TrimPrefix(apiErr.Error(), "failed_precondition: ") == "machine still active, refusing to start"
		if err != nil && (ambiguous || stillActive) {
			if stillActive {
				err = retryStoppedBuilderStart(ctx, appName, builderMachine, err)
				if err == nil {
					return nil
				}
			}
			// Never replace the builder or replay an uncertain Start over HTTPS.
			err = &builderStartError{err}
			tracing.RecordError(ctx, span, err, "error restarting builder machine")

			return err
		}
	case fly.MachineStateSuspended:
		_, err = flapsClient.Start(ctx, appName, builderMachine.ID, "")
	default:
		err = flapsClient.Restart(ctx, appName, fly.RestartMachineInput{
			ID: builderMachine.ID,
		}, "")
	}
	if builderStartInProgress(err) && (builderMachine.State == fly.MachineStateStopped || builderMachine.State == fly.MachineStateSuspended || builderMachine.State == "stopping") {
		err = nil // A start is already in progress. Wait for readiness below.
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

	err = waitForBuilderStart(ctx, appName, builderMachine.ID, "")
	tracing.RecordError(ctx, span, err, "error waiting for builder machine to start")

	return err
}

// Keep the API failure as the only cause for command tracing while
// telling deploy that switching transports cannot help.
type builderStartError struct{ error }

func (e *builderStartError) Unwrap() error      { return e.error }
func (*builderStartError) Is(target error) bool { return target == ErrWaitingForBuilder }

func builderStartInProgress(err error) bool {
	apiErr, ok := errors.AsType[*flaps.FlapsError](err)
	return ok && apiErr.ResponseStatusCode == http.StatusConflict &&
		strings.TrimPrefix(apiErr.Error(), "aborted: ") == "machine still attempting to start"
}

// A builder can be listed as stopped before its monitor finishes cleanup.
// Give it one retry, only if the same Machine version is still stopped.
func retryStoppedBuilderStart(ctx context.Context, appName string, original *fly.Machine, refusal error) error {
	if original.ID == "" || original.Version == "" {
		return refusal
	}
	ctx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()
	pause.For(ctx, 2*time.Second)
	if err := ctx.Err(); err != nil {
		return err
	}

	client := flapsutil.ClientFromContext(ctx)
	current, err := client.Get(ctx, appName, original.ID)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	if current == nil || current.ID != original.ID || current.Version != original.Version || current.HostStatus != fly.HostStatusOk {
		return fmt.Errorf("%w (could not confirm the same builder Machine)", refusal)
	}
	switch current.State {
	case fly.MachineStateStopped:
		_, err = client.Start(flapsutil.WithSingleStart(ctx, ""), appName, original.ID, "")
		if err != nil && !builderStartInProgress(err) {
			return err
		}
	case "starting", fly.MachineStateStarted:
		// Another deploy got there first. Still require readiness.
	default:
		return fmt.Errorf("%w (builder is now %s)", refusal, current.State)
	}

	return waitForBuilderStart(ctx, appName, original.ID, original.Version)
}

func waitForBuilderStart(ctx context.Context, appName, machineID, version string) error {
	client := flapsutil.ClientFromContext(ctx)
	if err := client.Wait(ctx, appName, machineID, flaps.WithWaitStates("started"), flaps.WithWaitTimeout(180*time.Second), flaps.WithWaitVersion(version)); err != nil {
		return fmt.Errorf("waiting for builder machine %s to start: %w", machineID, err)
	}

	return nil
}
