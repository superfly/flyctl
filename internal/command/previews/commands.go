package previews

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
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
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

// Each request waits at most this long, under the timeout of the proxy in
// front of the API (which answers 504 for a wait of 60 seconds); longer waits
// ask again.
const maxWaitPerRequest = 30 * time.Second

// appCommand is a previews subcommand of an app.
func appCommand(usage, short, long string, fn command.Runner, flags ...flag.Flag) *cobra.Command {
	cmd := command.New(usage, short, long, fn, command.RequireSession, command.RequireAppName)
	flag.Add(cmd, append([]flag.Flag{flag.App(), flag.AppConfig(), flag.JSONOutput()}, flags...)...)
	return cmd
}

func newList() *cobra.Command {
	cmd := appCommand("list", "List the app's open previews",
		"List the app's open pull request previews, newest pull request first.", runList)
	cmd.Aliases = []string{"ls"}
	cmd.Args = cobra.NoArgs
	return cmd
}

func runList(ctx context.Context) error {
	appName := appconfig.NameFromContext(ctx)
	previews, err := uiexutil.ClientFromContext(ctx).ListPreviews(ctx, appName)
	if err != nil {
		return err
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, previews)
	}

	if len(previews) == 0 {
		fmt.Fprintf(io.Out, "%s has no open previews.\n", appName)
		return nil
	}

	rows := make([][]string, 0, len(previews))
	for _, p := range previews {
		rows = append(rows, []string{
			fmt.Sprintf("#%d", p.PRNumber),
			stateLabel(&p),
			deref(p.HeadRef),
			firstURL(p.URLs),
			format.RelativeTime(p.UpdatedAt.Time),
		})
	}

	return render.Table(io.Out, "", rows, "PR", "State", "Branch", "URL", "Updated")
}

func newShow() *cobra.Command {
	cmd := appCommand("show <pr>", "Show a preview and its latest build",
		`Show a preview: its state, URLs, and its latest build's steps with their
errors. With --wait, a preview still building answers once it settles (ready,
failed, waiting for approval) or when the wait runs out.`, runShow,
		flag.Duration{Name: "wait", Description: "Wait up to this long for a build in progress to settle, e.g. 5m"},
	)
	cmd.Args = cobra.ExactArgs(1)

	return cmd
}

func runShow(ctx context.Context) error {
	appName := appconfig.NameFromContext(ctx)
	pr, err := prArg(ctx)
	if err != nil {
		return err
	}

	preview, err := waitForPreview(ctx, appName, pr, flag.GetDuration(ctx, "wait"))
	if err != nil {
		return err
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, preview)
	}

	printPreview(io, preview)

	return nil
}

// waitForPreview asks for the preview until it settles or wait runs out.
func waitForPreview(ctx context.Context, appName string, pr int, wait time.Duration) (*uiex.Preview, error) {
	client := uiexutil.ClientFromContext(ctx)
	deadline := time.Now().Add(wait)

	for {
		remaining := time.Until(deadline).Round(time.Second)
		seconds := int(min(remaining, maxWaitPerRequest) / time.Second)

		preview, err := client.GetPreview(ctx, appName, pr, max(seconds, 0))
		// A gateway that gave up on a wait isn't the preview's answer: ask again.
		if gatewayTimeout(err) && seconds > 0 && time.Until(deadline) > 0 {
			continue
		}
		if err != nil || !preview.InProgress || seconds <= 0 {
			return preview, err
		}
		if time.Until(deadline) <= 0 {
			return preview, nil
		}
	}
}

