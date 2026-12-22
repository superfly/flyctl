// Package previews implements the previews command chain: pull request
// previews of an app built from its connected GitHub repository.
package previews

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/internal/uiexutil"
	"github.com/superfly/flyctl/iostreams"
)

// New initializes and returns a new previews Command. It's hidden while pull
// request previews are in preview.
func New() *cobra.Command {
	const (
		short = "Manage pull request previews"
		long  = `Manage pull request previews: a preview of the app for each pull request
of the GitHub repository connected to it.`
	)

	cmd := command.New("previews", short, long, nil)
	cmd.Hidden = true
	cmd.AddCommand(
		newList(),
		newShow(),
		newLogs(),
		newRebuild(),
		newApprove(),
		newRemove(),
		newBuild(),
		newBaseline(),
		newCleanup(),
		newCheck(),
		newSettings(),
	)

	return cmd
}

func newSettings() *cobra.Command {
	const (
		short = "Show or change the app's pull request preview settings"
		long  = `Show the app's pull request preview settings, or change them with flags.

--enable turns previews on for the app's repository, and --disable turns them
off, which removes every open preview. --public-urls opens the previews' URLs to
anyone with the link, running previews included; --public-urls=false puts them
back behind your Fly.io login. --max-running sets how many previews run at once,
and --max-running default goes back to the organization's default.

--trigger label previews only pull requests carrying the label set with --label
(matched case-insensitively), and --trigger all goes back to every pull request.
--label "" removes the saved label, which needs --trigger all.
A pull request with a preview keeps it until it closes, label or not. All of
these need previews on.`
	)

	cmd := command.New("settings", short, long, runSettings, command.RequireSession, command.RequireAppName)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly previews settings
  fly previews settings --enable
  fly previews settings --public-urls --max-running 10
  fly previews settings --max-running default
  fly previews settings --trigger label --label preview
  fly previews settings --trigger all
  fly previews settings --disable --yes`

	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.JSONOutput(),
		flag.Yes(),
		flag.Bool{Name: "enable", Description: "Turn previews on"},
		flag.Bool{Name: "disable", Description: "Turn previews off, removing every open preview"},
		flag.Bool{Name: "public-urls", Description: "Open preview URLs to anyone with the link (--public-urls=false to require a Fly.io login)"},
		flag.String{Name: "max-running", Description: "How many previews run at once: a positive number, or \"default\""},
		flag.String{Name: "trigger", Description: "Which pull requests get a preview: \"all\", or \"label\" for those carrying --label"},
		flag.String{Name: "label", Description: "The GitHub label a pull request needs when --trigger is \"label\" (--label \"\" removes it)"},
	)
	cmd.MarkFlagsMutuallyExclusive("enable", "disable")

	return cmd
}

func runSettings(ctx context.Context) error {
	appName := appconfig.NameFromContext(ctx)
	client := uiexutil.ClientFromContext(ctx)

	update, err := settingsUpdate(ctx)
	if err != nil {
		return err
	}

	var settings *uiex.PreviewSettings
	if update == nil {
		settings, err = client.GetPreviewSettings(ctx, appName)
	} else {
		if update.Enabled != nil && !*update.Enabled {
			if ok, err := confirmDisable(ctx, appName); err != nil || !ok {
				return err
			}
		}
		settings, err = client.UpdatePreviewSettings(ctx, appName, *update)
	}
	if err != nil {
		return err
	}

	io := iostreams.FromContext(ctx)
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, settings)
	}

	printSettings(io, appName, settings)

	return nil
}

// settingsUpdate is the change the flags ask for, or nil for none.
func settingsUpdate(ctx context.Context) (*uiex.PreviewSettingsUpdate, error) {
	var update uiex.PreviewSettingsUpdate
	changed := false

	switch {
	case flag.GetBool(ctx, "enable"):
		update.Enabled = ptr(true)
		changed = true
	case flag.GetBool(ctx, "disable"):
		update.Enabled = ptr(false)
		changed = true
	}

	if flag.IsSpecified(ctx, "public-urls") {
		update.PublicURLs = ptr(flag.GetBool(ctx, "public-urls"))
		changed = true
	}

	if flag.IsSpecified(ctx, "max-running") {
		value := flag.GetString(ctx, "max-running")
		if value == "default" {
			update.DefaultMaxRunning = true
		} else {
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 {
				return nil, fmt.Errorf("--max-running is a positive number, or \"default\"")
			}
			update.MaxRunning = &n
		}
		changed = true
	}

	if flag.IsSpecified(ctx, "trigger") {
		value := flag.GetString(ctx, "trigger")
		if value != uiex.PreviewTriggerAll && value != uiex.PreviewTriggerLabel {
			return nil, fmt.Errorf("--trigger is \"all\" or \"label\"")
		}
		update.Trigger = &value
		changed = true
	}

	if flag.IsSpecified(ctx, "label") {
		value := strings.TrimSpace(flag.GetString(ctx, "label"))
		if value == "" {
			update.ClearLabel = true
		} else {
			update.Label = &value
		}
		changed = true
	}

	if !changed {
		return nil, nil
	}

	return &update, nil
}

func confirmDisable(ctx context.Context, appName string) (bool, error) {
	if flag.GetYes(ctx) {
		return true, nil
	}

	ok, err := prompt.Confirmf(ctx, "Turn pull request previews off for %s? This removes every open preview.", appName)
	if prompt.IsNonInteractive(err) {
		return false, prompt.NonInteractiveError("yes flag must be specified when not running interactively")
	}

	return ok, err
}

func printSettings(io *iostreams.IOStreams, appName string, s *uiex.PreviewSettings) {
	if s.Repository == nil {
		fmt.Fprintf(io.Out, "%s has no connected GitHub repository, so it has no pull request previews.\n", appName)
		return
	}

	fmt.Fprintf(io.Out, "Repository:   %s%s\n", *s.Repository, visibility(s.PublicRepository))
	fmt.Fprintf(io.Out, "Previews:     %s\n", onOff(s.Enabled))
	if !s.Enabled {
		fmt.Fprintf(io.Out, "Turn them on: fly previews settings --enable -a %s\n", appName)
		return
	}

	urls := "private (behind a Fly.io login)"
	if s.PublicURLs {
		urls = "public (anyone with the link)"
	}
	fmt.Fprintf(io.Out, "URLs:         %s\n", urls)

	forks := "not built"
	if s.AllowForks {
		forks = "built"
	}
	fmt.Fprintf(io.Out, "Forks:        %s\n", forks)

	limit := strconv.Itoa(s.MaxRunning)
	if s.MaxRunning == s.DefaultMaxRunning {
		limit += " (default)"
	} else {
		limit += fmt.Sprintf(" (default %d)", s.DefaultMaxRunning)
	}
	fmt.Fprintf(io.Out, "Max running:  %s\n", limit)

	switch s.Trigger {
	case uiex.PreviewTriggerLabel:
		label := ""
		if s.Label != nil {
			label = *s.Label
		}
		fmt.Fprintf(io.Out, "Trigger:      pull requests labeled %q\n", label)
	case uiex.PreviewTriggerAll:
		fmt.Fprintln(io.Out, "Trigger:      every pull request")
	}
}

func visibility(public *bool) string {
	switch {
	case public == nil:
		return ""
	case *public:
		return " (public)"
	default:
		return " (private)"
	}
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

func ptr[T any](v T) *T { return &v }
