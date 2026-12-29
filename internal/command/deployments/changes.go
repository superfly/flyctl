package deployments

import (
	"context"
	"fmt"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func newCreate() *cobra.Command {
	const (
		short = "Deploy the app's GitHub repository now"
		long  = `Start a deployment of the app's GitHub repository, like Deploy now in the
dashboard. It deploys the branch in the repository settings (see fly deployments
source show), or the branch or commit in --ref. The command returns once the
deployment starts; fly deployments show --wait waits for it to finish.

The repository must already be linked and launched from the dashboard. While
another deployment is running, this fails unless you pass --replace, which stops
the running one. To deploy local code or an image, use fly deploy.`
	)

	cmd := newCommand("create", short, long, runCreate,
		flag.String{Name: "ref", Description: "The branch or full commit SHA to deploy (default: the branch in the repository settings)"},
		flag.Bool{Name: "replace", Description: "Stop the running deployment, if there is one"},
		flag.Yes(),
	)
	cmd.Example = `  # Deploy the branch in the repository settings
  fly deployments create -a my-app

  # Deploy another branch without asking, in place of a running deployment
  fly deployments create -a my-app --ref my-branch --replace --yes`

	return cmd
}

func runCreate(ctx context.Context) error {
	appName := appconfig.NameFromContext(ctx)
	in := uiex.CreateDeploymentRequest{Ref: flag.GetString(ctx, "ref"), Replace: flag.GetBool(ctx, "replace")}

	question := fmt.Sprintf("Deploy %s from its GitHub repository", appName)
	if in.Ref != "" {
		question += " at " + in.Ref
	}
	if in.Replace {
		question += ", and stop its running deployment if there is one"
	}
	if ok, err := confirm(ctx, question+"?"); !ok {
		return err
	}

	deployment, err := uiexutil.ClientFromContext(ctx).CreateDeployment(ctx, appName, in)
	if err != nil {
		return explainWrite(ctx, err, "")
	}

	return printStarted(ctx, deployment)
}

func newRetry() *cobra.Command {
	const (
		short = "Run a finished GitHub deployment again"
		long  = `Start a new deployment of what a finished one deployed: the same commit, or the
same image and fly.toml. Pass the deployment's ID, or latest. It fails while
another deployment of the app is running. The command returns once the new
deployment starts. To deploy newer commits, use fly deployments create.`
	)

	cmd := newCommand("retry <id>", short, long, runRetry, flag.Yes())
	cmd.Args = cobra.ExactArgs(1)
	cmd.Example = `  fly deployments retry 1234 -a my-app

  # The latest deployment, without asking
  fly deployments retry latest -a my-app --yes`

	return cmd
}

func runRetry(ctx context.Context) error {
	id, err := deploymentID(ctx)
	if err != nil {
		return err
	}

	appName := appconfig.NameFromContext(ctx)
	id, ok, err := confirmDeployment(ctx, id, "Retry %s of %s?")
	if !ok {
		return err
	}

	deployment, err := uiexutil.ClientFromContext(ctx).RetryDeployment(ctx, appName, id)
	if err != nil {
		return explainWrite(ctx, err, id)
	}

	return printStarted(ctx, deployment)
}

func newCancel() *cobra.Command {
	const (
		short = "Stop a running GitHub deployment"
		long  = `Stop a running deployment. Pass its ID, or latest. It fails if the deployment
already finished. Stopping one doesn't undo what it already did: if it got as far
as updating Machines, the app can be left with some Machines on the new release,
until the next deployment.`
	)

	cmd := newCommand("cancel <id>", short, long, runCancel, flag.Yes())
	cmd.Args = cobra.ExactArgs(1)
	cmd.Example = `  fly deployments cancel 1234 -a my-app

  # The latest deployment, without asking
  fly deployments cancel latest -a my-app --yes`

	return cmd
}

func runCancel(ctx context.Context) error {
	id, err := deploymentID(ctx)
	if err != nil {
		return err
	}

	appName := appconfig.NameFromContext(ctx)
	id, ok, err := confirmDeployment(ctx, id, "Stop %s of %s?")
	if !ok {
		return err
	}

	deployment, err := uiexutil.ClientFromContext(ctx).CancelDeployment(ctx, appName, id)
	if err != nil {
		return explainWrite(ctx, err, id)
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, deployment)
	}
	fmt.Fprintf(io.Out, "Deployment %d of %s is %s.\n", deployment.ID, appName, deployment.Status)

	return nil
}

func printStarted(ctx context.Context, d *uiex.Deployment) error {
	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, d)
	}

	fmt.Fprintf(io.Out, "Deployment %d of %s started: %s\n", d.ID, d.App, d.DashboardURL)
	fmt.Fprintf(io.Out, "Wait for it to finish: fly deployments show %d -a %s --wait\n", d.ID, d.App)

	return nil
}

// confirmDeployment asks about the deployment id, saying what it deployed, and
// returns the ID to act on. The answer is about the deployment in the question,
// so latest becomes its ID: a push can start a newer one in the meantime.
func confirmDeployment(ctx context.Context, id, question string) (string, bool, error) {
	if flag.GetYes(ctx) {
		return id, true, nil
	}

	appName := appconfig.NameFromContext(ctx)
	name := "deployment " + id
	if iostreams.FromContext(ctx).IsInteractive() {
		deployment, err := uiexutil.ClientFromContext(ctx).GetDeployment(ctx, appName, id, 0)
		if err != nil {
			return "", false, explainRead(ctx, err, id)
		}
		id = strconv.FormatInt(deployment.ID, 10)
		name = fmt.Sprintf("deployment %s (%s)", id, truncate(whatText(&deployment.DeploymentSummary), 60))
	}
	ok, err := confirm(ctx, fmt.Sprintf(question, name, appName))

	return id, ok, err
}

// confirm reports whether to go ahead: --yes was passed or the user agreed.
func confirm(ctx context.Context, question string) (bool, error) {
	if flag.GetYes(ctx) {
		return true, nil
	}

	ok, err := prompt.Confirm(ctx, question)
	if prompt.IsNonInteractive(err) {
		return false, prompt.NonInteractiveError("--yes flag must be specified when not running interactively")
	}

	return ok, err
}