func gatewayTimeout(err error) bool {
	var refusal *uiex.PreviewError
	if !errors.As(err, &refusal) {
		return false
	}
	switch refusal.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func printPreview(io *iostreams.IOStreams, p *uiex.Preview) {
	fmt.Fprintf(io.Out, "Pull request: #%d\n", p.PRNumber)
	fmt.Fprintf(io.Out, "State:        %s\n", stateLabel(p))
	if p.HeadRef != nil || p.HeadSHA != nil {
		fmt.Fprintf(io.Out, "Commit:       %s %s\n", deref(p.HeadRef), shortSHA(deref(p.HeadSHA)))
	}
	if p.FromFork {
		fmt.Fprintln(io.Out, "From a fork:  yes")
	}
	for _, u := range p.URLs {
		fmt.Fprintf(io.Out, "URL:          %s (%s)\n", u.URL, u.Service)
	}
	fmt.Fprintf(io.Out, "Dashboard:    %s\n", p.DashboardURL)

	if b := p.Build; b != nil {
		fmt.Fprintf(io.Out, "\nLatest build %d: %s, started %s\n", b.ID, b.State, format.RelativeTime(b.CreatedAt.Time))
		if b.Error != nil {
			fmt.Fprintf(io.Out, "Error: %s\n", *b.Error)
		}
		for _, step := range b.Steps {
			fmt.Fprintf(io.Out, "  %-8s %s\n", step.Status, stepTitle(step))
			for _, e := range step.Errors {
				fmt.Fprintf(io.Out, "           %s\n", e)
			}
		}
		fmt.Fprintf(io.Out, "Build log: fly previews logs %d\n", p.PRNumber)
	}
}

func newLogs() *cobra.Command {
	cmd := appCommand("logs [<pr>]", "Show the build log of a preview or of the baseline",
		`Show the build log of a pull request's preview (its latest build), of the
baseline (--baseline), or of any preview build by id (--build): each step's
output, as much as previews keep.`, runLogs,
		flag.Bool{Name: "baseline", Description: "The baseline's build log: the running baseline build, or the latest ready baseline's"},
		flag.Int{Name: "build", Description: "A preview or baseline build id"},
		flag.String{Name: "step", Description: "Only this step's output"},
	)
	cmd.Args = cobra.MaximumNArgs(1)

	return cmd
}

func runLogs(ctx context.Context) error {
	appName := appconfig.NameFromContext(ctx)
	client := uiexutil.ClientFromContext(ctx)

	id, err := logsBuildID(ctx, appName)
	if err != nil {
		return err
	}

	build, err := client.GetPreviewBuild(ctx, appName, id)
	if err != nil {
		return err
	}

	if step := flag.GetString(ctx, "step"); step != "" {
		var steps []uiex.PreviewBuildStep
		for _, s := range build.Steps {
			if s.Name == step {
				steps = append(steps, s)
			}
		}
		if len(steps) == 0 {
			return flyerr.Expected(fmt.Errorf("build %d has no step %q; its steps: %s", build.ID, step, stepNames(build.Steps)))
		}
		build.Steps = steps
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, build)
	}

	fmt.Fprintf(io.Out, "Build %d (%s): %s\n", build.ID, build.Target, build.State)
	for _, step := range build.Steps {
		fmt.Fprintf(io.Out, "\n== %s: %s\n", stepTitle(step), step.Status)
		for _, e := range step.Errors {
			fmt.Fprintf(io.Out, "error: %s\n", e)
		}
		if out := strings.TrimRight(step.Output, "\n"); out != "" {
			fmt.Fprintln(io.Out, out)
		}
	}

	return nil
}

