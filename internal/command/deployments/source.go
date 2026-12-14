package deployments

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func newSource() *cobra.Command {
	const (
		short = "Manage the GitHub repository settings an app deploys from"
		long  = `Show or change the settings of the GitHub repository linked to the app: which
branch deploys, whether every push deploys, and where the app's code and fly.toml
are in the repository. Linking a repository is done from the dashboard.`
	)

	cmd := command.New("source", short, long, nil)
	cmd.AddCommand(newSourceShow(), newSourceUpdate())

	return cmd
}

func newSourceShow() *cobra.Command {
	const (
		short = "Show the app's GitHub repository settings"
		long  = `Show the GitHub repository linked to the app and the settings that decide what its
next deployment builds: the branch, whether a push to it deploys, the working
directory and the path of fly.toml.`
	)

	cmd := newCommand("show", short, long, runSourceShow)
	cmd.Example = `  fly deployments source show -a my-app
  fly deployments source show -a my-app --json`

	return cmd
}

func runSourceShow(ctx context.Context) error {
	source, err := uiexutil.ClientFromContext(ctx).GetDeploymentSource(ctx, appconfig.NameFromContext(ctx))
	if err != nil {
		return explainSource(ctx, err)
	}

	return showSource(ctx, source)
}

func newSourceUpdate() *cobra.Command {
	const (
		short = "Change the app's GitHub repository settings"
		long  = `Change which branch deploys, whether every push to it deploys, or where the app's
code and fly.toml are in the repository. Settings you leave out stay as they are,
and an empty value goes back to the default. A new path must exist in the
repository. The change applies from the next deployment, and doesn't start one.`
	)

	cmd := newCommand("update", short, long, runSourceUpdate,
		flag.String{Name: "branch", Description: "The branch to deploy (default: the repository's default branch)"},
		flag.Bool{Name: "auto-deploy", Description: "Deploy on every push to the branch. --auto-deploy=false turns it off"},
		flag.String{Name: "working-directory", Description: "The app's directory in the repository (default: the top one)"},
		flag.String{Name: "config-path", Description: "The path of fly.toml in the repository, from the working directory (default: fly.toml)"},
		// It asks nothing: the flags already say exactly what changes.
		flag.YesNoop(),
	)
	cmd.Example = `  # Deploy pushes to the production branch
  fly deployments source update -a my-app --branch production --auto-deploy

  # Stop deploying on push
  fly deployments source update -a my-app --auto-deploy=false

  # An app in a monorepo
  fly deployments source update -a my-app --working-directory apps/web --config-path fly.staging.toml`

	return cmd
}

func runSourceUpdate(ctx context.Context) error {
	var in uiex.UpdateDeploymentSourceRequest
	for name, field := range map[string]**string{
		"branch":            &in.Branch,
		"working-directory": &in.WorkingDirectory,
		"config-path":       &in.ConfigPath,
	} {
		if flag.IsSpecified(ctx, name) {
			value := flag.GetString(ctx, name)
			*field = &value
		}
	}
	if flag.IsSpecified(ctx, "auto-deploy") {
		value := flag.GetBool(ctx, "auto-deploy")
		in.AutoDeploy = &value
	}
	if in == (uiex.UpdateDeploymentSourceRequest{}) {
		return errors.New("nothing to change: pass --branch, --auto-deploy, --working-directory or --config-path")
	}

	source, err := uiexutil.ClientFromContext(ctx).UpdateDeploymentSource(ctx, appconfig.NameFromContext(ctx), in)
	if err != nil {
		if !isNotFound(err) {
			return explain(err, cliWordsSource)
		}

		return explainWrite(ctx, err, "")
	}

	return showSource(ctx, source)
}

func showSource(ctx context.Context, source *uiex.DeploymentSource) error {
	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, source)
	}

	orDefault := func(value *string, def string) string {
		if deref(value) == "" {
			return def
		}

		return *value
	}
	autoDeploy := "off"
	if source.AutoDeploy {
		autoDeploy = "on"
	}

	fmt.Fprintf(io.Out, "Repository:         %s\n", source.Repository)
	fmt.Fprintf(io.Out, "Branch:             %s\n", orDefault(source.Branch, "the repository's default branch"))
	fmt.Fprintf(io.Out, "Deploy on push:     %s\n", autoDeploy)
	fmt.Fprintf(io.Out, "Working directory:  %s\n", orDefault(source.WorkingDirectory, "the top of the repository"))
	fmt.Fprintf(io.Out, "Config path:        %s\n", orDefault(source.ConfigPath, "fly.toml"))

	return nil
}
