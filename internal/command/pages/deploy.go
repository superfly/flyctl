package pages

import (
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flypages"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newDeploy() *cobra.Command {
	const (
		short = "Deploy a directory as a static site"
		long  = `Deploy a directory of static files to Fly Pages and print the site's URL.

With no argument it deploys ./public if that exists, else the current
directory, to a site named after the current directory. The first deploy
to a name creates the site; later ones update it and upload only the
files that changed. Files in .git, .github and node_modules are skipped.

A _redirects, _headers, netlify.toml or vercel.json in the directory is
compiled at deploy time, and a _rules file sets the site's edge rules.
With --json, the result is printed as JSON and progress goes to stderr.`
	)

	cmd := command.New("deploy [dir]", short, long, run(runDeploy), requireSession)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  fly pages deploy
  fly pages deploy ./dist --name my-site
  fly pages deploy --spa --org my-org --json`

	commonFlags(cmd, true)
	flag.Add(cmd,
		flag.Bool{
			Name:        "spa",
			Description: "Serve as a single-page app: unknown paths get index.html",
		},
		flag.YesNoop(),
	)

	return cmd
}

func run(fn func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error { return explain(fn(ctx)) }
}

func publishDir(ctx context.Context) (string, error) {
	dir := flag.FirstArg(ctx)
	if dir == "" {
		dir = "."
		if fi, err := os.Stat("public"); err == nil && fi.IsDir() {
			dir = "public"
		}
	}
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		return "", fmt.Errorf("directory %q not found (did the build run?)", dir)
	}

	return dir, nil
}

func runDeploy(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	jsonOut := config.FromContext(ctx).JSONOutput
	name := siteName(ctx)

	dir, err := publishDir(ctx)
	if err != nil {
		return err
	}
	files, err := flypages.WalkFiles(dir)
	if err != nil {
		return fmt.Errorf("scanning %s: %w", dir, err)
	}
	if len(files) == 0 {
		return fmt.Errorf("no files to deploy in %q", dir)
	}

	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}

	fmt.Fprintf(io.ErrOut, "Deploying %q (%d file%s from %s)\n", name, len(files), plural(len(files)), dir)
	p := newProgress(io)
	res, err := client.Deploy(ctx, dir, files, flypages.DeployOptions{
		Name:     name,
		SPA:      flag.GetBool(ctx, "spa"),
		Progress: p.update,
	})
	p.stop()
	if err != nil {
		return err
	}

	if res.RulesCount > 0 {
		fmt.Fprintf(io.ErrOut, "%d edge rule%s from _rules\n", res.RulesCount, plural(res.RulesCount))
	}
	printConfigReport(io.ErrOut, res.Config)
	printDeployWarnings(io.ErrOut, res.Warnings, res.LimitsDoc)

	if jsonOut {
		return render.JSON(io.Out, res)
	}

	verb := "updated"
	if res.Created {
		verb = "created"
	}
	fmt.Fprintf(io.Out, "%s %s, live at %s\n", io.ColorScheme().SuccessIcon(), verb, res.URL)

	return nil
}

// progress shows a deploy's phases on a progress indicator, or as lines
// when stderr isn't a terminal.
type progress struct {
	io    *iostreams.IOStreams
	mu    sync.Mutex
	phase string
	last  time.Time
	tty   bool
}

func newProgress(io *iostreams.IOStreams) *progress {
	return &progress{io: io, tty: io.IsStderrTTY()}
}

func (p *progress) update(e flypages.DeployEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()

	var msg string
	switch e.Phase {
	case "plan":
		msg = "Checking which files changed"
	case "upload":
		msg = fmt.Sprintf("Reusing %d/%d unchanged files; uploading %d directly and %d in an archive", e.Reused, e.Total, e.Direct, e.Relayed)
		if e.TotalBytes > 0 && e.Bytes > 0 {
			msg = fmt.Sprintf("Uploading large files: %s of %s", flypages.HumanBytes(e.Bytes), flypages.HumanBytes(e.TotalBytes))
		}
	case "archive":
		msg = "Uploading archive"
		if e.TotalBytes > 0 {
			msg = fmt.Sprintf("Uploading archive: %s of %s", flypages.HumanBytes(e.Bytes), flypages.HumanBytes(e.TotalBytes))
		}
	case "process":
		msg = "Waiting for the deploy to go live"
	default:
		return
	}

	if !p.tty {
		// One line per phase; byte counts would flood a log.
		if e.Phase != p.phase && (e.Phase != "upload" || e.Bytes <= 0) {
			fmt.Fprintln(p.io.ErrOut, msg)
		}
		p.phase = e.Phase

		return
	}
	if e.Phase == p.phase && e.Bytes > 0 && time.Since(p.last) < 100*time.Millisecond {
		return
	}
	p.last = time.Now()
	if p.phase == "" {
		p.io.StartProgressIndicatorMsg(msg)
	} else {
		p.io.ChangeProgressIndicatorMsg(msg)
	}
	p.phase = e.Phase
}

func (p *progress) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tty && p.phase != "" {
		p.io.StopProgressIndicator()
	}
}

// printConfigReport writes what a deploy (or import) converted and, loudly,
// everything it couldn't.
func printConfigReport(w io.Writer, r *flypages.ConfigReport) {
	if r == nil || len(r.Sources) == 0 {
		return
	}
	c := r.Converted
	var parts []string
	if c.Redirects > 0 {
		parts = append(parts, fmt.Sprintf("%d redirect%s", c.Redirects, plural(c.Redirects)))
	}
	if c.Rewrites > 0 {
		parts = append(parts, fmt.Sprintf("%d rewrite%s", c.Rewrites, plural(c.Rewrites)))
	}
	if c.Headers > 0 {
		parts = append(parts, fmt.Sprintf("%d header rule%s", c.Headers, plural(c.Headers)))
	}
	keys := make([]string, 0, len(c.Settings))
	for k := range c.Settings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%v", k, c.Settings[k]))
	}
	if len(parts) == 0 {
		parts = append(parts, "nothing")
	}
	fmt.Fprintf(w, "Config from %s: %s\n", strings.Join(r.Sources, ", "), strings.Join(parts, ", "))
	if n := len(r.Unsupported); n > 0 {
		fmt.Fprintf(w, "! %d rule%s didn't convert:\n", n, plural(n))
		for _, u := range r.Unsupported {
			where := u.File
			if u.Line > 0 {
				where += fmt.Sprintf(":%d", u.Line)
			}
			if u.Rule != "" {
				where += " " + u.Rule
			}
			fmt.Fprintf(w, "    %s\n      %s\n", strings.TrimSpace(where), u.Reason)
		}
	}
}

// printDeployWarnings shows the limit warnings a finished deploy carries.
func printDeployWarnings(w io.Writer, warnings []string, doc string) {
	for _, warning := range warnings {
		fmt.Fprintf(w, "! %s\n", warning)
	}
	if len(warnings) > 0 && doc != "" {
		fmt.Fprintf(w, "  Run `fly pages usage` for details. Limits: %s\n", doc)
	}
}