func logsBuildID(ctx context.Context, appName string) (int64, error) {
	client := uiexutil.ClientFromContext(ctx)
	baseline := flag.GetBool(ctx, "baseline")
	build := flag.GetInt(ctx, "build")
	hasPR := len(flag.Args(ctx)) > 0

	given := 0
	for _, set := range []bool{baseline, build != 0, hasPR} {
		if set {
			given++
		}
	}
	if given != 1 {
		return 0, errors.New("name one of: a pull request number, --baseline or --build <id>")
	}

	switch {
	case build != 0:
		return int64(build), nil

	case baseline:
		status, err := client.GetPreviewBaseline(ctx, appName)
		if err != nil {
			return 0, err
		}
		switch {
		case status.Building != nil:
			return status.Building.ID, nil
		case status.Baseline != nil && status.Baseline.BuildID != nil:
			return *status.Baseline.BuildID, nil
		default:
			return 0, flyerr.Expected(errors.New("there's no baseline build yet"))
		}

	default:
		pr, err := prArg(ctx)
		if err != nil {
			return 0, err
		}
		preview, err := client.GetPreview(ctx, appName, pr, 0)
		if err != nil {
			return 0, err
		}
		if preview.LatestBuildID == nil {
			return 0, flyerr.Expected(fmt.Errorf("the preview of #%d hasn't built yet", pr))
		}

		return *preview.LatestBuildID, nil
	}
}

func newRebuild() *cobra.Command {
	cmd := appCommand("rebuild <pr>", "Build a preview again at its pull request's latest commit",
		`Build a preview again at its pull request's latest commit. With
--fresh-baseline, rebuild the repository's baseline first, then the preview on
top of it.`, runRebuild,
		flag.Bool{Name: "fresh-baseline", Description: "Rebuild the baseline first, then the preview on top of it"},
	)
	cmd.Args = cobra.ExactArgs(1)

	return cmd
}

func runRebuild(ctx context.Context) error {
	appName := appconfig.NameFromContext(ctx)
	pr, err := prArg(ctx)
	if err != nil {
		return err
	}

	fresh := flag.GetBool(ctx, "fresh-baseline")
	preview, err := uiexutil.ClientFromContext(ctx).RebuildPreview(ctx, appName, pr, fresh)
	if err != nil {
		return err
	}

	message := fmt.Sprintf("Rebuilding the preview of #%d.", pr)
	if fresh {
		message = fmt.Sprintf("Rebuilding the baseline, then the preview of #%d.", pr)
	}

	return queued(ctx, preview, message, fmt.Sprintf("fly previews show %d --wait 10m", pr))
}

func newApprove() *cobra.Command {
	cmd := appCommand("approve <pr>", "Approve a pull request's commit for building",
		`Approve a pull request's current commit for building: one from a fork, or any
on a public repository. Previews run approved commits with the app's preview
secrets, so review the commit first. --sha names the full commit you reviewed;
without it, the command shows the current commit and asks.`, runApprove,
		flag.String{Name: "sha", Description: "The full commit you reviewed"},
		flag.Yes(),
	)
	cmd.Args = cobra.ExactArgs(1)

	return cmd
}

func runApprove(ctx context.Context) error {
	appName := appconfig.NameFromContext(ctx)
	client := uiexutil.ClientFromContext(ctx)
	pr, err := prArg(ctx)
	if err != nil {
		return err
	}

	sha := flag.GetString(ctx, "sha")
	if sha == "" {
		preview, err := client.GetPreview(ctx, appName, pr, 0)
		if err != nil {
			return err
		}
		if !preview.AwaitingApproval {
			return flyerr.Expected(fmt.Errorf("the preview of #%d isn't waiting for approval", pr))
		}
		sha = deref(preview.HeadSHA)
		if !flag.GetYes(ctx) {
			ok, err := prompt.Confirmf(ctx, "Approve commit %s of #%d for building?", sha, pr)
			switch {
			case prompt.IsNonInteractive(err):
				return prompt.NonInteractiveError("--sha or --yes must be specified when not running interactively")
			case err != nil:
				return err
			case !ok:
				return nil
			}
		}
	}

	preview, err := client.ApprovePreview(ctx, appName, pr, sha)
	if err != nil {
		return err
	}

	return queued(ctx, preview, fmt.Sprintf("Approved %s. Building the preview of #%d.", shortSHA(sha), pr),
		fmt.Sprintf("fly previews show %d --wait 10m", pr))
}

