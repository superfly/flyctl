package pages

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/skratchdot/open-golang/open"
	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flypages"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newSites() *cobra.Command {
	const (
		short = "List and inspect your static sites"
		long  = `List and inspect the static sites in an organization: each site's
name, URL and status, and the deployments it keeps for rollbacks.`
	)

	cmd := command.New("sites", short, long, nil)
	cmd.AddCommand(newSitesList(), newSitesShow())

	return cmd
}

func newSitesList() *cobra.Command {
	const (
		short = "List the static sites in an organization"
		long  = `List the static sites in an organization, with each site's name,
status (live or suspended) and URL.`
	)

	cmd := command.New("list", short, long, run(runSitesList), requireSession)
	cmd.Aliases = []string{"ls"}
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly pages sites list --org my-org
  fly pages sites list --json`
	commonFlags(cmd, false)

	return cmd
}

func runSitesList(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	sites, err := client.ListSites(ctx)
	if err != nil {
		return err
	}

	if config.FromContext(ctx).JSONOutput {
		if sites == nil {
			sites = []flypages.Site{}
		}

		return render.JSON(io.Out, sites)
	}
	if len(sites) == 0 {
		fmt.Fprintln(io.Out, "No sites yet. Deploy one with: cd my-site && fly pages deploy")
		return nil
	}

	rows := make([][]string, 0, len(sites))
	for _, s := range sites {
		rows = append(rows, []string{s.Name, s.Status(), s.DefaultURL})
	}

	return render.Table(io.Out, "", rows, "Name", "Status", "URL")
}

func newSitesShow() *cobra.Command {
	const (
		short = "Show a site and its deployments"
		long  = `Show a static site's URL, ID, status and caching, and the
deployments it keeps, newest first, with each one's ID and preview URL.
Roll back to one with fly pages rollback --deploy <id>.`
	)

	cmd := command.New("show", short, long, run(runSitesShow), requireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly pages sites show --name my-site
  fly pages sites show --name my-site --json`
	commonFlags(cmd, true)

	return cmd
}

func runSitesShow(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	site, err := findSite(ctx, client)
	if err != nil {
		return err
	}
	detail, err := client.GetSite(ctx, site.ID)
	if err != nil {
		return err
	}
	if config.FromContext(ctx).JSONOutput {
		if detail.Deployments == nil {
			detail.Deployments = []flypages.Deployment{}
		}

		return render.JSON(io.Out, detail)
	}

	s := detail.Site
	status := s.Status()
	if s.Suspended && s.SuspendReason != "" {
		status += " (" + s.SuspendReason + ")"
	}
	rows := [][]string{{s.Name, s.DefaultURL, s.ID, status}}
	cols := []string{"Name", "URL", "ID", "Status"}
	if s.Visibility != "" {
		rows[0] = append(rows[0], s.Visibility)
		cols = append(cols, "Visibility")
	}
	if s.IPRate != nil {
		rows[0] = append(rows[0], s.IPRate.String())
		cols = append(cols, "IP Rate")
	}
	if s.HTMLCache != nil {
		rows[0] = append(rows[0], s.HTMLCache.String())
		cols = append(cols, "HTML Cache")
	}
	if err := render.VerticalTable(io.Out, "Site", rows, cols...); err != nil {
		return err
	}

	if len(detail.Deployments) == 0 {
		return nil
	}
	deps := make([][]string, 0, len(detail.Deployments))
	for _, d := range detail.Deployments {
		live := ""
		if d.ID == s.CurrentDeploymentID {
			live = "*"
		}
		deps = append(deps, []string{live, d.ID, d.Status, strconv.Itoa(d.FileCount), d.PreviewURL})
	}
	if err := render.Table(io.Out, "Deployments (newest first)", deps, "Live", "ID", "Status", "Files", "Preview URL"); err != nil {
		return err
	}
	fmt.Fprintf(io.ErrOut, "Roll back with: fly pages rollback --name %s --deploy <id>\n", s.Name)

	return nil
}

