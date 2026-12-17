package machine

import (
	"context"
	"fmt"
	"github.com/superfly/flyctl/internal/tracing"
	"maps"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/briandowns/spinner"
	"github.com/docker/go-units"
	"github.com/google/shlex"
	"github.com/pkg/errors"
	"github.com/spf13/cobra"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/agent"
	"github.com/superfly/flyctl/helpers"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/appsecrets"
	"github.com/superfly/flyctl/internal/cmdutil"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/ips"
	"github.com/superfly/flyctl/internal/command/ssh"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flyutil"
	mach "github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/internal/machinelimit"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/internal/watch"
	"github.com/superfly/flyctl/iostreams"
)

// standbyForDeprecation is what --standby-for prints when it is used.
const standbyForDeprecation = "it is ignored, except that an empty value on 'fly machine update' clears the setting"

var sharedFlags = flag.Set{
	flag.App(),
	flag.AppConfig(),
	flag.Detach(),
	flag.StringSlice{
		Name:      "port",
		Shorthand: "p",
		Description: `The external ports and handlers for services, in the format: port[:machinePort][/protocol[:handler[:handler...]]])
	For example: --port 80/tcp --port 443:80/tcp:http:tls --port 5432/tcp:pg_tls
	To remove a port mapping use '-' as handler. For example: --port 80/tcp:-`,
	},
	flag.Env(),
	flag.String{
		Name:        "entrypoint",
		Description: "The command to override the Docker ENTRYPOINT.",
	},
	flag.Bool{
		Name:        "build-only",
		Description: "Only build the image without running the machine",
		Hidden:      true,
	},
	flag.Bool{
		Name:        "build-remote-only",
		Description: "Perform builds remotely without using the local docker daemon",
		Hidden:      true,
	},
	flag.Bool{
		Name:        "build-local-only",
		Description: "Only perform builds locally using the local docker daemon",
		Hidden:      true,
	},
	flag.Bool{
		Name:        "build-depot",
		Description: "Build your image with depot.dev",
	},
	flag.Bool{
		Name:        "build-nixpacks",
		Description: "Build your image with nixpacks",
	},
	flag.String{
		Name:        "dockerfile",
		Description: "The path to a Dockerfile. Defaults to the Dockerfile in the working directory.",
	},
	flag.StringArray{
		Name:        "build-arg",
		Description: "Set of build time variables in the form of NAME=VALUE pairs. Can be specified multiple times.",
		Hidden:      true,
	},
	flag.String{
		Name:        "image-label",
		Description: "Image label to use when tagging and pushing to the fly registry. Defaults to \"deployment-{timestamp}\".",
		Hidden:      true,
	},
	flag.String{
		Name:        "build-target",
		Description: "Set the target build stage to build if the Dockerfile has more than one stage",
		Hidden:      true,
	},
	flag.BuildContextWarnSize(),
	flag.Bool{
		Name:        "no-build-cache",
		Description: "Do not use the cache when building the image",
		Hidden:      true,
	},
	flag.String{
		Name:        "machine-config",
		Description: "Read Machine config from a JSON file or string (use --config for app configuration)",
	},
	flag.StringArray{
		Name:        "kernel-arg",
		Description: "A list of kernel arguments to provide to the init. Can be specified multiple times.",
	},
	flag.StringArray{
		Name:        "metadata",
		Shorthand:   "m",
		Description: "Metadata in the form of NAME=VALUE pairs. Can be specified multiple times.",
	},
	flag.String{
		Name:        "schedule",
		Description: `Schedule a Machine run at hourly, daily, weekly and monthly intervals`,
	},
	flag.Bool{
		Name:        "skip-dns-registration",
		Description: "Do not register the machine's 6PN IP with the internal DNS system",
	},
	flag.Bool{
		Name:        "autostart",
		Description: "Automatically start a stopped Machine when a network request is received",
		Default:     true,
	},
	flag.String{
		Name:        "autostop",
		Description: "Automatically stop a Machine when there are no network requests for it. Options include 'off', 'stop', and 'suspend'.",
		Default:     "off",
		NoOptDefVal: "stop",
	},
	flag.String{
		Name: "restart",
		Description: `Set the restart policy for a Machine. Options include 'no', 'always', and 'on-failure'.
	For new Machines, defaults to 'on-failure' (up to 10 retries, or 3 when --restart on-failure or --schedule is set), or 'no' when --rm or --shell is passed. On 'fly machine update', omitting this flag keeps the current policy.`,
	},
	flag.StringSlice{
		Name:        "standby-for",
		Description: "Deprecated. An empty value on 'fly machine update' clears the setting.",
		Hidden:      true,
	},
	flag.StringArray{
		Name:        "file-local",
		Description: "Set of files to write to the Machine, in the form of /path/inside/machine=<local/path> pairs. Can be specified multiple times.",
	},
	flag.StringArray{
		Name:        "file-literal",
		Description: "Set of literals to write to the Machine, in the form of /path/inside/machine=VALUE pairs, where VALUE is the literal content to write (automatically base64-encoded by flyctl). Can be specified multiple times.",
	},
	flag.StringArray{
		Name:        "file-secret",
		Description: "Set of secrets to write to the Machine, in the form of /path/inside/machine=SECRET pairs, where SECRET is the name of the secret. The content of the secret must be base64 encoded. Can be specified multiple times.",
	},
	flag.VMSizeFlags,
	flag.String{
		Name:        "rootfs-persist",
		Description: "Whether to persist the root filesystem across restarts. Options include 'never', 'always', and 'restart'.",
	},
	flag.String{
		Name:        "rootfs-size",
		Description: "Root filesystem size in GB. Accepts a plain number (in GB) or a human-readable size (e.g. 2gb, 5gb). Uses an overlayfs to allow the root filesystem to exceed its default size. Set to 0 to unset.",
	},
	flag.String{
		Name:        "swap-size",
		Description: "Swap size in MB. Accepts a plain number (in MB) or a human-readable size (e.g. 512mb, 1gb).",
	},
	flag.String{
		Name:        "cache-disk-size",
		Aliases:     []string{"cachedrive-size"},
		Description: "Cache disk size in MiB or a human-readable size (e.g. 512mb, 10gb). Set to 0 to disable. Changing the size discards the disk's contents.",
	},
	flag.String{
		Name:        "cache-disk-path",
		Description: "Absolute path in the Machine at which to mount the cache disk.",
	},
}

