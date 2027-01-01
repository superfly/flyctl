package pages

import (
	"context"
	"errors"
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

func newRedirects() *cobra.Command {
	const (
		short = "Convert redirects from other servers into a _redirects file"
		long  = `Convert redirect configuration from other web servers into a _redirects
file, which a deploy compiles into the site's redirects.`
	)

	cmd := command.New("redirects", short, long, nil)
	cmd.AddCommand(newRedirectsImport())

	return cmd
}

func newRedirectsImport() *cobra.Command {
	const (
		short = "Convert nginx redirects into a _redirects file"
		long  = `Convert nginx redirects into a _redirects file: a map file of
SOURCE TARGET; lines (--map) and rewrite ... permanent; rules (--conf).
Nothing is sent anywhere; the file goes to --out, or stdout.

nginx redirects fire before it serves a file, so the rules are forced
(301!) by default; --no-force redirects only when no file matches.
Rewrites with capture groups, and targets with nginx variables, can't be
expressed and are skipped with a warning.`
	)

	cmd := command.New("import", short, long, runRedirectsImport)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly pages redirects import --conf nginx.conf --map redirects.map --out public/_redirects
  fly pages redirects import --map redirects.map --json`
	flag.Add(cmd,
		flag.String{Name: "map", Description: "An nginx map file (SOURCE TARGET; lines)"},
		flag.String{Name: "conf", Description: "An nginx config with rewrite ... permanent; rules"},
		flag.String{Name: "out", Description: "Write the _redirects file here (default: stdout)"},
		flag.Bool{Name: "no-force", Description: "Redirect only when no file matches the path (Netlify's default)"},
		flag.JSONOutput(),
		flag.YesNoop(),
	)

	return cmd
}

func runRedirectsImport(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	mapPath, confPath, out := flag.GetString(ctx, "map"), flag.GetString(ctx, "conf"), flag.GetString(ctx, "out")
	if mapPath == "" && confPath == "" {
		return errors.New("name at least one source: --map <file> and/or --conf <file>")
	}
	force := !flag.GetBool(ctx, "no-force")

	// nginx runs server-level rewrites before the map lookup, and the first
	// matching _redirects rule wins, so conf rules go first.
	var groups [][]importedRule
	var warnings, sources []string
	if confPath != "" {
		text, err := os.ReadFile(confPath)
		if err != nil {
			return fmt.Errorf("reading --conf: %w", err)
		}
		rules, warns := parseNginxRewrites(string(text), force)
		groups = append(groups, rules)
		warnings = append(warnings, warns...)
		sources = append(sources, fmt.Sprintf("%s (%d rewrite rules)", filepath.Base(confPath), len(rules)))
	}
	if mapPath != "" {
		text, err := os.ReadFile(mapPath)
		if err != nil {
			return fmt.Errorf("reading --map: %w", err)
		}
		rules, warns := parseNginxMap(string(text), force)
		groups = append(groups, rules)
		warnings = append(warnings, warns...)
		sources = append(sources, fmt.Sprintf("%s (%d map entries)", filepath.Base(mapPath), len(rules)))
	}
	rules, dupWarns := mergeRules(groups...)
	warnings = append(warnings, dupWarns...)
	body := renderRedirects(rules, sources)

	if out != "" {
		if err := os.WriteFile(out, []byte(body), 0o644); err != nil {
			return fmt.Errorf("writing --out: %w", err)
		}
	}

	if config.FromContext(ctx).JSONOutput {
		if warnings == nil {
			warnings = []string{}
		}
		res := map[string]any{"rules": len(rules), "skipped": warnings, "out": out}
		if out == "" {
			res["redirects"] = body
		}

		return render.JSON(io.Out, res)
	}

	if out == "" {
		fmt.Fprint(io.Out, body)
	}
	for _, w := range warnings {
		fmt.Fprintln(io.ErrOut, "warning: "+w)
	}
	where := out
	if where == "" {
		where = "stdout"
	}
	fmt.Fprintf(io.ErrOut, "%d redirect rules to %s (%d skipped)\n", len(rules), where, len(warnings))

	return nil
}
