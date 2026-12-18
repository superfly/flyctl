// Package deployments implements the deployments command chain.
package deployments

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/format"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

// minWaitInterval spaces out the requests of show --wait: the API answers early
// on every change, and a busy step changes all the time.
var minWaitInterval = time.Second

func New() *cobra.Command {
	const (
		short = "Manage an app's GitHub deployments"
		long  = `Manage the deployments Fly.io runs from an app's GitHub repository, the ones on
the app's Deployments page in the dashboard: see their status, steps and logs,
start, retry or cancel one, and change the repository settings. Deployments made
with fly deploy aren't here; fly releases lists the releases of both.

Reading needs a token that can read the app, such as one from fly tokens create
readonly. Changing anything needs one that can deploy it, such as one from fly
tokens create deploy.`
	)

	cmd := command.New("deployments", short, long, nil)
	cmd.Aliases = []string{"deployment"}

	cmd.AddCommand(
		newList(),
		newShow(),
		newLogs(),
		newDiagnose(),
		newCreate(),
		newRetry(),
		newCancel(),
		newSource(),
	)

	return cmd
}

// newCommand returns a subcommand with what they all share: a session, an app
// and JSON output.
func newCommand(usage, short, long string, fn command.Runner, flags ...flag.Flag) *cobra.Command {
	cmd := command.New(usage, short, long, fn, command.RequireSession, command.RequireAppName)
	cmd.Args = cobra.NoArgs
	flag.Add(cmd, flag.App(), flag.AppConfig(), flag.JSONOutput())
	flag.Add(cmd, flags...)

	return cmd
}

func newList() *cobra.Command {
	const (
		short = "List the app's GitHub deployments"
		long  = `List the app's GitHub deployments, newest first. Each row shows the deployment's
ID, status, what started it, the commit and when it started. A failed deployment
also shows the step that failed, and a running one the step it's on. For older
ones, pass the last ID of the list to --before.`
	)

	cmd := newCommand("list", short, long, runList,
		flag.Int{Name: "limit", Default: 20, Description: "How many deployments to list, from 1 to 100"},
		flag.Int{Name: "before", Description: "Only deployments older than the one with this ID"},
	)
	cmd.Aliases = []string{"ls"}
	cmd.Example = `  fly deployments list -a my-app

  # The next page, when the last ID was 1234
  fly deployments list -a my-app --before 1234

  # As JSON
  fly deployments list -a my-app --limit 5 --json`

	return cmd
}

func runList(ctx context.Context) error {
	limit, err := intFlag(ctx, "limit", 1, 100)
	if err != nil {
		return err
	}
	before := flag.GetInt(ctx, "before")
	if flag.IsSpecified(ctx, "before") && before < 1 {
		return fmt.Errorf("--before is a deployment ID, not %d", before)
	}

	appName := appconfig.NameFromContext(ctx)
	page, err := uiexutil.ClientFromContext(ctx).ListDeployments(ctx, appName, limit, int64(before))
	if err != nil {
		return explainRead(ctx, err, "")
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		if page.Deployments == nil {
			page.Deployments = []uiex.DeploymentSummary{}
		}

		return render.JSON(io.Out, page.Deployments)
	}

	if len(page.Deployments) == 0 {
		if before > 0 {
			fmt.Fprintf(io.Out, "%s has no GitHub deployments before %d.\n", appName, before)
		} else {
			fmt.Fprintf(io.Out, "%s has no GitHub deployments. For the releases made with fly deploy, run fly releases -a %s\n", appName, appName)
		}

		return nil
	}

	rows := make([][]string, 0, len(page.Deployments))
	for _, d := range page.Deployments {
		rows = append(rows, []string{
			strconv.FormatInt(d.ID, 10),
			statusText(&d),
			triggerText(d.Trigger),
			truncate(whatText(&d), 60),
			format.RelativeTime(d.CreatedAt),
		})
	}
	if err := render.Table(io.Out, "", rows, "ID", "Status", "Trigger", "Deployed", "Created"); err != nil {
		return err
	}

	if page.NextBefore != nil {
		hint := fmt.Sprintf("fly deployments list -a %s --before %d", appName, *page.NextBefore)
		if flag.IsSpecified(ctx, "limit") {
			hint += fmt.Sprintf(" --limit %d", limit)
		}
		fmt.Fprintf(io.Out, "Older deployments: %s\n", hint)
	}

	return nil
}

