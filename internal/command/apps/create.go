package apps

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/iostreams"

	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/haikunator"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/requestauth"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/internal/tracing"
)

func newCreate() (cmd *cobra.Command) {
	const (
		long = `Create a new Fly app without deploying anything. Pass the name as an
argument or with --name, or use --generate-name. In a terminal with no name,
you're asked for one (leave it blank to get a generated name); without a
terminal, a name is required.

The app goes in the organization given with --org or FLY_ORG. Otherwise you
pick one from a list, unless your personal organization is your only one;
without a terminal, --org is required.

No fly.toml is written unless --save is set, which writes one containing
only the app name to the working directory, asking first if one exists
(--yes overwrites it). To build a full configuration and deploy, use
` + "`fly launch`" + ` instead, or fetch an existing app's configuration with
` + "`fly config save`" + `.`

		short = "Create a new app"
		usage = "create <app name>"
	)

	cmd = command.New(usage, short, long, RunCreate,
		command.RequireSession)

	cmd.Args = cobra.RangeArgs(0, 1)

	// TODO: the -name & generate-name flags should be deprecated

	flag.Add(cmd,
		flag.String{
			Name:        "name",
			Description: "The app name to use",
		},
		flag.Bool{
			Name:        "generate-name",
			Description: "Generate an app name",
		},
		flag.String{
			Name:        "network",
			Description: "Name of the custom private network to create the app on. A network that doesn't exist yet is created.",
		},
		flag.Bool{
			Name:        "machines",
			Description: "Use the machines platform",
			Hidden:      true,
		},
		flag.Yes(),
		flag.Bool{
			Name:        "save",
			Description: "Save the app name to the config file",
		},
		flag.Org(),
	)

	flag.Add(cmd, flag.JSONOutput())

	return cmd
}

// TODO: make internal once the create package is removed
func RunCreate(ctx context.Context) (err error) {
	var (
		io            = iostreams.FromContext(ctx)
		cfg           = config.FromContext(ctx)
		aName         = flag.FirstArg(ctx)
		fName         = flag.GetString(ctx, "name")
		fGenerateName = flag.GetBool(ctx, "generate-name")
		apiClient     = flyutil.ClientFromContext(ctx)
	)

	var name, source string
	switch {
	case aName != "" && fName != "" && aName != fName:
		err = tracing.WithWorkflowErrorCode(fmt.Errorf("two app names specified %s and %s, only one may be specified",
			aName, fName), tracing.WorkflowErrorAppNameInvalid)

		return
	case aName != "":
		name, source = aName, "command argument"
	case fName != "":
		name, source = fName, "--name"
	case fGenerateName:
		name, source = haikunator.GeneratedAppName(), "--generate-name"
	default:
		if name, err = tracing.WorkflowStepWithCode(ctx, "select_app_name", tracing.WorkflowErrorPrompt, prompt.SelectAppName); err != nil {
			if prompt.IsNonInteractive(err) {
				err = tracing.WithWorkflowErrorCode(prompt.NonInteractiveError("an app name must be specified when not running interactively: pass it as the first argument or with --name, or pass --generate-name to have one made up"), tracing.WorkflowErrorPrompt)
			}

			return
		}
		source = "prompt"
		if name == "" {
			name, source = haikunator.GeneratedAppName(), "generated name"
		}
	}

	org, err := tracing.WorkflowStepWithCode(ctx, "select_organization", tracing.WorkflowErrorOrganizationLookup, prompt.Org)
	if err != nil {
		return
	}

	createReq := flaps.CreateAppRequest{
		Name:    name,
		Org:     org.Slug,
		Network: flapsutil.NormalizeNetworkName(flag.GetString(ctx, "network")),
	}

	app, err := tracing.WorkflowStepWithCode(ctx, "create_app", tracing.WorkflowErrorAppCreate, func(ctx context.Context) (*flaps.App, error) {
		return flapsutil.CreateApp(requestauth.WithOrganizations(ctx, org.InternalNumericID), createReq, source)
	})
	if err != nil {
		return err
	}

	if err := tracing.WorkflowPhaseWithCode(ctx, "wait_for_app", tracing.WorkflowErrorAppWait, func(ctx context.Context) error {
		return flapsutil.WaitForApp(requestauth.WithOrganizations(ctx, org.InternalNumericID), app.Name)
	}); err != nil {
		return err
	}

	if cfg.JSONOutput {
		fullApp, err := apiClient.GetApp(ctx, app.Name)
		if err != nil {
			return flapsutil.WithCreatedAppLookupHint(ctx, err, app.Name, source)
		}

		return render.JSON(io.Out, fullApp)
	}

	fmt.Fprintf(io.Out, "New app created: %s\n", app.Name)

	if flag.GetBool(ctx, "save") {
		path := state.WorkingDirectory(ctx)
		configfilename, err := appconfig.ResolveConfigFileFromPath(path)
		if err != nil {
			return err
		}

		if exists, _ := appconfig.ConfigFileExistsAtPath(configfilename); exists && !flag.GetBool(ctx, "yes") {
			confirmation, err := prompt.Confirmf(ctx,
				"An existing configuration file has been found\nOverwrite file '%s'", configfilename)
			if err != nil {
				return err
			}
			if !confirmation {
				return nil
			}
		}

		cfg := appconfig.Config{
			AppName: app.Name,
		}

		err = tracing.WorkflowPhaseWithCode(ctx, "save_configuration", tracing.WorkflowErrorConfigurationWrite, func(ctx context.Context) error { return cfg.WriteToDisk(ctx, configfilename) })
		if err != nil {
			return fmt.Errorf("failed to save app name to config file: %w", err)
		}
	}

	return nil
}