var runOrCreateFlags = flag.Set{
	flag.Region(),
	// deprecated in favor of `flyctl machine update`
	flag.String{
		Name:        "id",
		Description: "Machine ID, if previously known",
	},
	flag.String{
		Name:        "name",
		Shorthand:   "n",
		Description: "Machine name. Will be generated if omitted.",
	},
	flag.String{
		Name:        "org",
		Shorthand:   "o",
		Description: `The organization that will own the app`,
	},
	flag.Bool{
		Name:        "rm",
		Description: "Automatically remove the Machine when it exits. Sets the restart policy to 'no' unless --restart is given.",
	},
	flag.StringSlice{
		Name:        "volume",
		Shorthand:   "v",
		Description: "Volume to mount, in the form of <volume_id_or_name>:/path/inside/machine",
	},
	flag.Bool{
		Name:        "use-zstd",
		Description: "Enable zstd compression for the image",
	},
}

func soManyErrors(args ...any) error {
	sb := &strings.Builder{}
	errs := 0

	for i := range args {
		if i%2 == 0 {
			var err error

			kind := args[i].(string)
			erri := args[i+1]

			if erri != nil {
				err = erri.(error)
			}

			if err != nil {
				fmt.Fprintf(sb, "\t%s: %s\n", kind, err)
				errs += 1
			}
		}
	}

	if errs == 0 {
		return nil
	}

	if errs == 1 {
		return errors.New(strings.ReplaceAll(strings.ReplaceAll(sb.String(), "\t", ""), "\n", ""))
	}

	return fmt.Errorf("Multiple errors:\n%s", sb.String())
}

var s = spinner.New(spinner.CharSets[9], 100*time.Millisecond)