func newRemove() *cobra.Command {
	cmd := appCommand("remove [<pr>]", "Remove a preview, or every preview with --all",
		`Remove a preview's Sprites. A later push to the pull request builds it again.
--all removes every open preview of the app.`, runRemove,
		flag.Bool{Name: "all", Description: "Remove every open preview of the app"},
		flag.Yes(),
	)
	cmd.Aliases = []string{"rm"}
	cmd.Args = cobra.MaximumNArgs(1)

	return cmd
}

func runRemove(ctx context.Context) error {
	appName := appconfig.NameFromContext(ctx)
	client := uiexutil.ClientFromContext(ctx)
	all := flag.GetBool(ctx, "all")
	io := iostreams.FromContext(ctx)
	jsonOutput := config.FromContext(ctx).JSONOutput

	if all == (len(flag.Args(ctx)) > 0) {
		return errors.New("name a pull request number, or --all")
	}

	if all {
		if ok, err := confirm(ctx, fmt.Sprintf("Remove every open preview of %s?", appName)); err != nil || !ok {
			return err
		}
		removed, err := client.RemoveAllPreviews(ctx, appName)
		if err != nil {
			return err
		}
		if jsonOutput {
			return render.JSON(io.Out, map[string]int{"removed": removed})
		}
		fmt.Fprintf(io.Out, "Removing %d %s.\n", removed, plural(removed, "preview", "previews"))

		return nil
	}

	pr, err := prArg(ctx)
	if err != nil {
		return err
	}
	if ok, err := confirm(ctx, fmt.Sprintf("Remove the preview of #%d?", pr)); err != nil || !ok {
		return err
	}
	if err := client.RemovePreview(ctx, appName, pr); err != nil {
		return err
	}
	if jsonOutput {
		return render.JSON(io.Out, map[string]int{"removed": 1})
	}
	fmt.Fprintf(io.Out, "Removing the preview of #%d. A later push to the pull request builds it again.\n", pr)

	return nil
}

func newBuild() *cobra.Command {
	cmd := appCommand("build [<pr>]", "Build a preview for a pull request, or list the ones that can get one",
		`Build a preview for an open pull request of the app's repository, as a push
would: create it, or rebuild it at the latest commit. Without a number, list the
open pull requests previews can build (not from forks).`, runBuild)
	cmd.Args = cobra.MaximumNArgs(1)

	return cmd
}

func runBuild(ctx context.Context) error {
	appName := appconfig.NameFromContext(ctx)
	client := uiexutil.ClientFromContext(ctx)
	io := iostreams.FromContext(ctx)

	if len(flag.Args(ctx)) == 0 {
		pulls, err := client.ListPreviewPullRequests(ctx, appName)
		if err != nil {
			return err
		}
		if config.FromContext(ctx).JSONOutput {
			return render.JSON(io.Out, pulls)
		}
		if len(pulls) == 0 {
			fmt.Fprintln(io.Out, "No open pull requests previews can build.")
			return nil
		}
		rows := make([][]string, 0, len(pulls))
		for _, p := range pulls {
			preview := "none"
			if p.PreviewState != nil {
				preview = *p.PreviewState
			}
			rows = append(rows, []string{fmt.Sprintf("#%d", p.Number), p.Title, p.HeadRef, deref(p.Author), preview})
		}
		if err := render.Table(io.Out, "", rows, "PR", "Title", "Branch", "Author", "Preview"); err != nil {
			return err
		}
		fmt.Fprintf(io.Out, "Build one: fly previews build <pr> -a %s\n", appName)

		return nil
	}

	pr, err := prArg(ctx)
	if err != nil {
		return err
	}
	preview, err := client.BuildPreview(ctx, appName, pr)
	if err != nil {
		return err
	}

	return queued(ctx, preview, fmt.Sprintf("Building the preview of #%d.", pr),
		fmt.Sprintf("fly previews show %d --wait 10m", pr))
}