func newShow() *cobra.Command {
	const (
		short = "Show a GitHub deployment's status, steps and errors"
		long  = `Show a GitHub deployment: its status, commit, release, steps and errors. Without an
ID, it shows the app's latest one. --wait waits until a running deployment
finishes, or needs someone to confirm its plan in the dashboard. It then exits
with status 1 unless the deployment is complete, so a script can tell. Without
--wait, the command succeeds whatever the deployment's status is. --json also has
the content of the files Fly.io generated for the build.`
	)

	cmd := newCommand("show [id]", short, long, runShow,
		flag.Bool{Name: "wait", Description: "Wait for a running deployment to finish, and exit with status 1 unless it completes"},
	)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  # The latest deployment
  fly deployments show -a my-app

  # Wait for a deployment to finish, then print it as JSON
  fly deployments show 1234 -a my-app --wait --json`

	return cmd
}

func runShow(ctx context.Context) error {
	id, err := deploymentID(ctx)
	if err != nil {
		return err
	}

	client := uiexutil.ClientFromContext(ctx)
	appName := appconfig.NameFromContext(ctx)
	deployment, err := client.GetDeployment(ctx, appName, id, 0)
	if err != nil {
		return explainRead(ctx, err, id)
	}
	wait := flag.GetBool(ctx, "wait")
	if wait {
		if deployment, err = waitForDeployment(ctx, appName, deployment); err != nil {
			return explainRead(ctx, err, id)
		}
	}
	if err := showDeployment(ctx, deployment); err != nil {
		return err
	}
	if wait && deployment.Status != uiex.DeploymentStatusComplete {
		return &flyerr.ExitCodeError{Code: 1}
	}

	return nil
}

// waitForDeployment follows the deployment it was given by its ID, so a newer
// one doesn't take its place when the user asked for the latest.
func waitForDeployment(ctx context.Context, appName string, deployment *uiex.Deployment) (*uiex.Deployment, error) {
	io := iostreams.FromContext(ctx)
	client := uiexutil.ClientFromContext(ctx)
	id := strconv.FormatInt(deployment.ID, 10)

	if isWaiting(deployment) {
		fmt.Fprintf(io.ErrOut, "Waiting for deployment %s to finish (Ctrl-C stops waiting, not the deployment)\n", id)
	}

	step, failures := "", 0
	for isWaiting(deployment) {
		if now := deref(deployment.CurrentStep); now != step {
			step = now
			if step != "" {
				fmt.Fprintf(io.ErrOut, "Deployment %s: %s\n", id, step)
			}
		}

		started := time.Now()
		next, err := client.GetDeployment(ctx, appName, id, uiex.MaxDeploymentWait)
		if err != nil {
			failures++
			delay, transient := waitRetryDelay(err, failures)
			if !transient || failures > maxWaitFailures || ctx.Err() != nil {
				return nil, err
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}

			continue
		}
		failures = 0
		deployment = next

		if deployment.Status != uiex.DeploymentStatusRunning {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(minWaitInterval - time.Since(started)):
		}
	}

	return deployment, nil
}

// maxWaitFailures is how many requests in a row show --wait lets fail before it
// gives up: the deployment goes on whatever happens to a request about it.
const maxWaitFailures = 3

// waitRetryDelay reports whether a failed request of show --wait is worth
// another try, and how long to wait first: the API was busy or broken, or the
// connection failed. A refused request would be refused again.
func waitRetryDelay(err error, failures int) (time.Duration, bool) {
	delay := time.Duration(failures) * minWaitInterval

	var apiErr *uiex.DeploymentsError
	if errors.As(err, &apiErr) {
		transient := apiErr.StatusCode == http.StatusTooManyRequests || apiErr.StatusCode >= http.StatusInternalServerError

		return max(delay, apiErr.RetryAfter), transient
	}

	return delay, !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

func isWaiting(d *uiex.Deployment) bool {
	return d.Status == uiex.DeploymentStatusRunning && !needsConfirmation(&d.DeploymentSummary)
}

func needsConfirmation(d *uiex.DeploymentSummary) bool {
	return deref(d.PlanStatus) == uiex.DeploymentPlanAwaitingConfirmation
}

func showDeployment(ctx context.Context, d *uiex.Deployment) error {
	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, d)
	}

	printSummary(io.Out, d)

	if len(d.Steps) > 0 {
		rows := make([][]string, 0, len(d.Steps))
		for _, step := range d.Steps {
			duration := ""
			if step.DurationSeconds != nil {
				duration = fmt.Sprintf("%.1fs", *step.DurationSeconds)
			}
			rows = append(rows, []string{step.Name, step.Status, duration, step.Description})
		}
		fmt.Fprintln(io.Out)
		if err := render.Table(io.Out, "", rows, "Step", "Status", "Duration", "Description"); err != nil {
			return err
		}
	}

	for _, e := range d.Errors {
		fmt.Fprintf(io.Out, "Error in %s: %s\n", e.Step, strings.TrimSpace(e.Message))
		if stderr := strings.TrimSpace(deref(e.Stderr)); stderr != "" {
			fmt.Fprintln(io.Out, stderr)
		}
	}

	switch {
	case needsConfirmation(&d.DeploymentSummary):
		fmt.Fprintf(io.Out, "This first launch waits for someone to confirm its plan: %s\n", d.DashboardURL)
	case d.Status == "failed":
		fmt.Fprintf(io.Out, "To see what to fix: fly deployments diagnose %d -a %s\n", d.ID, d.App)
	}

	return nil
}

func printSummary(w io.Writer, d *uiex.Deployment) {
	line := func(label, value string) {
		if value != "" {
			fmt.Fprintf(w, "%-13s%s\n", label+":", value)
		}
	}

	line("Deployment", strconv.FormatInt(d.ID, 10))
	line("App", d.App)
	line("Status", statusText(&d.DeploymentSummary))
	if d.Failure != nil {
		line("Failure", d.Failure.Title)
	}
	line("Trigger", triggerText(d.Trigger))
	line("Repository", deref(d.Git.Repository))
	if d.Image != nil {
		line("Image", *d.Image)
	} else {
		line("Commit", whatText(&d.DeploymentSummary))
		line("Author", deref(d.Git.CommitAuthor))
	}
	if d.Release != nil {
		line("Release", fmt.Sprintf("v%d", d.Release.Version))
	}
	line("Created", format.Time(d.CreatedAt))
	paths := make([]string, 0, len(d.GeneratedFiles))
	for _, file := range d.GeneratedFiles {
		paths = append(paths, file.Path)
	}
	line("Generated", strings.Join(paths, ", "))
	line("Dashboard", d.DashboardURL)
}

func statusText(d *uiex.DeploymentSummary) string {
	step := ""
	switch {
	case needsConfirmation(d):
		step = "awaiting confirmation"
	case d.Failure != nil:
		step = deref(d.Failure.Step)
	default:
		step = deref(d.CurrentStep)
	}
	if step == "" {
		return d.Status
	}

	return fmt.Sprintf("%s (%s)", d.Status, step)
}

// triggers words the common ones. --json has them as the API names them.
var triggers = map[string]string{
	"webhook:github":      "push to GitHub",
	"launch":              "first launch",
	"ui:retry":            "retry (dashboard)",
	"ui:deployments_page": "deploy now (dashboard)",
	"api":                 "deploy now (API)",
	"api:launch":          "first launch (API)",
	"api:retry":           "retry (API)",
	"api:image":           "image (API)",
}

func triggerText(trigger *string) string {
	return cmp.Or(triggers[deref(trigger)], deref(trigger))
}

// whatText is what was deployed: the image, or the commit and the first line of
// its message. Until the deployment checks the commit out, only its ref is known.
func whatText(d *uiex.DeploymentSummary) string {
	if d.Image != nil {
		return *d.Image
	}

	commit := cmp.Or(deref(d.Git.Commit), deref(d.Git.Ref))
	if isSHA(commit) {
		commit = commit[:7]
	}
	message, _, _ := strings.Cut(strings.TrimSpace(deref(d.Git.CommitMessage)), "\n")

	return strings.TrimSpace(commit + " " + message)
}

func isSHA(s string) bool {
	return len(s) == 40 && strings.Trim(s, "0123456789abcdef") == ""
}

func truncate(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}

	return string(runes[:n-1]) + "…"
}

func deref(s *string) string {
	if s == nil {
		return ""
	}

	return *s
}

// deploymentID returns the deployment the user named, or the latest one. Only a
// number or latest is an ID: the API has other routes under the same path, such
// as source.
func deploymentID(ctx context.Context) (string, error) {
	id := cmp.Or(flag.FirstArg(ctx), uiex.LatestDeployment)
	if id == uiex.LatestDeployment {
		return id, nil
	}
	if n, err := strconv.ParseInt(id, 10, 64); err != nil || n < 1 {
		return "", fmt.Errorf("%q isn't a deployment ID. Pass a number from fly deployments list, or latest", id)
	}

	return id, nil
}

func intFlag(ctx context.Context, name string, low, high int) (int, error) {
	n := flag.GetInt(ctx, name)
	if n < low || n > high {
		return 0, fmt.Errorf("--%s must be from %d to %d, not %d", name, low, high, n)
	}

	return n, nil
}