func newRun() *cobra.Command {
	const (
		short = "Create and start a Fly Machine from an image"
		long  = `Create a new Fly Machine from a container image and start it. The image is a
registry reference such as nginx, or "." to build the Dockerfile in the
working directory, or the one set by ` + "`--dockerfile`" + ` or ` + "`fly.toml`" + `. Any image
argument that starts with "." or "/" builds from the working directory,
whatever path it names. Arguments after the image become the machine's
command.

The machine goes into the app from ` + "`--app`" + `, ` + "`FLY_APP`" + ` or ` + "`fly.toml`" + `. With no
app, or an app that doesn't exist yet, fly asks whether to create one; this
needs a terminal. After starting the machine, fly waits for its health
checks unless you pass ` + "`--detach`" + `.

With ` + "`--shell`" + `, fly opens a shell on the new machine (ubuntu if you give no
image) and destroys the machine when you exit. It doesn't offer to create a
missing app: an app that doesn't exist is an error, and without an app it
uses a shared app for interactive shells. That app's organization comes from
` + "`--org`" + ` or ` + "`FLY_ORG`" + `; with neither, you pick one in a terminal, unless you
belong only to your personal organization. To create a machine without
starting it, use ` + "`fly machine create`" + `.`

		usage = "run <image> [command]"
	)

	cmd := command.New(usage, short, long, runMachineRun,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)

	flag.Add(
		cmd,
		runOrCreateFlags,
		sharedFlags,
		flag.Wireguard(),
		flag.String{
			Name:        "user",
			Description: "Used with --shell. The username, if we're shelling into the Machine now.",
			Default:     "root",
			Hidden:      false,
		},
		flag.String{
			Name:        "command",
			Description: "Used with --shell. The command to run, if we're shelling into the Machine now (in case you don't have bash).",
			Default:     "/bin/bash",
			Hidden:      false,
		},
		flag.Bool{
			Name:        "shell",
			Description: "Open a shell on the Machine once created (implies --rm). If no app is specified, an app for interactive shells is created or reused. The Machine is destroyed when the shell exits; the app is retained for future shells. See also --command and --user.",
			Hidden:      false,
		},
		flag.String{
			Name:        "container",
			Description: "Container whose image to set; defaults to \"app\" or the first container in the config. File flags apply to the Machine's top-level config, not this container.",
			Hidden:      false,
		},
	)

	cmd.Args = cobra.MinimumNArgs(0)

	_ = cmd.Flags().MarkDeprecated("cachedrive-size", "use --cache-disk-size instead")
	_ = cmd.Flags().MarkDeprecated("standby-for", standbyForDeprecation)
	_ = cmd.Flags().MarkDeprecated("use-zstd", "it is ignored")

	return cmd
}

func newCreate() *cobra.Command {
	const (
		short = "Create, but don't start, a machine"
		long  = `Create a new Fly Machine from a container image without starting it. It
takes the same arguments as ` + "`fly machine run`" + `: the image is a registry
reference, or "." to build the Dockerfile in the working directory, or the
one set by ` + "`--dockerfile`" + ` or ` + "`fly.toml`" + `. Any image argument that starts with
"." or "/" builds from the working directory, whatever path it names.
Arguments after the image become the machine's command.

The machine goes into the app from ` + "`--app`" + `, ` + "`FLY_APP`" + ` or ` + "`fly.toml`" + `. With no
app, or an app that doesn't exist yet, fly asks whether to create one; this
needs a terminal. Start the machine later with ` + "`fly machine start`" + `.`

		usage = "create <image> [command]"
	)

	cmd := command.New(usage, short, long, runMachineCreate,
		command.RequireSession,
		command.LoadAppNameIfPresent,
	)

	flag.Add(
		cmd,
		runOrCreateFlags,
		sharedFlags,
	)

	cmd.Args = cobra.MinimumNArgs(1)

	_ = cmd.Flags().MarkDeprecated("cachedrive-size", "use --cache-disk-size instead")
	_ = cmd.Flags().MarkDeprecated("standby-for", standbyForDeprecation)
	_ = cmd.Flags().MarkDeprecated("use-zstd", "it is ignored")
	_ = cmd.Flags().MarkDeprecated("detach", "it is ignored by fly machine create, which does not start the Machine or wait for health checks")

	return cmd
}

type contextKey struct {
	name string
}

var createCommandCtxKey = &contextKey{"createCommand"}

func runMachineCreate(ctx context.Context) error {
	return runMachineRun(context.WithValue(ctx, createCommandCtxKey, true))
}

