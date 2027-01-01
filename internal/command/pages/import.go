package pages

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

var configSources = []string{"_redirects", "_headers", "netlify.toml", "vercel.json"}

func newImport() *cobra.Command {
	const (
		short = "Check a Netlify or Vercel project's config for Fly Pages"
		long  = `Check how a Netlify or Vercel project's redirects, rewrites and headers
convert to Fly Pages, and list everything that doesn't.

A deploy compiles _redirects, _headers, netlify.toml and vercel.json
itself, so the directory can be deployed as it is. With --write, the
converted rules are also written as canonical _redirects and _headers.`
	)

	cmd := command.New("import", short, long, nil)
	cmd.AddCommand(newImportPlatform("netlify", "netlify.toml"), newImportPlatform("vercel", "vercel.json"))

	return cmd
}

func newImportPlatform(platform, file string) *cobra.Command {
	short := fmt.Sprintf("Check a %s project's config for Fly Pages", map[string]string{"netlify": "Netlify", "vercel": "Vercel"}[platform])
	long := fmt.Sprintf(`Convert a project's %s (and any _redirects and _headers) with the
compiler a deploy uses, and report what converted and what didn't. With
--write, save the result as canonical _redirects and _headers files.`, file)

	cmd := command.New(platform, short, long, run(func(ctx context.Context) error { return runImport(ctx, platform, file) }), requireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = fmt.Sprintf(`  fly pages import %s
  fly pages import %s --dir ./site --write`, platform, platform)
	commonFlags(cmd, false)
	flag.Add(cmd,
		flag.String{Name: "dir", Description: "The project directory", Default: "."},
		flag.Bool{Name: "write", Description: "Write canonical _redirects and _headers into --dir"},
		flag.Bool{Name: "force", Description: "With --write, overwrite existing _redirects and _headers"},
	)

	return cmd
}

func runImport(ctx context.Context, platform, want string) error {
	io := iostreams.FromContext(ctx)
	dir := flag.GetString(ctx, "dir")

	files := map[string]string{}
	for _, name := range configSources {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
			files[name] = string(b)
		}
	}
	if _, ok := files[want]; !ok && (platform == "vercel" || len(files) == 0) {
		return fmt.Errorf("no %s in %s", want, dir)
	}

	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	res, raw, err := client.CheckConfig(ctx, files)
	if err != nil {
		return err
	}

	var written []string
	if flag.GetBool(ctx, "write") {
		for _, name := range []string{"_redirects", "_headers"} {
			content := res.Files[name]
			if content == "" {
				continue
			}
			dest := filepath.Join(dir, name)
			if _, err := os.Stat(dest); err == nil && !flag.GetBool(ctx, "force") {
				return fmt.Errorf("%s exists; pass --force to overwrite it", dest)
			}
			if err := os.WriteFile(dest, []byte(content), 0o644); err != nil {
				return err
			}
			written = append(written, dest)
		}
	}

	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, raw)
	}
	printConfigReport(io.Out, &res.Report)
	fmt.Fprintln(io.Out, "\nDeploy this directory as it is: these files are compiled at deploy time.")
	for _, w := range written {
		fmt.Fprintf(io.Out, "%s wrote %s\n", io.ColorScheme().SuccessIcon(), w)
	}
	if len(written) > 0 {
		fmt.Fprintf(io.Out, "These now hold every converted rule. Remove the redirects and headers from\n%s, or they will apply twice.\n", want)
	}

	return nil
}
