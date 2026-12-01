// Package root implements the root command.
package root

import (
	"context"
	"log"
	"os"
	"path/filepath"

	"github.com/olekukonko/tablewriter/tw"
	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/flyctl"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/agent"
	"github.com/superfly/flyctl/internal/command/apps"
	"github.com/superfly/flyctl/internal/command/auth"
	"github.com/superfly/flyctl/internal/command/certificates"
	"github.com/superfly/flyctl/internal/command/checks"
	"github.com/superfly/flyctl/internal/command/config"
	"github.com/superfly/flyctl/internal/command/console"
	"github.com/superfly/flyctl/internal/command/consul"
	"github.com/superfly/flyctl/internal/command/create"
	"github.com/superfly/flyctl/internal/command/curl"
	"github.com/superfly/flyctl/internal/command/dashboard"
	"github.com/superfly/flyctl/internal/command/deploy"
	"github.com/superfly/flyctl/internal/command/destroy"
	"github.com/superfly/flyctl/internal/command/dig"
	"github.com/superfly/flyctl/internal/command/docs"
	"github.com/superfly/flyctl/internal/command/doctor"
	"github.com/superfly/flyctl/internal/command/extensions"
	"github.com/superfly/flyctl/internal/command/feedback"
	"github.com/superfly/flyctl/internal/command/history"
	"github.com/superfly/flyctl/internal/command/image"
	"github.com/superfly/flyctl/internal/command/incidents"
	"github.com/superfly/flyctl/internal/command/info"
	"github.com/superfly/flyctl/internal/command/ips"
	"github.com/superfly/flyctl/internal/command/jobs"
	"github.com/superfly/flyctl/internal/command/launch"
	"github.com/superfly/flyctl/internal/command/logs"
	"github.com/superfly/flyctl/internal/command/machine"
	"github.com/superfly/flyctl/internal/command/mcp"
	"github.com/superfly/flyctl/internal/command/metrics"
	"github.com/superfly/flyctl/internal/command/move"
	"github.com/superfly/flyctl/internal/command/mpg"
	"github.com/superfly/flyctl/internal/command/open"
	"github.com/superfly/flyctl/internal/command/orgs"
	"github.com/superfly/flyctl/internal/command/ping"
	"github.com/superfly/flyctl/internal/command/platform"
	"github.com/superfly/flyctl/internal/command/postgres"
	"github.com/superfly/flyctl/internal/command/proxy"
	"github.com/superfly/flyctl/internal/command/redis"
	"github.com/superfly/flyctl/internal/command/regions"
	"github.com/superfly/flyctl/internal/command/registry"
	"github.com/superfly/flyctl/internal/command/releases"
	"github.com/superfly/flyctl/internal/command/resume"
	"github.com/superfly/flyctl/internal/command/scale"
	"github.com/superfly/flyctl/internal/command/secrets"
	"github.com/superfly/flyctl/internal/command/services"
	"github.com/superfly/flyctl/internal/command/settings"
	"github.com/superfly/flyctl/internal/command/setup"
	"github.com/superfly/flyctl/internal/command/skills"
	"github.com/superfly/flyctl/internal/command/sprites"
	"github.com/superfly/flyctl/internal/command/ssh"
	"github.com/superfly/flyctl/internal/command/status"
	"github.com/superfly/flyctl/internal/command/storage"
	"github.com/superfly/flyctl/internal/command/suspend"
	"github.com/superfly/flyctl/internal/command/synthetics"
	"github.com/superfly/flyctl/internal/command/tokens"
	tracecmd "github.com/superfly/flyctl/internal/command/trace"
	"github.com/superfly/flyctl/internal/command/version"
	"github.com/superfly/flyctl/internal/command/volumes"
	"github.com/superfly/flyctl/internal/command/wireguard"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/internal/flyutil"
)

