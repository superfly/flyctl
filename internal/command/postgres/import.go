package postgres

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/docker/docker/pkg/ioutils"
	"github.com/mattn/go-colorable"
	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/appsecrets"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/apps"
	"github.com/superfly/flyctl/internal/command/ssh"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	mach "github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/uiexutil"
)

func newImport() *cobra.Command {
	const (
		short = "Imports database from a specified Postgres URI"
		long  = short + "\n"
		usage = "import <source-uri>"
	)

	cmd := command.New(usage, short, long, runImport,
		command.RequireSession,
		command.RequireAppName,
	)

	cmd.Args = cobra.ExactArgs(1)

	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.String{
			Name:        "image",
			Description: "Path to public image containing custom migration process",
		},
		flag.String{
			Name:        "vm-size",
			Description: "the size of the VM",
		},
		flag.String{
			Name:        "region",
			Description: "Region to provision migration machine",
		},
		flag.Bool{
			Name:        "no-owner",
			Description: "Do not set ownership of objects to match the original database. Makes dump restorable by any user.",
			Default:     true,
		},
		flag.Bool{
			Name:        "create",
			Description: "Begin by creating the database itself and reconnecting to it. If --clean is also specified, the script drops and recreates the target database before reconnecting to it.",
			Default:     true,
		},
		flag.Bool{
			Name:        "clean",
			Description: "Drop database objects prior to creating them.",
			Default:     false,
		},
		flag.Bool{
			Name:        "data-only",
			Description: "Dump only the data, not the schema (data definitions).",
		},
	)

	return cmd
}

func runImport(ctx context.Context) (err error) {
	var (
		appName = appconfig.NameFromContext(ctx)

		sourceURI = flag.FirstArg(ctx)
		machSize  = flag.GetString(ctx, "vm-size")
		imageRef  = flag.GetString(ctx, "image")
	)

	// pre-fetch platform regions for later use
	prompt.PlatformRegions(ctx)

	flapsClient := flapsutil.ClientFromContext(ctx)

	app, err := flapsClient.GetApp(ctx, appName)
	if err != nil {
		return err
	}

	if !flapsutil.IsPostgresApp(app) {
		return fmt.Errorf("The target app must be a Postgres app")
	}

	org, err := uiexutil.AppOrganization(ctx, app)
	if err != nil {
		return err
	}

	machines, err := flapsClient.ListActive(ctx, appName)
	if err != nil {
		return fmt.Errorf("could not retrieve machines: %w", err)
	}

	if len(machines) == 0 {
		return fmt.Errorf("no machines are available on this app %s", appName)
	}
	leader, _ := machinesNodeRoles(ctx, machines)
	if leader == nil {
		return fmt.Errorf("no active leader found")
	}
	machineID := leader.ID

	// Resolve region
	region, err := prompt.Region(ctx, !org.PaidPlan, prompt.RegionParams{
		Message: "Choose a region to deploy the migration machine:",
	})
	if err != nil {
		return fmt.Errorf("failed to resolve region: %s", err)
	}

	// Resolve vm-size
	vmSize, err := resolveVMSize(ctx, machSize)
	if err != nil {
		return err
	}

	// Set sourceURI as a secret
	upd := map[string]string{"SOURCE_DATABASE_URI": sourceURI}
	err = appsecrets.Update(ctx, flapsClient, app.Name, upd, nil)
	if err != nil {
		return fmt.Errorf("failed to set secrets: %s", err)
	}

	// The secret holds the source database's password, so remove it however
	// the import ends, including on Ctrl-C.
	defer func() {
		if unsetErr := unsetSourceURI(context.WithoutCancel(ctx), flapsClient, app.Name); unsetErr != nil {
			err = errors.Join(err, unsetErr)
		}
	}()

	ctx, err = apps.BuildContextForApp(ctx, app)
	if err != nil {
		return fmt.Errorf("failed to build context: %s", err)
	}

	machineConfig := &fly.MachineConfig{
		Env: map[string]string{
			"POSTGRES_PASSWORD": "pass",
			"PG_MACHINE_ID":     machineID,
		},
		Guest: &fly.MachineGuest{
			CPUKind:  vmSize.CPUClass,
			CPUs:     int(vmSize.CPUCores),
			MemoryMB: vmSize.MemoryMB,
		},
		DNS: &fly.DNSConfig{
			SkipRegistration: true,
		},
		Restart: &fly.MachineRestart{
			Policy: fly.MachineRestartPolicyNo,
		},
		AutoDestroy: true,
	}

	// If a custom migration image is not specified, resolve latest managed image.
	if imageRef == "" {
		imageRef, err = flyutil.ClientFromContext(ctx).GetLatestImageTag(ctx, "flyio/postgres-importer", nil)
		if err != nil {
			return err
		}
	}
	machineConfig.Image = imageRef

	minvers, err := appsecrets.GetMinvers(appName)
	if err != nil {
		return err
	}

	ephemeralInput := &mach.EphemeralInput{
		LaunchInput: fly.LaunchMachineInput{
			Region:            region.Code,
			Config:            machineConfig,
			MinSecretsVersion: minvers,
		},
		What: "to run the import process",
	}

	// Create ephemeral machine
	machine, cleanup, err := mach.LaunchEphemeral(ctx, appName, ephemeralInput)
	if err != nil {
		return err
	}
	defer cleanup()

	// Initiate migration process
	err = ssh.SSHConnect(&ssh.SSHParams{
		Ctx:      ctx,
		Org:      org,
		Dialer:   agent.DialerFromContext(ctx),
		App:      app.Name,
		Username: ssh.DefaultSshUsername,
		Cmd:      resolveImportCommand(ctx),
		Stdin:    os.Stdin,
		Stdout:   ioutils.NewWriteCloserWrapper(colorable.NewColorableStdout(), func() error { return nil }),
		Stderr:   ioutils.NewWriteCloserWrapper(colorable.NewColorableStderr(), func() error { return nil }),
	}, machine.PrivateIP)
	if err != nil {
		return fmt.Errorf("failed to run ssh: %s", err)
	}

	return nil
}

// unsetSourceURI removes the SOURCE_DATABASE_URI secret that runImport sets.
func unsetSourceURI(ctx context.Context, flapsClient flapsutil.FlapsClient, appName string) error {
	if err := appsecrets.Update(ctx, flapsClient, appName, nil, []string{"SOURCE_DATABASE_URI"}); err != nil {
		return fmt.Errorf("failed to unset the SOURCE_DATABASE_URI secret, which holds the source database's password; remove it with `fly secrets unset SOURCE_DATABASE_URI -a %s`: %w", appName, err)
	}

	return nil
}

func resolveImportCommand(ctx context.Context) string {
	var (
		noOwner  = flag.GetBool(ctx, "no-owner")
		create   = flag.GetBool(ctx, "create")
		clean    = flag.GetBool(ctx, "clean")
		dataOnly = flag.GetBool(ctx, "data-only")
	)

	return fmt.Sprintf(
		"migrate -no-owner=%v -create=%v -clean=%v -data-only=%v",
		noOwner, create, clean, dataOnly,
	)
}