func newRollback() *cobra.Command {
	const (
		short = "Make an earlier deployment of a site live"
		long  = `Make a retained deployment of a static site live again. Nothing is
uploaded: the site switches to files it already has, at once.

With --deploy it makes that deployment live; without it, the newest
deployment that isn't live. fly pages sites show lists them.`
	)

	cmd := command.New("rollback", short, long, run(runRollback), requireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly pages rollback --name my-site
  fly pages rollback --name my-site --deploy dep_123`
	commonFlags(cmd, true)
	flag.Add(cmd, flag.String{
		Name:        "deploy",
		Description: "The deployment ID to make live (default: the previous deployment)",
	})

	return cmd
}

func runRollback(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	site, err := findSite(ctx, client)
	if err != nil {
		return err
	}

	depID := flag.GetString(ctx, "deploy")
	if depID == "" {
		detail, err := client.GetSite(ctx, site.ID)
		if err != nil {
			return err
		}
		if depID = detail.PreviousDeployment(); depID == "" {
			return fmt.Errorf("%s has no earlier deployment to roll back to (see fly pages sites show --name %s)", site.Name, site.Name)
		}
	}

	res, err := client.Rollback(ctx, site.ID, depID)
	if err != nil {
		return err
	}
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, res)
	}
	fmt.Fprintf(io.Out, "%s rolled back to %s, live at %s\n", io.ColorScheme().SuccessIcon(), res.Deployment.ID, res.URL)

	return nil
}

func newOpen() *cobra.Command {
	const (
		short = "Open a site in your browser"
		long  = `Open a static site's URL in your web browser. The URL is printed
too, so this works over SSH or in a script, where nothing can be opened.`
	)

	cmd := command.New("open", short, long, run(runOpen), requireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly pages open --name my-site
  fly pages open --name my-site --json`
	commonFlags(cmd, true)

	return cmd
}

func runOpen(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	site, err := findSite(ctx, client)
	if err != nil {
		return err
	}
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, map[string]string{"url": site.DefaultURL})
	}
	fmt.Fprintln(io.Out, site.DefaultURL)
	if io.IsInteractive() {
		if err := open.Run(site.DefaultURL); err != nil {
			fmt.Fprintf(io.ErrOut, "couldn't open a browser: %v\n", err)
		}
	}

	return nil
}

func newPrivate() *cobra.Command {
	const (
		short = "Require an access token to view a site"
		long  = `Make a static site private: visitors need its access token. The
token is printed once, with a link that carries it and sets a cookie.
Run it again to replace the token; fly pages public removes the gate.`
	)

	cmd := command.New("private", short, long, run(func(ctx context.Context) error { return setVisibility(ctx, "private") }), requireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly pages private --name my-site
  fly pages private --name my-site --json`
	commonFlags(cmd, true)

	return cmd
}

func newPublic() *cobra.Command {
	const (
		short = "Let anyone view a private site"
		long  = `Make a private static site public again: remove its access token
so anyone with the URL can view it.`
	)

	cmd := command.New("public", short, long, run(func(ctx context.Context) error { return setVisibility(ctx, "public") }), requireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly pages public --name my-site`
	commonFlags(cmd, true)

	return cmd
}

func setVisibility(ctx context.Context, visibility string) error {
	io := iostreams.FromContext(ctx)
	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	site, err := findSite(ctx, client)
	if err != nil {
		return err
	}
	out, raw, err := client.SetVisibility(ctx, site.ID, visibility)
	if err != nil {
		return err
	}
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, raw)
	}

	cs := io.ColorScheme()
	if visibility == "private" {
		fmt.Fprintf(io.Out, "%s %s is private: it requires an access token.\n", cs.SuccessIcon(), site.Name)
		fmt.Fprintf(io.Out, "Shareable link (sets a session cookie): %s\n", out.AccessURL)
		fmt.Fprintf(io.Out, "Or send the header: Authorization: Bearer %s\n", out.AccessToken)
		fmt.Fprintln(io.ErrOut, "Run fly pages private again to replace the token, or fly pages public to remove it.")
	} else {
		fmt.Fprintf(io.Out, "%s %s is public at %s\n", cs.SuccessIcon(), site.Name, out.DefaultURL)
	}

	return nil
}

var analyticsGroups = []string{"variant", "client_class", "status", "path"}