// New initializes and returns a reference to a new root command.
func New() *cobra.Command {
	const (
		long = `flyctl (fly) is the command line interface for Fly.io: create, deploy and
run apps, Machines, volumes, databases and the rest of your Fly.io resources.

To get started, log in with ` + "`fly auth login`" + ` (or create an account with
` + "`fly auth signup`" + `), then run ` + "`fly launch`" + ` in your project's directory to
create an app and deploy it. Deploy later changes with ` + "`fly deploy`" + `.

In CI and other places without a browser, set ` + "`FLY_API_TOKEN`" + ` to a token from
` + "`fly tokens create deploy`" + `. An exported ` + "`FLY_ACCESS_TOKEN`" + ` takes
precedence; if it's empty, ` + "`FLY_API_TOKEN`" + ` is ignored.

Most commands that ask for confirmation take ` + "`--yes`" + ` to skip it, and many
take ` + "`--json`" + ` for machine-readable output. Setting ` + "`FLY_NO_PROMPT=1`" + ` turns
prompts off, even in a terminal: commands that need an answer fail, but some
go ahead with their default instead, so pass the flags for choices that
matter.`
		short = "The Fly.io command line interface"
	)

	exePath, err := os.Executable()
	var exe string
	if err != nil {
		log.Printf("WARN: failed to find executable, error=%q", err)
		exe = "fly"
	} else {
		exe = filepath.Base(exePath)
	}

	root := command.New(exe, short, long, run)
	root.Version = buildinfo.Version().String()
	root.PersistentPreRun = func(cmd *cobra.Command, args []string) {
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
	}

	fs := root.PersistentFlags()
	_ = fs.StringP(flagnames.AccessToken, "t", "", "Fly.io API token to use, overriding FLY_ACCESS_TOKEN, FLY_API_TOKEN and the saved login")
	_ = fs.BoolP(flagnames.Verbose, "", false, "Verbose output")
	_ = fs.BoolP(flagnames.Debug, "", false, "Print additional logs and traces")

	flyctl.InitConfig()

	root.AddCommand(
		group(apps.New(), "deploy"),
		group(machine.New(), "deploy"),
		version.New(),
		tracecmd.New(),
		group(orgs.New(), "acl"),
		group(auth.New(), "acl"),
		group(platform.New(), "more_help"),
		group(docs.New(), "more_help"),
		group(releases.New(), "upkeep"),
		group(deploy.New().Command, "deploy"),
		group(history.New(), "upkeep"),
		group(status.New(), "deploy"),
		group(logs.New(), "upkeep"),
		group(doctor.New(), "more_help"),
		group(feedback.New(), "more_help"),
		group(dig.New(), "upkeep"),
		group(volumes.New(), "configuring"),
		agent.New(),
		group(image.New(), "configuring"),
		group(incidents.New(), "upkeep"),
		group(ping.New(), "upkeep"),
		group(proxy.New(), "upkeep"),
		group(postgres.New(), "dbs_and_extensions"),
		group(mcp.New(), "upkeep"),
		group(setup.New(), "more_help"),
		group(skills.New(), "more_help"),
		group(mpg.New(), "dbs_and_extensions"),
		group(sprites.New(), "deploy"),
		group(ips.New(), "configuring"),
		group(secrets.New(), "configuring"),
		group(ssh.New(), "upkeep"),
		group(ssh.NewSFTP(), "upkeep"),
		group(redis.New(), "dbs_and_extensions"),
		group(registry.New(), "upkeep"),
		group(checks.New(), "upkeep"),
		group(launch.New(), "deploy"),
		group(info.New(), "upkeep"),
		jobs.New(),
		group(services.New(), "upkeep"),
		group(config.New(), "configuring"),
		group(scale.New(), "configuring"),
		group(tokens.New(), "acl"),
		group(extensions.New(), "dbs_and_extensions"),
		group(consul.New(), "dbs_and_extensions"),
		group(certificates.New(), "configuring"),
		group(dashboard.New(), "upkeep"),
		group(wireguard.New(), "upkeep"),
		group(console.New(), "upkeep"),
		settings.New(),
		group(storage.New(), "dbs_and_extensions"),
		metrics.New(),
		synthetics.New(),
		curl.New(),    // TODO: deprecate
		open.New(),    // TODO: deprecate
		create.New(),  // TODO: deprecate
		destroy.New(), // TODO: deprecate
		move.New(),    // TODO: deprecate
		suspend.New(), // TODO: deprecate
		resume.New(),  // TODO: deprecate

		regions.New(), // TODO: deprecate
	)

	// if os.Getenv("DEV") != "" {
	// 	newCommands = append(newCommands, services.New())
	// }

	// root.SetHelpCommand(help.New(root))
	// root.RunE = help.NewRootHelp().RunE

	root.AddGroup(&cobra.Group{
		ID:    "deploy",
		Title: "Deploying apps & machines",
	})
	root.AddGroup(&cobra.Group{
		ID:    "configuring",
		Title: "Configuration & scaling",
	})
	root.AddGroup(&cobra.Group{
		ID:    "upkeep",
		Title: "Monitoring & operating apps",
	})
	root.AddGroup(&cobra.Group{
		ID:    "dbs_and_extensions",
		Title: "Databases & extensions",
	})
	root.AddGroup(&cobra.Group{
		ID:    "acl",
		Title: "Access control",
	})
	root.AddGroup(&cobra.Group{
		ID:    "more_help",
		Title: "Help & troubleshooting",
	})

	return root
}

