package pages

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/flypages"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newRules() *cobra.Command {
	const (
		short = "Manage a site's edge rules"
		long  = `Manage the edge rules a static site checks before serving anything:
blocks, allows, redirects and rate limits by path, IP, method, host,
header or client class.

A _rules file in a deploy ships with it, rolls back with it and applies
to its preview URL. Overrides added with block and allow take effect
without a deploy, are checked first, survive rollbacks and can expire.`
	)

	cmd := command.New("rules", short, long, nil)
	cmd.AddCommand(
		newRulesList(), newRulesCheck(), newRulesOverride("block"), newRulesOverride("allow"),
		newRulesUnblock(), newRulesMode(), newRulesStats(), newRulesClasses(),
	)

	return cmd
}

func newRulesList() *cobra.Command {
	const (
		short = "List a site's edge rules"
		long  = `List a static site's edge rules: its overrides, which are checked
first, then the rules from the live deployment's _rules file, or from
another deployment's with --deploy.`
	)

	cmd := command.New("list", short, long, run(runRulesList), requireSession)
	cmd.Aliases = []string{"ls"}
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly pages rules list --name my-site
  fly pages rules list --name my-site --deploy dep_123 --json`
	commonFlags(cmd, true)
	flag.Add(cmd, flag.String{Name: "deploy", Description: "Show a retained deployment's rules (what its preview URL enforces)"})

	return cmd
}

func runRulesList(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	site, err := findSite(ctx, client)
	if err != nil {
		return err
	}
	rs, raw, err := client.ListRules(ctx, site.ID, flag.GetString(ctx, "deploy"))
	if err != nil {
		return err
	}
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, raw)
	}
	printRules(io.Out, rs)

	return nil
}

func printRules(w io.Writer, rs *flypages.RuleSet) {
	if len(rs.Overrides) == 0 && len(rs.Rules) == 0 {
		fmt.Fprintln(w, "No edge rules. Add a _rules file to your site, or use fly pages rules block.")
		return
	}
	if len(rs.Overrides) > 0 {
		rows := [][]string{}
		for _, r := range rs.Overrides {
			rows = append(rows, []string{r.ID, ruleText(r), r.ExpiresAt, r.Note})
		}
		_ = render.Table(w, "Overrides (checked first)", rows, "ID", "Rule", "Expires", "Note")
	}
	if len(rs.Rules) > 0 {
		dep := rs.DeploymentID
		if len(dep) > 8 {
			dep = dep[:8]
		}
		rows := [][]string{}
		for _, r := range rs.Rules {
			rows = append(rows, []string{r.ID, strconv.Itoa(r.Line), ruleText(r)})
		}
		_ = render.Table(w, "Deploy rules (_rules, deployment "+dep+")", rows, "ID", "Line", "Rule")
	}
}

// ruleText renders a rule in _rules syntax.
func ruleText(r flypages.EdgeRule) string {
	parts := []string{r.Action}
	add := func(k, v string) {
		if strings.ContainsAny(v, " \t") {
			v = `"` + v + `"`
		}
		parts = append(parts, k+"="+v)
	}
	if len(r.Methods) > 0 {
		add("method", strings.Join(r.Methods, ","))
	}
	if len(r.Hosts) > 0 {
		add("host", strings.Join(r.Hosts, ","))
	}
	if r.Path != "" {
		add("path", r.Path)
	}
	if len(r.IPs) > 0 {
		add("ip", strings.Join(r.IPs, ","))
	}
	if len(r.Clients) > 0 {
		add("client", strings.Join(r.Clients, ","))
	}
	if r.Verified != nil {
		add("verified", strconv.FormatBool(*r.Verified))
	}
	for _, h := range r.Headers {
		if h.Value != nil {
			add("header", h.Name+":"+*h.Value)
		} else {
			add("header", h.Name)
		}
	}
	if r.To != "" {
		add("to", r.To)
	}
	if r.Status != 0 {
		add("status", strconv.Itoa(r.Status))
	}
	if r.Rate != nil {
		unit := map[int64]string{1: "s", 60: "m", 3600: "h"}[r.Rate.Period]
		add("rate", fmt.Sprintf("%d/%s", r.Rate.Requests, unit))
	}
	if r.Burst > 0 {
		add("burst", strconv.FormatInt(r.Burst, 10))
	}
	if r.Mode == "log" {
		add("mode", "log")
	}

	return strings.Join(parts, " ")
}

func newRulesOverride(action string) *cobra.Command {
	short := "Block requests to a site right away"
	long := `Add an override that blocks matching requests to a static site. It
takes effect without a deploy, is checked before the deploy's _rules,
survives rollbacks, and can expire with --expires.`
	example := `  fly pages rules block --name my-site --ip 203.0.113.0/24 --expires 24h
  fly pages rules block --name my-site --path /admin/* --client ai_crawler --note "no crawling"`
	if action == "allow" {
		short = "Allow requests to a site ahead of its rules"
		long = `Add an override that allows matching requests to a static site ahead
of any block. It takes effect without a deploy, survives rollbacks, and
can expire with --expires.`
		example = `  fly pages rules allow --name my-site --ip 198.51.100.7
  fly pages rules allow --name my-site --ip 198.51.100.7 --path /admin/* --expires 1h`
	}

	cmd := command.New(action, short, long, run(func(ctx context.Context) error { return runRulesOverride(ctx, action) }), requireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = example
	commonFlags(cmd, true)
	flag.Add(cmd,
		flag.String{Name: "ip", Description: "IP or CIDR to match (comma-separated for several)"},
		flag.String{Name: "path", Description: "Path pattern to match, e.g. /admin/*"},
		flag.String{Name: "method", Description: "HTTP methods to match, comma-separated"},
		flag.String{Name: "host", Description: "Hostnames to match, comma-separated"},
		flag.String{Name: "header", Description: "Header to match: Name (present) or 'Name: value'"},
		flag.String{Name: "client", Description: "Client classes to match, comma-separated (see fly pages rules classes)"},
		flag.String{Name: "verified", Description: "true: only clients verified by their published IPs; false: only unverified ones"},
		flag.String{Name: "mode", Description: "log: count matches without acting on them (default enforce)"},
		flag.String{Name: "expires", Description: "Remove it automatically after this long, e.g. 30m, 24h, 7d"},
		flag.String{Name: "note", Description: "Why (shown in fly pages rules list)"},
	)

	return cmd
}

func runRulesOverride(ctx context.Context, action string) error {
	io := iostreams.FromContext(ctx)
	req := map[string]any{"action": action}
	for flagName, key := range map[string]string{
		"ip": "ip", "path": "path", "method": "method", "host": "host", "header": "header", "client": "client",
		"verified": "verified", "mode": "mode", "expires": "expires_in", "note": "note",
	} {
		if v := flag.GetString(ctx, flagName); v != "" {
			req[key] = v
		}
	}
	matched := false
	for _, k := range []string{"ip", "path", "method", "host", "header", "client"} {
		if _, ok := req[k]; ok {
			matched = true
		}
	}
	if !matched {
		return errors.New("give at least one of --ip, --path, --method, --host, --client or --header")
	}

	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	site, err := findSite(ctx, client)
	if err != nil {
		return err
	}
	ov, raw, err := client.CreateOverride(ctx, site.ID, req)
	if err != nil {
		return err
	}
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, raw)
	}
	when := "until removed"
	if ov.ExpiresAt != "" {
		when = "until " + ov.ExpiresAt
	}
	fmt.Fprintf(io.Out, "%s %s: %s (%s), %s\n", io.ColorScheme().SuccessIcon(), site.Name, ruleText(*ov), ov.ID, when)

	return nil
}

func newRulesUnblock() *cobra.Command {
	const (
		short = "Remove a site's rule overrides"
		long  = `Remove a static site's override by its ID, or with --ip every block
override aimed at exactly that IP or CIDR. Rules in _rules files change
only with a deploy.`
	)

	cmd := command.New("unblock [override-id]", short, long, run(runRulesUnblock), requireSession)
	cmd.Aliases = []string{"remove", "rm"}
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  fly pages rules unblock --name my-site --ip 203.0.113.0/24
  fly pages rules unblock ov_123 --name my-site --yes`
	commonFlags(cmd, true)
	flag.Add(cmd,
		flag.String{Name: "ip", Description: "Remove the block overrides for exactly this IP or CIDR"},
		flag.YesNoop(),
	)

	return cmd
}

func runRulesUnblock(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	id, ip := flag.FirstArg(ctx), flag.GetString(ctx, "ip")
	if (id == "") == (ip == "") {
		return errors.New("name the override to remove: its ID, or --ip <ip-or-cidr>")
	}
	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	site, err := findSite(ctx, client)
	if err != nil {
		return err
	}
	deleted, raw, err := client.DeleteOverrides(ctx, site.ID, id, ip)
	if err != nil {
		return err
	}
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, raw)
	}
	if len(deleted) == 0 {
		fmt.Fprintf(io.Out, "No block override for %s on %s.\n", ip, site.Name)
		return nil
	}
	for _, r := range deleted {
		fmt.Fprintf(io.Out, "%s removed %s: %s\n", io.ColorScheme().SuccessIcon(), r.ID, ruleText(r))
	}

	return nil
}

func newRulesCheck() *cobra.Command {
	const (
		short = "Check a _rules file without deploying"
		long  = `Check a _rules file with the same compiler a deploy uses, and print
each problem with its line. With no file it checks _rules in the
directory fly pages deploy would publish. Exits non-zero if it's invalid.`
	)

	cmd := command.New("check [file]", short, long, run(runRulesCheck), requireSession)
	cmd.Args = cobra.MaximumNArgs(1)
	cmd.Example = `  fly pages rules check
  fly pages rules check public/_rules --json`
	commonFlags(cmd, false)

	return cmd
}

func runRulesCheck(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	file := flag.FirstArg(ctx)
	if file == "" {
		file = "_rules"
		if st, err := os.Stat("public"); err == nil && st.IsDir() {
			file = filepath.Join("public", "_rules")
		}
	}
	content, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	res, raw, err := client.CheckRules(ctx, string(content))
	if err != nil {
		return err
	}
	if config.FromContext(ctx).JSONOutput {
		if err := render.JSON(io.Out, raw); err != nil {
			return err
		}
	} else {
		fmt.Fprint(io.Out, checkReport(file, res))
	}
	if !res.Valid {
		// The report is the output; exit non-zero without another error.
		fmt.Fprintf(io.ErrOut, "%d error%s: a deploy with %s would fail\n", len(res.Errors), plural(len(res.Errors)), file)
		return &flyerr.ExitCodeError{Code: 1}
	}

	return nil
}

func checkReport(file string, res *flypages.RulesCheck) string {
	var b strings.Builder
	if res.Valid {
		fmt.Fprintf(&b, "%s: %d rule%s, valid\n", file, res.Count, plural(res.Count))
		return b.String()
	}
	errs := res.Errors
	line := func(e flypages.RuleError) int {
		if e.Line == nil {
			return 0
		}

		return *e.Line
	}
	sort.SliceStable(errs, func(i, j int) bool { return line(errs[i]) < line(errs[j]) })
	for _, e := range errs {
		if e.Line != nil {
			fmt.Fprintf(&b, "%s:%d: %s\n", file, *e.Line, e.Reason)
		} else {
			fmt.Fprintf(&b, "%s: %s\n", file, e.Reason)
		}
	}

	return b.String()
}

func newRulesMode() *cobra.Command {
	const (
		short = "Switch edge rules between log and enforce"
		long  = `Switch a static site's edge rules between enforce and log. In log
mode a rule changes nothing but counts what it would have done (see fly
pages rules stats). With an override ID, switch only that override.`
	)

	cmd := command.New("mode [override-id] <log|enforce>", short, long, run(runRulesMode), requireSession)
	cmd.Args = cobra.RangeArgs(1, 2)
	cmd.Example = `  fly pages rules mode log --name my-site
  fly pages rules mode ov_123 enforce --name my-site`
	commonFlags(cmd, true)

	return cmd
}

func runRulesMode(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	args := flag.Args(ctx)
	target, mode := "", args[len(args)-1]
	if len(args) == 2 {
		target = args[0]
	}
	if mode != "log" && mode != "enforce" {
		return errors.New("the mode must be log or enforce")
	}
	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	site, err := findSite(ctx, client)
	if err != nil {
		return err
	}
	jsonOut := config.FromContext(ctx).JSONOutput

	if target == "" {
		_, raw, err := client.UpdateSettings(ctx, site.ID, map[string]any{"rules_mode": mode})
		if err != nil {
			return err
		}
		if jsonOut {
			return render.JSON(io.Out, raw)
		}
		if mode == "log" {
			fmt.Fprintf(io.Out, "%s %s: every edge rule is log-only; matches are counted, nothing is enforced\n", io.ColorScheme().SuccessIcon(), site.Name)
		} else {
			fmt.Fprintf(io.Out, "%s %s: edge rules are enforced (rules marked mode=log stay log-only)\n", io.ColorScheme().SuccessIcon(), site.Name)
		}

		return nil
	}

	ov, raw, err := client.SetOverrideMode(ctx, site.ID, target, mode)
	if err != nil {
		return err
	}
	if jsonOut {
		return render.JSON(io.Out, raw)
	}
	fmt.Fprintf(io.Out, "%s %s %s: %s\n", io.ColorScheme().SuccessIcon(), site.Name, ov.ID, ruleText(*ov))

	return nil
}

func newRulesStats() *cobra.Command {
	const (
		short = "Show how often each edge rule matched"
		long  = `Show how often each of a static site's edge rules matched over the
last days, enforced or log-only, what it did and the top client classes.
With --samples, also print the sampled matches the site keeps.`
	)

	cmd := command.New("stats", short, long, run(runRulesStats), requireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly pages rules stats --name my-site
  fly pages rules stats --name my-site --days 30 --samples`
	commonFlags(cmd, true)
	flag.Add(cmd,
		flag.Int{Name: "days", Description: "The window, in days (1-90)", Default: 7},
		flag.Bool{Name: "samples", Description: "Also print sampled matches, if the site keeps them"},
	)

	return cmd
}

var (
	wouldVerb   = map[string]string{"block": "block", "allow": "allow", "redirect": "redirect", "limited": "rate-limit", "admitted": "admit"}
	outcomeVerb = map[string]string{"block": "blocked", "allow": "allowed", "redirect": "redirected", "limited": "rate-limited", "admitted": "admitted"}
)

func runRulesStats(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	site, err := findSite(ctx, client)
	if err != nil {
		return err
	}
	st, raw, err := client.RuleStats(ctx, site.ID, flag.GetInt(ctx, "days"))
	if err != nil {
		return err
	}
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, raw)
	}

	title := fmt.Sprintf("Rule matches for %s, last %d days", site.Name, st.WindowDays)
	if st.RulesMode == "log" {
		title += " (site-wide log mode: no rule is enforced)"
	}
	if len(st.Rules) == 0 {
		fmt.Fprintln(io.Out, title+": no matches")
		return nil
	}
	rows := [][]string{}
	for _, r := range st.Rules {
		for _, mode := range []string{"enforce", "log"} {
			m, ok := r.ByMode[mode]
			if !ok || m.Matches == 0 {
				continue
			}
			var did []string
			for _, o := range byCount(m.Outcomes) {
				verb := outcomeVerb[o]
				if mode == "log" {
					verb = "would " + wouldVerb[o]
				}
				did = append(did, fmt.Sprintf("%s %d", verb, m.Outcomes[o]))
			}
			var top []string
			for i, c := range byCount(m.Clients) {
				if i == 3 {
					break
				}
				top = append(top, fmt.Sprintf("%s %d", c, m.Clients[c]))
			}
			rows = append(rows, []string{r.ID, mode, strconv.FormatInt(m.Matches, 10), strconv.FormatInt(r.Last24h[mode].Matches, 10),
				strings.Join(did, ", "), strings.Join(top, ", ")})
		}
	}
	if err := render.Table(io.Out, title, rows, "Rule", "Mode", "Matches", "24h", "What It Did", "Top Clients"); err != nil {
		return err
	}
	if flag.GetBool(ctx, "samples") {
		samples := [][]string{}
		for _, r := range st.Rules {
			for _, s := range r.Samples {
				samples = append(samples, []string{r.ID, s.At, s.Mode, s.Outcome, s.Client, s.IPPrefix, s.Path})
			}
		}
		if len(samples) > 0 {
			return render.Table(io.Out, "Samples", samples, "Rule", "At", "Mode", "Outcome", "Client", "IP Prefix", "Path")
		}
	}

	return nil
}

// byCount lists keys by descending count, then name.
func byCount(m map[string]int64) []string {
	keys := orderedKeys(m, nil)
	sort.SliceStable(keys, func(i, j int) bool { return m[keys[i]] > m[keys[j]] })

	return keys
}

func newRulesClasses() *cobra.Command {
	const (
		short = "List the client classes edge rules can match"
		long  = `List the client classes a rule's client= can name, such as browser,
search_bot and ai_crawler, and the crawlers whose published IP ranges
verify them (verified=true).`
	)

	cmd := command.New("classes", short, long, run(runRulesClasses), requireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly pages rules classes
  fly pages rules classes --json`
	commonFlags(cmd, false)

	return cmd
}

func runRulesClasses(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	cc, raw, err := client.ClientClasses(ctx)
	if err != nil {
		return err
	}
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, raw)
	}
	rows := [][]string{}
	for _, c := range cc.Classes {
		rows = append(rows, []string{c.Name, c.Description, strings.Join(c.Verifiable, ", ")})
	}
	if err := render.Table(io.Out, "Client classes", rows, "Class", "Description", "Verifiable"); err != nil {
		return err
	}
	if len(cc.Verifiers) == 0 {
		return nil
	}
	rows = [][]string{}
	for _, v := range cc.Verifiers {
		state := fmt.Sprintf("%d prefixes", v.Prefixes)
		if v.Prefixes == 0 {
			state = "not fetched yet (claims stay unverified)"
		}
		if v.LastError != "" {
			state += "; last fetch failed"
		}
		rows = append(rows, []string{v.Name, v.Class, state})
	}

	return render.Table(io.Out, "Published IP ranges", rows, "Crawler", "Class", "State")
}