func runMachineRun(ctx context.Context) (err error) {
	var (
		appName  = appconfig.NameFromContext(ctx)
		client   = flyutil.ClientFromContext(ctx)
		io       = iostreams.FromContext(ctx)
		colorize = io.ColorScheme()
		app      *flaps.App
		isCreate = false
		interact = false
		shell    = flag.GetBool(ctx, "shell")
		destroy  = flag.GetBool(ctx, "rm")
	)

	if shell {
		destroy = true
		interact = true
	}

	if ctx.Value(createCommandCtxKey) != nil {
		isCreate = true
	}

	switch {
	case interact && appName != "":
		app, err = tracing.WorkflowStepWithCode(ctx, "lookup_app", tracing.WorkflowErrorAppLookup, func(ctx context.Context) (*flaps.App, error) {
			return flapsutil.ClientFromContext(ctx).GetApp(ctx, appName)
		})
		if err != nil {
			return err
		}

	case interact && appName == "":
		// Generated shell app names contain the organization ID.
		defer func() {
			err = flapsutil.WithAuthorizationHint(ctx, err, "Using an interactive shell app.",
				"Check that the token allows this operation on the shell app.")
		}()
		app, err = getOrCreateEphemeralShellApp(ctx)
		if err != nil {
			return err
		}

	case appName == "":
		app, err = createApp(ctx, "Running a Machine without specifying an app will create one for you, is this what you want?", "")
		if err != nil {
			return err
		}

		if app == nil {
			return nil
		}

	default:
		app, err = tracing.WorkflowStepWithCode(ctx, "lookup_app", tracing.WorkflowErrorAppLookup, func(ctx context.Context) (*flaps.App, error) {
			return flapsutil.ClientFromContext(ctx).GetApp(ctx, appName)
		})
		var notFound *flaps.FlapsError
		if errors.As(err, &notFound) && notFound.ResponseStatusCode == http.StatusNotFound {
			app, err = createApp(ctx, fmt.Sprintf("App '%s' does not exist, would you like to create it?", appName), appName)
			if err != nil {
				return err
			}

			if app == nil {
				return nil
			}
		}
		if err != nil {
			return err
		}
	}

	if appName == "" && !interact {
		// A prompted name isn't available during command preparation.
		defer func() { err = flapsutil.WithAppAuthorizationHint(ctx, err, app.Name, "prompt") }()
	}
	network := flapsutil.NetworkName(app)

	machineConf := &fly.MachineConfig{
		AutoDestroy: destroy,
		DNS: &fly.DNSConfig{
			SkipRegistration: flag.GetBool(ctx, "skip-dns-registration"),
		},
	}

	minvers, err := tracing.WorkflowStepWithCode(ctx, "lookup_secrets", tracing.WorkflowErrorConfigurationRead, func(context.Context) (*uint64, error) { return appsecrets.GetMinvers(app.Name) })
	if err != nil {
		return err
	}

	input := fly.LaunchMachineInput{
		Name:              flag.GetString(ctx, "name"),
		Region:            flag.GetRegion(ctx),
		MinSecretsVersion: minvers,
	}

	flapsClient := flapsutil.ClientFromContext(ctx)

	imageOrPath := flag.FirstArg(ctx)
	if imageOrPath == "" && shell {
		imageOrPath = "ubuntu"
	} else if flag.GetString(ctx, "dockerfile") != "" {
		imageOrPath = "."
	}

	machineID := flag.GetString(ctx, "id")
	if machineID != "" {
		return fmt.Errorf("to update an existing machine, use 'flyctl machine update'")
	}

	machineConf, err = tracing.WorkflowStepWithCode(ctx, "prepare_image", tracing.WorkflowErrorMachineConfiguration, func(ctx context.Context) (*fly.MachineConfig, error) {
		return determineMachineConfig(ctx, &determineMachineConfigInput{
			initialMachineConf: *machineConf,
			appName:            app.Name,
			imageOrPath:        imageOrPath,
			region:             input.Region,
			updating:           false,
			interact:           interact,
		})
	})
	if err != nil {
		return err
	}

	if imageOrPath == "" && len(machineConf.Containers) == 0 {
		return fmt.Errorf("image argument can't be an empty string")
	}

	if flag.GetBool(ctx, "build-only") {
		return nil
	}

	input.SkipLaunch = (len(machineConf.Standbys) > 0 || isCreate)
	input.Config = machineConf

	machine, err := tracing.WorkflowStep(ctx, "create_machine", func(ctx context.Context) (*fly.Machine, error) { return flapsClient.Launch(ctx, app.Name, input) })
	if err != nil {
		return machinelimit.WithRequestLink(ctx, fmt.Errorf("could not launch machine: %w", err), app.Organization.Slug)
	}

	id, version, state, privateIP := machine.ID, machine.Version, machine.State, machine.PrivateIP

	verb := "launched"
	if isCreate {
		verb = "created"
	}

	fmt.Fprintf(io.Out, "Success! A Machine has been successfully %s in app %s\n", verb, app.Name)
	fmt.Fprintf(io.Out, " Machine ID: %s\n", id)

	if !interact {
		fmt.Fprintf(io.Out, " Version: %s\n", version)
		fmt.Fprintf(io.Out, " State: %s\n", state)
	}

	if input.SkipLaunch {
		machinelimit.Warn(ctx, app.Organization.Slug)

		return nil
	}

	if !interact {
		fmt.Fprintf(io.Out, "\n Attempting to start machine...\n\n")
	}

	s.Start()
	// wait for machine to be started
	launchState, err := tracing.WorkflowStep(ctx, "wait_for_start", func(ctx context.Context) (string, error) {
		return mach.WaitForLaunch(ctx, app.Name, machine, time.Minute*5)
	})
	s.Stop()
	if err != nil {
		return err
	}

	if launchState == fly.MachineStateDestroyed {
		if interact {
			return fmt.Errorf("Machine %s started and was destroyed before the console could connect", id)
		}
		fmt.Fprintf(io.Out, "Machine %s started and was destroyed\n", id)
		return nil
	}

	if interact {
		_, dialer, err := agent.BringUpAgentOrgSlug(ctx, client, app.Organization.Slug, network, false)
		if err != nil {
			return err
		}

		org, err := uiexutil.AppOrganization(ctx, app)
		if err != nil {
			return err
		}

		sshClient, err := ssh.Connect(&ssh.ConnectParams{
			Ctx:            ctx,
			Org:            org,
			Dialer:         dialer,
			Username:       flag.GetString(ctx, "user"),
			DisableSpinner: false,
			AppNames:       []string{app.Name},
		}, machine.PrivateIP)
		if err != nil {
			return err
		}

		err = ssh.Console(ctx, sshClient, flag.GetString(ctx, "command"), true, ssh.SessionTarget{})
		if destroy {
			err = soManyErrors("console", err, "destroy machine", Destroy(ctx, app.Name, machine, true))
		}

		if err != nil {
			return err
		}

		if destroy {
			return nil
		}
	}

	if !flag.GetDetach(ctx) {
		fmt.Fprintln(io.Out, colorize.Green("==> "+"Monitoring health checks"))

		if err := watch.MachinesChecks(ctx, app.Name, []*fly.Machine{machine}); err != nil {
			return err
		}
		fmt.Fprintln(io.Out)
	}

	fmt.Fprintf(io.Out, "Machine started, you can connect via the following private ip\n")
	fmt.Fprintf(io.Out, "  %s\n", privateIP)

	// We created a new machine, this might change how many app-scoped egress IPs are needed
	// But only check the relevant region
	ips.SanityCheckAppScopedEgressIps(ctx, map[string]any{machine.Region: nil}, nil, nil, "")

	machinelimit.Warn(ctx, app.Organization.Slug)

	return nil
}