func newBaseline() *cobra.Command {
	cmd := appCommand("baseline", "Show the baseline previews build on, or rebuild it",
		`Show the baseline previews build on: the newest ready one, and the baseline
build running now. --rebuild rebuilds it at the default branch's head, even when
a compatible one exists; previews keep theirs until they rebuild.`, runBaseline,
		flag.Bool{Name: "rebuild", Description: "Rebuild the baseline at the default branch's head"},
	)
	cmd.Args = cobra.NoArgs

	return cmd
}

func runBaseline(ctx context.Context) error {
	appName := appconfig.NameFromContext(ctx)
	client := uiexutil.ClientFromContext(ctx)
	io := iostreams.FromContext(ctx)
	jsonOutput := config.FromContext(ctx).JSONOutput

	if flag.GetBool(ctx, "rebuild") {
		build, err := client.RebuildPreviewBaseline(ctx, appName)
		if err != nil {
			return err
		}
		if jsonOutput {
			return render.JSON(io.Out, build)
		}
		fmt.Fprintf(io.Out, "Rebuilding the baseline (build %d).\n", build.ID)
		fmt.Fprintf(io.Out, "Follow it: fly previews logs --build %d -a %s, or %s\n", build.ID, appName, build.DashboardURL)

		return nil
	}

	status, err := client.GetPreviewBaseline(ctx, appName)
	if err != nil {
		return err
	}
	if jsonOutput {
		return render.JSON(io.Out, status)
	}

	if b := status.Baseline; b != nil {
		fmt.Fprintf(io.Out, "Baseline:  %s, built %s\n", shortSHA(b.GitSHA), format.RelativeTime(b.CreatedAt.Time))
		if b.BuildID != nil {
			fmt.Fprintf(io.Out, "Build:     %d\n", *b.BuildID)
		}
	} else {
		fmt.Fprintln(io.Out, "Baseline:  none yet: a push to the default branch or the first pull request builds one")
	}
	if b := status.Building; b != nil {
		fmt.Fprintf(io.Out, "Building:  build %d (%s), started %s\n", b.ID, b.State, format.RelativeTime(b.CreatedAt.Time))
	}

	return nil
}

func newCleanup() *cobra.Command {
	cmd := appCommand("cleanup", "Clean up previews now",
		`Queue the repository's cleanup now instead of at the next hour: previews of
closed pull requests, orphaned Sprites and unused baselines.`, runCleanup)
	cmd.Args = cobra.NoArgs
	return cmd
}

func runCleanup(ctx context.Context) error {
	appName := appconfig.NameFromContext(ctx)
	if err := uiexutil.ClientFromContext(ctx).CleanUpPreviews(ctx, appName); err != nil {
		return err
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, map[string]bool{"queued": true})
	}
	fmt.Fprintln(io.Out, "Cleanup queued: previews of closed pull requests, orphaned Sprites and unused baselines.")

	return nil
}

const configPath = ".fly/preview.yml"

func newCheck() *cobra.Command {
	cmd := appCommand("check", "Validate the preview configuration without building",
		`Validate `+configPath+` without building anything: a local file (--file, the
default when `+configPath+` exists here), the file at a pull request's head
(--pr) or at a branch, tag or commit (--ref).`, runCheck,
		flag.String{Name: "file", Description: "A local preview configuration to check (default " + configPath + ")"},
		flag.Int{Name: "pr", Description: "Check the file at this pull request's head"},
		flag.String{Name: "ref", Description: "Check the file at this branch, tag or commit"},
	)
	cmd.Args = cobra.NoArgs
	cmd.MarkFlagsMutuallyExclusive("file", "pr", "ref")

	return cmd
}