func newAnalytics() *cobra.Command {
	const (
		short = "Show a site's request counts"
		long  = `Show a static site's server-side request counts: totals, HTML versus
markdown, requests by client class (browsers, search bots, AI crawlers
and agents), by status, and the top paths.`
	)

	cmd := command.New("analytics", short, long, run(runAnalytics), requireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly pages analytics --name my-site
  fly pages analytics --name my-site --days 30 --group-by client_class
  fly pages analytics --name my-site --json`
	commonFlags(cmd, true)
	flag.Add(cmd,
		flag.Int{Name: "days", Description: "The window, in days", Default: 7},
		flag.Int{Name: "limit", Description: "How many top paths to show", Default: 20},
		flag.String{Name: "group-by", Description: "Show one breakdown: " + strings.Join(analyticsGroups, ", ")},
	)

	return cmd
}

func runAnalytics(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	groupBy := flag.GetString(ctx, "group-by")
	if groupBy != "" && !contains(analyticsGroups, groupBy) {
		return fmt.Errorf("--group-by must be one of %s", strings.Join(analyticsGroups, ", "))
	}
	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	site, err := findSite(ctx, client)
	if err != nil {
		return err
	}
	a, raw, err := client.Analytics(ctx, site.ID, flag.GetInt(ctx, "days"), flag.GetInt(ctx, "limit"))
	if err != nil {
		return err
	}
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, raw)
	}
	printAnalytics(io, site.Name, a, groupBy)

	return nil
}

// clientOrder is how client classes are listed; others follow, sorted.
var clientOrder = []string{"browser", "search_bot", "ai_crawler", "ai_agent", "ai_unsplit", "other_bot", "unknown"}

func printAnalytics(io *iostreams.IOStreams, name string, a *flypages.Analytics, groupBy string) {
	w := io.Out
	show := func(g string) bool { return groupBy == "" || groupBy == g }

	fmt.Fprintf(w, "Analytics for %s, last %d days\n", name, a.WindowDays)
	fmt.Fprintf(w, "  requests %d   bytes %d\n", a.Totals.Requests, a.Totals.Bytes)

	if show("variant") && len(a.Variants) > 0 {
		rows := [][]string{}
		for _, v := range orderedKeys(a.Variants, []string{"html", "markdown"}) {
			rows = append(rows, []string{v, strconv.FormatInt(a.Variants[v].Requests, 10)})
		}
		_ = render.Table(w, "By variant (HTML vs markdown)", rows, "Variant", "Requests")
	}
	if show("client_class") && len(a.Clients) > 0 {
		rows := [][]string{}
		for _, c := range orderedKeys(a.Clients, clientOrder) {
			s := a.Clients[c]
			rows = append(rows, []string{c, strconv.FormatInt(s.Requests, 10), strconv.FormatInt(s.VerifiedRequests, 10), flypages.HumanBytes(s.Bytes)})
		}
		_ = render.Table(w, "By client class", rows, "Class", "Requests", "Verified", "Bytes")
		if _, ok := a.Clients["ai_unsplit"]; ok {
			fmt.Fprintln(w, "(ai_unsplit: AI crawlers and agents counted together, before they were split)")
		}
	}
	if show("status") && len(a.Statuses) > 0 {
		rows := [][]string{}
		for _, code := range orderedKeys(a.Statuses, nil) {
			rows = append(rows, []string{code, strconv.FormatInt(a.Statuses[code], 10)})
		}
		_ = render.Table(w, "By status", rows, "Status", "Requests")
	}
	if show("path") && len(a.TopPaths) > 0 {
		rows := [][]string{}
		for _, p := range a.TopPaths {
			rows = append(rows, []string{p.Path, strconv.FormatInt(p.Requests, 10)})
		}
		_ = render.Table(w, "Top paths", rows, "Path", "Requests")
	}
}

func newUsage() *cobra.Command {
	const (
		short = "Show an organization's Fly Pages usage and limits"
		long  = `Show an organization's Fly Pages usage against its plan: bandwidth
this month, storage, sites, and the largest file a deploy may hold, with
any warning about a limit it is close to.`
	)

	cmd := command.New("usage", short, long, run(runUsage), requireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly pages usage --org my-org
  fly pages usage --json`
	commonFlags(cmd, false)

	return cmd
}

func runUsage(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	u, raw, err := client.Usage(ctx)
	if err != nil {
		return err
	}
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, raw)
	}

	org := u.OwnerSlug
	if org == "" {
		org = u.Owner
	}
	egress := "no limit"
	switch {
	case u.Egress.SoftLimit != nil && u.Egress.HardLimit != nil:
		egress = fmt.Sprintf("slowed past %s, suspended past %s", flypages.HumanBytes(*u.Egress.SoftLimit), flypages.HumanBytes(*u.Egress.HardLimit))
	case u.Egress.HardLimit != nil:
		egress = "suspended past " + flypages.HumanBytes(*u.Egress.HardLimit)
	case u.Egress.SoftLimit != nil:
		egress = "slowed past " + flypages.HumanBytes(*u.Egress.SoftLimit)
	}
	rows := [][]string{
		{"Bandwidth this month", fmt.Sprintf("%s (%s)", flypages.HumanBytes(u.Egress.Bytes), egress)},
		{"Storage", fmt.Sprintf("%s of %s", flypages.HumanBytes(u.Storage.Bytes), optBytes(u.Storage.Limit))},
	}
	if u.Sites != nil {
		limit := "no limit"
		if u.Sites.Limit != nil {
			limit = strconv.FormatInt(*u.Sites.Limit, 10)
		}
		rows = append(rows, []string{"Sites", fmt.Sprintf("%d of %s", u.Sites.Count, limit)})
	}
	rows = append(rows, []string{"Largest file", optBytes(u.Limits.MaxFileBytes)})
	if !u.Limits.AllowMedia && u.Limits.MaxMediaBytes != nil {
		rows = append(rows, []string{"Audio and video", "up to " + flypages.HumanBytes(*u.Limits.MaxMediaBytes)})
	}
	if err := render.Table(io.Out, fmt.Sprintf("Org %s, %s plan: %s", org, u.Plan, u.State), rows); err != nil {
		return err
	}
	for _, warning := range u.Warnings {
		fmt.Fprintf(io.Out, "! %s\n", warning)
	}
	if u.LimitsDoc != "" {
		fmt.Fprintf(io.Out, "Limits: %s\n", u.LimitsDoc)
	}

	return nil
}