func getOrCreateEphemeralShellApp(ctx context.Context) (*flaps.App, error) {
	// no prompt if --org, buried in the context code
	org, err := prompt.Org(ctx)
	if err != nil {
		return nil, fmt.Errorf("create interactive shell app: %w", err)
	}

	flapsClient := flapsutil.ClientFromContext(ctx)

	apps, err := flapsClient.ListApps(ctx, flaps.ListAppsRequest{OrgSlug: org.Slug})
	if err != nil {
		return nil, fmt.Errorf("create interactive shell app: %w", err)
	}

	var appc *flaps.App

	for appi, appt := range apps {
		if strings.HasPrefix(appt.Name, "flyctl-interactive-shells-") {
			appc = &apps[appi]

			break
		}
	}

	if appc == nil {
		shellAppName := fmt.Sprintf("flyctl-interactive-shells-%s-%d", strings.ToLower(org.ID), rand.Intn(1_000_000))
		shellAppName = strings.TrimRight(shellAppName[:min(len(shellAppName), 63)], "-")
		createdApp, err := flapsClient.CreateApp(ctx, flaps.CreateAppRequest{
			Org: org.Slug,
			// I'll never find love again like the kind you give like the kind you send
			Name: shellAppName,
		})
		if err != nil {
			return nil, flapsutil.WithAuthorizationHint(ctx, fmt.Errorf("create interactive shell app: %w", err),
				fmt.Sprintf("Creating an interactive shell app in organization %q.", org.Slug),
				"An app-scoped token cannot create another app.")
		}

		if err := flapsClient.WaitForApp(ctx, createdApp.Name); err != nil {
			return nil, flapsutil.WithAuthorizationHint(ctx, err, "Created the interactive shell app, but couldn't read its status.",
				"Check that the token allows reading the shell app.")
		}
		appc = createdApp
	}

	// The app handle from creation lacks the organization and network, so
	// fetch the full record.
	return flapsClient.GetApp(ctx, appc.Name)
}