func runCheck(ctx context.Context) error {
	appName := appconfig.NameFromContext(ctx)

	var in uiex.PreviewConfigCheckRequest
	switch pr, ref, file := flag.GetInt(ctx, "pr"), flag.GetString(ctx, "ref"), flag.GetString(ctx, "file"); {
	case pr != 0:
		in.PullRequest = pr
	case ref != "":
		in.Ref = ref
	default:
		if file == "" {
			file = configPath
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return fmt.Errorf("couldn't read %s (or name --pr or --ref): %w", file, err)
		}
		in.Config = string(data)
	}

	check, err := uiexutil.ClientFromContext(ctx).CheckPreviewConfig(ctx, appName, in)
	if err != nil {
		return err
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		if err := render.JSON(io.Out, check); err != nil {
			return err
		}
	} else {
		printCheck(io, check)
	}

	if !check.Valid {
		return flyerr.Expected(errors.New("the preview configuration isn't valid"))
	}

	return nil
}

func printCheck(io *iostreams.IOStreams, check *uiex.PreviewConfigCheck) {
	where := "the file"
	if check.Ref != nil {
		where = *check.Ref
		if check.SHA != nil {
			where += " (" + shortSHA(*check.SHA) + ")"
		}
	}

	if !check.Valid {
		fmt.Fprintf(io.Out, "%s isn't valid at %s:\n", configPath, where)
		for _, e := range check.Errors {
			fmt.Fprintf(io.Out, "  %s\n", e.Message)
		}
	} else {
		fmt.Fprintf(io.Out, "%s is valid at %s.\n", configPath, where)
		if c := check.Configuration; c != nil {
			for _, s := range c.Services {
				line := "  " + s.Name
				if s.Port != nil {
					line += fmt.Sprintf(" :%d", *s.Port)
				}
				if s.Protocol != nil {
					line += " " + *s.Protocol
				}
				if len(s.Needs) > 0 {
					line += " needs " + strings.Join(s.Needs, ", ")
				}
				if s.Public != nil && !*s.Public {
					line += " (private)"
				}
				fmt.Fprintln(io.Out, line)
			}
		}
	}
	for _, note := range check.Notes {
		fmt.Fprintf(io.Out, "Note: %s\n", note)
	}
}

// queued prints the preview a build was queued for, and how to follow it.
func queued(ctx context.Context, preview *uiex.Preview, message, follow string) error {
	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, preview)
	}
	fmt.Fprintln(io.Out, message)
	fmt.Fprintf(io.Out, "Follow it: %s -a %s\n", follow, appconfig.NameFromContext(ctx))

	return nil
}

func confirm(ctx context.Context, question string) (bool, error) {
	if flag.GetYes(ctx) {
		return true, nil
	}
	ok, err := prompt.Confirm(ctx, question)
	if prompt.IsNonInteractive(err) {
		return false, prompt.NonInteractiveError("yes flag must be specified when not running interactively")
	}

	return ok, err
}

func prArg(ctx context.Context) (int, error) {
	arg := strings.TrimPrefix(flag.FirstArg(ctx), "#")
	pr, err := strconv.Atoi(arg)
	if err != nil || pr < 1 {
		return 0, fmt.Errorf("%q isn't a pull request number", flag.FirstArg(ctx))
	}

	return pr, nil
}

func stateLabel(p *uiex.Preview) string {
	switch {
	case p.WaitingForSlot:
		return "waiting for a free slot"
	case p.AwaitingApproval:
		return "awaiting approval"
	default:
		return p.State
	}
}

func stepTitle(step uiex.PreviewBuildStep) string {
	if step.Description != nil && *step.Description != "" {
		return *step.Description
	}
	return step.Name
}

func stepNames(steps []uiex.PreviewBuildStep) string {
	names := make([]string, 0, len(steps))
	for _, s := range steps {
		names = append(names, s.Name)
	}
	return strings.Join(names, ", ")
}

func firstURL(urls []uiex.PreviewURL) string {
	for _, u := range urls {
		if u.Role == "app" || u.Role == "" {
			return u.URL
		}
	}
	if len(urls) > 0 {
		return urls[0].URL
	}

	return ""
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