// importantCommands are listed, with their summaries, when fly runs with no
// arguments. Logged-out users see loginCommands first.
var importantCommands = [][]string{
	{"launch"},
	{"deploy"},
	{"status"},
	{"logs"},
	{"apps"},
	{"machines"},
	{"sprites"},
}

// shortSummaries replace a command's Short on the start page when it's too
// long to fit in 80 columns there.
var shortSummaries = map[string]string{
	"sprites": "Persistent Linux environments for development and agents",
}

// startPageSummary returns the summary bare fly lists for c.
func startPageSummary(c *cobra.Command) string {
	if s, ok := shortSummaries[c.Name()]; ok {
		return s
	}
	return c.Short
}

// loginCommands lead the list when no one is logged in.
var loginCommands = [][]string{
	{"auth", "login"},
	{"auth", "signup"},
}

// importantCommandWidth is the column the summaries of importantCommands
// start at, after a two-space indent.
const importantCommandWidth = 16

// run handles fly with no arguments. It prints a short start page, not the
// full help: `fly help` has the command list and the CI and agent notes.
// It makes no API calls, so it works offline and returns at once.
func run(ctx context.Context) error {
	cmd := command.FromContext(ctx)
	name := cmd.Name()

	cmd.Printf("%s is the command line interface for Fly.io.\n\n", name)

	var paths [][]string
	if flyutil.ClientFromContext(ctx).Authenticated() {
		cmd.Println("Common commands:")
		paths = importantCommands
	} else {
		cmd.Println("You're not logged in. Get started with:")
		paths = append(append([][]string{}, loginCommands...), importantCommands...)
	}

	for _, path := range paths {
		c, _, err := cmd.Traverse(path)
		if err != nil {
			panic(err)
		}
		cmd.Printf("  %s %s\n", tw.PadRight(c.CommandPath(), " ", importantCommandWidth), startPageSummary(c))
	}

	cmd.Println()
	cmd.Printf("Run `%s help` for every command, plus notes on tokens, --yes, --json and\n", name)
	cmd.Printf("FLY_NO_PROMPT for CI and coding agents. Run `%s <command> --help` for details.\n", name)
	cmd.Println()
	cmd.Println("Docs:      https://fly.io/docs")
	cmd.Println("Community: https://community.fly.io")
	cmd.Println()
	cmd.Printf("%s v%s\n", buildinfo.Name(), buildinfo.Version())

	return nil
}

func group(cmd *cobra.Command, id string) *cobra.Command {
	cmd.GroupID = id

	return cmd
}