func createApp(ctx context.Context, message, name string) (*flaps.App, error) {
	confirm, err := prompt.Confirm(ctx, message)
	if err != nil {
		return nil, err
	}

	if !confirm {
		return nil, nil
	}

	org, err := prompt.Org(ctx)
	if err != nil {
		return nil, err
	}

	source := appconfig.NameSourceFromContext(ctx)
	if name == "" {
		source = "prompt"
		name, err = selectAppName(ctx)
		if err != nil {
			return nil, err
		}
	}

	app, err := flapsutil.CreateApp(ctx, flaps.CreateAppRequest{
		Name: name,
		Org:  org.Slug,
	}, source)
	if err != nil {
		return nil, err
	}

	if err := flapsutil.WaitForApp(ctx, app.Name); err != nil {
		return nil, err
	}

	// The handle from creation lacks the organization and network.
	fullApp, err := flapsutil.ClientFromContext(ctx).GetApp(ctx, app.Name)

	return fullApp, flapsutil.WithAppAuthorizationHint(ctx, err, app.Name, source)
}

func parseKVFlag(ctx context.Context, flagName string, initialMap map[string]string) (parsed map[string]string, err error) {
	parsed = initialMap

	if value := flag.GetStringArray(ctx, flagName); len(value) > 0 {
		parsed, err = cmdutil.ParseKVStringsToMap(value)
		if err != nil {
			return nil, fmt.Errorf("invalid key/value pairs specified for flag %s", flagName)
		}
	}

	return parsed, nil
}

func selectAppName(ctx context.Context) (name string, err error) {
	const msg = "App Name:"

	if err = prompt.String(ctx, &name, msg, "", false); prompt.IsNonInteractive(err) {
		err = prompt.NonInteractiveError("an app name must be specified when not running interactively: pass --app <name>")
	}

	return
}

type determineMachineConfigInput struct {
	initialMachineConf fly.MachineConfig
	appName            string
	imageOrPath        string
	region             string
	updating           bool
	interact           bool
}

// applyMachineConfig merges --machine-config and returns the container that
// will receive the resolved image, if this is a multi-container Machine.
func applyMachineConfig(ctx context.Context, machineConf *fly.MachineConfig, machineFiles []*fly.File, hasImage bool) (*fly.ContainerConfig, error) {
	containerName := flag.GetString(ctx, "container")
	if mc := flag.GetString(ctx, "machine-config"); mc != "" {
		overrides := config.MachineOverrides{Files: machineFiles, Container: containerName, HasImage: hasImage}
		if err := config.ParseConfigWithOverrides(machineConf, mc, overrides); err != nil {
			return nil, err
		}
	}

	if len(machineConf.Containers) == 0 {
		return nil, nil
	}
	index := config.ImageContainerIndex(containerName, len(machineConf.Containers), func(i int) string {
		return machineConf.Containers[i].Name
	})
	if index < 0 {
		return nil, fmt.Errorf("container %q not found", containerName)
	}

	return machineConf.Containers[index], nil
}