func optBytes(n *int64) string {
	if n == nil {
		return "no limit"
	}

	return flypages.HumanBytes(*n)
}

func newLimits() *cobra.Command {
	const (
		short = "Show the Fly Pages plan limits"
		long  = `Show the limits of each Fly Pages plan, as the API enforces them:
file and storage sizes, sites, monthly bandwidth, and edge rules.`
	)

	cmd := command.New("limits", short, long, run(runLimits), requireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly pages limits
  fly pages limits --json`
	flag.Add(cmd, flag.JSONOutput())

	return cmd
}

func runLimits(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	cfg := config.FromContext(ctx)
	// The limits are public: no organization needed.
	client, err := flypages.New(ctx, flypages.Options{BaseURL: cfg.PagesBaseURL})
	if c, ok := ctx.Value(clientKey{}).(*flypages.Client); ok {
		client, err = c, nil
	}
	if err != nil {
		return err
	}
	raw, err := client.Limits(ctx)
	if err != nil {
		return err
	}
	if cfg.JSONOutput {
		return render.JSON(io.Out, raw)
	}

	var limits struct {
		DefaultPlan string                    `json:"default_plan"`
		Plans       map[string]map[string]any `json:"plans"`
	}
	if err := json.Unmarshal(raw, &limits); err != nil {
		return fmt.Errorf("decoding limits: %w", err)
	}
	plans := orderedKeys(limits.Plans, []string{"free", "paid"})
	keys := map[string]bool{}
	for _, p := range plans {
		for k := range limits.Plans[p] {
			if k != "plan" {
				keys[k] = true
			}
		}
	}
	rows := [][]string{}
	for _, k := range orderedKeys(keys, nil) {
		row := []string{k}
		for _, p := range plans {
			row = append(row, limitValue(k, limits.Plans[p][k]))
		}
		rows = append(rows, row)
	}

	return render.Table(io.Out, "Default plan: "+limits.DefaultPlan, rows, append([]string{"Limit"}, plans...)...)
}

func limitValue(key string, v any) string {
	switch n := v.(type) {
	case nil:
		return "no limit"
	case []any:
		parts := make([]string, 0, len(n))
		for _, p := range n {
			parts = append(parts, fmt.Sprint(p))
		}

		return strings.Join(parts, ", ")
	case float64:
		if strings.HasSuffix(key, "_bytes") {
			return flypages.HumanBytes(int64(n))
		}
		if strings.HasSuffix(key, "_bytes_per_sec") {
			return flypages.HumanBytes(int64(n)) + "/s"
		}

		return strconv.FormatFloat(n, 'f', -1, 64)
	default:
		return fmt.Sprint(v)
	}
}
