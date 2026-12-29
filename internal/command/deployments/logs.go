package deployments

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

func newLogs() *cobra.Command {
	const (
		short = "Print a GitHub deployment's build and deploy logs"
		long  = `Print what a GitHub deployment's steps logged, oldest line first, each with the
step it's from. Without an ID, it's the app's latest deployment. To follow a
running one, wait for it with fly deployments show --wait, then read its logs:
the API limits how often an app's logs can be read. For the logs of the app
itself, use fly logs.`
	)

	cmd := newCommand("logs [id]", short, long, runLogs,
		flag.String{Name: "step", Description: "Only this step, by the name fly deployments show gives it, such as build"},
		flag.Int{Name: "limit", Description: "Print only this many of the last lines, from 1 to 5000 (default: all)"},
	)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  # All the logs of the latest deployment
  fly deployments logs -a my-app

  # The end of one deployment's build
  fly deployments logs 1234 -a my-app --step build --limit 50`

	return cmd
}

func runLogs(ctx context.Context) error {
	id, err := deploymentID(ctx)
	if err != nil {
		return err
	}
	query := uiex.DeploymentLogsQuery{Step: flag.GetString(ctx, "step")}
	if flag.IsSpecified(ctx, "limit") {
		if query.Limit, err = intFlag(ctx, "limit", 1, 5000); err != nil {
			return err
		}
	}

	logs, err := uiexutil.ClientFromContext(ctx).GetDeploymentLogs(ctx, appconfig.NameFromContext(ctx), id, query)
	if err != nil {
		return explainRead(ctx, err, id)
	}

	// Not an empty log: a script must be able to tell the two apart.
	if !logs.Available && deref(logs.UnavailableReason) != "expired" {
		return flyerr.WithSuggestion(
			fmt.Errorf("the logs of deployment %d aren't available right now", logs.DeploymentID),
			"Try again later.",
		)
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, logs)
	}

	for _, line := range logs.Lines {
		fmt.Fprintf(io.Out, "[%s] %s\n", line.Step, line.Message)
	}

	switch {
	case !logs.Available:
		fmt.Fprintf(io.ErrOut, "The logs of deployment %d are no longer kept.\n", logs.DeploymentID)
	case len(logs.Lines) == 0 && query.Step != "":
		fmt.Fprintf(io.ErrOut, "Deployment %d (%s) has no logs for step %s.\n", logs.DeploymentID, logs.Status, query.Step)
	case len(logs.Lines) == 0:
		fmt.Fprintf(io.ErrOut, "Deployment %d (%s) has no logs.\n", logs.DeploymentID, logs.Status)
	case logs.Truncated:
		fmt.Fprintln(io.ErrOut, "Older lines were left out.")
	}

	return nil
}

func newDiagnose() *cobra.Command {
	const (
		short = "Explain why a GitHub deployment failed"
		long  = `Print a Markdown brief on a GitHub deployment, written for whoever has to fix the
repository, a person or a coding agent: the failed step, its errors and the end of
its log, the files Fly.io generated, the repository settings, the last deployment
that worked and what to do next. Without an ID, it's the app's latest deployment.
For one that didn't fail, the brief is a short summary.`
	)

	cmd := newCommand("diagnose [id]", short, long, runDiagnose,
		flag.Int{Name: "lines", Default: 80, Description: "How many of the last log lines to include, from 0 to 500"},
	)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  # The latest deployment
  fly deployments diagnose -a my-app

  # One deployment, with more of its log
  fly deployments diagnose 1234 -a my-app --lines 300`

	return cmd
}

func runDiagnose(ctx context.Context) error {
	id, err := deploymentID(ctx)
	if err != nil {
		return err
	}
	lines, err := intFlag(ctx, "lines", 0, 500)
	if err != nil {
		return err
	}

	appName := appconfig.NameFromContext(ctx)
	brief, err := uiexutil.ClientFromContext(ctx).GetDeploymentDiagnosis(ctx, appName, id, lines)
	if err != nil {
		return explainRead(ctx, err, id)
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, map[string]string{"app": appName, "id": id, "diagnosis": brief})
	}
	fmt.Fprintln(io.Out, strings.TrimRight(brief, "\n"))

	return nil
}