func determineMachineConfig(
	ctx context.Context,
	input *determineMachineConfigInput,
) (*fly.MachineConfig, error) {
	machineConf := mach.CloneConfig(&input.initialMachineConf)

	machineFiles, err := command.FilesFromCommand(ctx)
	if err != nil {
		return machineConf, tracing.MachineFailureSite(ctx, "machine.files", err)
	}
	container, err := applyMachineConfig(ctx, machineConf, machineFiles, input.imageOrPath != "")
	if err != nil {
		return nil, tracing.MachineFailureSite(ctx, "machine.container", err)
	}

	machineConf.Guest, err = flag.GetMachineGuest(ctx, machineConf.Guest)
	if err != nil {
		return nil, tracing.WithWorkflowErrorCode(err, tracing.WorkflowErrorMachineConfigurationInvalid)
	}

	if len(flag.GetStringArray(ctx, "kernel-arg")) != 0 {
		machineConf.Guest.KernelArgs = flag.GetStringArray(ctx, "kernel-arg")
	}

	// Root filesystem persistence and size
	if flag.IsSpecified(ctx, "rootfs-persist") || flag.IsSpecified(ctx, "rootfs-size") {
		if machineConf.Rootfs == nil {
			machineConf.Rootfs = &fly.MachineRootfs{}
		}

		if flag.IsSpecified(ctx, "rootfs-persist") {
			switch flag.GetString(ctx, "rootfs-persist") {
			case "never":
				machineConf.Rootfs.Persist = fly.MachinePersistRootfsNever
			case "always":
				machineConf.Rootfs.Persist = fly.MachinePersistRootfsAlways
			case "restart":
				machineConf.Rootfs.Persist = fly.MachinePersistRootfsRestart
			default:
				return machineConf, tracing.WithWorkflowErrorCode(fmt.Errorf("invalid rootfs-persist value, must be one of: never, always, restart"), tracing.WorkflowErrorMachineConfigurationInvalid)
			}
		}

		if flag.IsSpecified(ctx, "rootfs-size") {
			sizeGB, err := helpers.ParseSize(flag.GetString(ctx, "rootfs-size"), units.RAMInBytes, units.GiB)
			if err != nil {
				return machineConf, tracing.WithWorkflowErrorCode(fmt.Errorf("invalid rootfs size: %w", err), tracing.WorkflowErrorMachineConfigurationInvalid)
			}
			if sizeGB < 0 {
				return machineConf, tracing.WithWorkflowErrorCode(fmt.Errorf("--rootfs-size must not be negative"), tracing.WorkflowErrorMachineConfigurationInvalid)
			}
			machineConf.Rootfs.SizeGB = uint64(sizeGB)
		}

	}

	if flag.IsSpecified(ctx, "swap-size") {
		sizeMB, err := helpers.ParseSize(flag.GetString(ctx, "swap-size"), units.RAMInBytes, units.MiB)
		if err != nil {
			return machineConf, tracing.WithWorkflowErrorCode(fmt.Errorf("invalid swap size: %w", err), tracing.WorkflowErrorMachineConfigurationInvalid)
		}
		if sizeMB <= 0 {
			return machineConf, tracing.WithWorkflowErrorCode(fmt.Errorf("--swap-size must be greater than zero"), tracing.WorkflowErrorMachineConfigurationInvalid)
		}
		machineConf.Init.SwapSizeMB = new(sizeMB)
	}

	if err := applyCacheDiskFlags(ctx, machineConf); err != nil {
		return machineConf, tracing.MachineFailureSite(ctx, "machine.cache_disk", err)
	}

	parsedEnv, err := parseKVFlag(ctx, "env", machineConf.Env)
	if err != nil {
		return machineConf, tracing.MachineFailureSite(ctx, "machine.environment", err)
	}

	if machineConf.Env == nil {
		machineConf.Env = make(map[string]string)
	}

	maps.Copy(machineConf.Env, parsedEnv)

	if flag.GetString(ctx, "schedule") != "" {
		machineConf.Schedule = flag.GetString(ctx, "schedule")
	}

	if input.updating {
		// Called from `update`. Command is specified by flag.
		if flag.IsSpecified(ctx, "command") {
			command := strings.TrimSpace(flag.GetString(ctx, "command"))
			switch command {
			case "":
				machineConf.Init.Cmd = nil
			default:
				split, err := shlex.Split(command)
				if err != nil {
					return machineConf, tracing.WithWorkflowErrorCode(errors.Wrap(err, "invalid command"), tracing.WorkflowErrorMachineConfigurationInvalid)
				}
				machineConf.Init.Cmd = split
			}
		}
	} else {
		// Called from `run`. Command is specified by arguments.
		args := flag.Args(ctx)

		if len(args) > 1 {
			machineConf.Init.Cmd = args[1:]
		} else if input.interact {
			machineConf.Init.Exec = []string{"/bin/sleep", "inf"}
		}
	}

	if flag.IsSpecified(ctx, "skip-dns-registration") {
		if machineConf.DNS == nil {
			machineConf.DNS = &fly.DNSConfig{}
		}
		machineConf.DNS.SkipRegistration = flag.GetBool(ctx, "skip-dns-registration")
	}

	// Metadata
	parsedMetadata, err := parseKVFlag(ctx, "metadata", machineConf.Metadata)
	if err != nil {
		return machineConf, tracing.MachineFailureSite(ctx, "machine.metadata", err)
	}

	if machineConf.Metadata == nil {
		machineConf.Metadata = make(map[string]string)
	}

	maps.Copy(machineConf.Metadata, parsedMetadata)

	services, err := command.DetermineServices(ctx, machineConf.Services)
	if err != nil {
		return machineConf, tracing.MachineFailureSite(ctx, "machine.services", err)
	}
	machineConf.Services = services

	if entrypoint := flag.GetString(ctx, "entrypoint"); entrypoint != "" {
		splitted, err := shlex.Split(entrypoint)
		if err != nil {
			return machineConf, tracing.WithWorkflowErrorCode(errors.Wrap(err, "invalid entrypoint"), tracing.WorkflowErrorMachineConfigurationInvalid)
		}
		machineConf.Init.Entrypoint = splitted
	}

	// default restart policy to always unless otherwise specified
	switch flag.GetString(ctx, "restart") {
	case "no":
		machineConf.Restart = &fly.MachineRestart{
			Policy: fly.MachineRestartPolicyNo,
		}
	case "on-fail":
		io := iostreams.FromContext(ctx)
		fmt.Fprintln(io.ErrOut, io.ColorScheme().Yellow("The 'on-fail' restart policy is deprecated. Use 'on-failure' instead."))
		machineConf.Restart = &fly.MachineRestart{
			Policy: fly.MachineRestartPolicyOnFailure,
		}
	case "on-failure":
		machineConf.Restart = &fly.MachineRestart{
			Policy: fly.MachineRestartPolicyOnFailure,
		}
	case "always":
		machineConf.Restart = &fly.MachineRestart{
			Policy: fly.MachineRestartPolicyAlways,
		}
	case "":
		if flag.IsSpecified(ctx, "restart") {
			// An empty policy was explicitly requested.
			machineConf.Restart = nil
		} else if machineConf.AutoDestroy {
			// Autodestroy only works when the restart policy is set to no, so unless otherwise specified, we set the restart policy to no.
			machineConf.Restart = &fly.MachineRestart{Policy: fly.MachineRestartPolicyNo}
		} else if !input.updating {
			// This is a new machine; apply the default.
			if machineConf.Schedule != "" {
				machineConf.Restart = &fly.MachineRestart{
					Policy: fly.MachineRestartPolicyOnFailure,
				}
			}
		}
	default:
		return machineConf, tracing.WithWorkflowErrorCode(errors.New("invalid restart provided"), tracing.WorkflowErrorMachineConfigurationInvalid)
	}

	machineConf.Mounts, err = command.DetermineMounts(ctx, input.appName, machineConf.Mounts, input.region)
	if err != nil {
		return machineConf, tracing.MachineFailureSite(ctx, "machine.mounts", err)
	}

	if input.imageOrPath != "" {
		img, err := command.DetermineImage(ctx, input.appName, input.imageOrPath)
		if err != nil {
			return machineConf, tracing.MachineFailureSite(ctx, "machine.image", err)
		}

		if container != nil {
			container.Image = img.String()
		} else {
			machineConf.Image = img.String()
		}
	}

	// Service updates
	for idx := range machineConf.Services {
		s := &machineConf.Services[idx]
		// Use the chance to port the deprecated field
		if machineConf.DisableMachineAutostart != nil {
			s.Autostart = new(!(*machineConf.DisableMachineAutostart))
			machineConf.DisableMachineAutostart = nil
		}

		if flag.IsSpecified(ctx, "autostop") {
			// We'll try to parse it as a boolean first for backward
			// compatibility. (strconv.ParseBool is what the pflag
			// library uses for booleans under the hood.)
			asString := flag.GetString(ctx, "autostop")
			if asBool, err := strconv.ParseBool(asString); err == nil {
				if asBool {
					s.Autostop = fly.Pointer(fly.MachineAutostopStop)
				} else {
					s.Autostop = fly.Pointer(fly.MachineAutostopOff)
				}
			} else {
				var value fly.MachineAutostop
				if err := value.UnmarshalText([]byte(asString)); err != nil {
					return nil, tracing.MachineFailureSite(ctx, "machine.autostop", err)
				}
				s.Autostop = new(value)
			}
		}

		if flag.IsSpecified(ctx, "autostart") {
			s.Autostart = new(flag.GetBool(ctx, "autostart"))
		}
	}

	applyStandbyForFlag(ctx, machineConf)

	machineConf.Files = mach.ApplyFileOverrides(machineConf.Files, machineFiles)

	return machineConf, nil
}

// applyStandbyForFlag handles the deprecated --standby-for. The flag never
// makes a Machine a standby; its empty form turns a Machine that already is
// one into a regular Machine.
func applyStandbyForFlag(ctx context.Context, machineConf *fly.MachineConfig) {
	if !flag.IsSpecified(ctx, "standby-for") || len(flag.GetStringSlice(ctx, "standby-for")) > 0 {
		return
	}
	machineConf.Standbys = nil
	delete(machineConf.Env, "FLY_STANDBY_FOR")
}
