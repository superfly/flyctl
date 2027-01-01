package pages

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flypages"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
)

func newDomains() *cobra.Command {
	const (
		short = "Manage a site's custom domains"
		long  = `Add, list and remove a static site's custom domains. Adding one prints
the DNS records to set; HTTPS starts working once its certificate is issued.`
	)

	cmd := command.New("domains", short, long, nil)
	cmd.AddCommand(newDomainsAdd(), newDomainsList(), newDomainsRemove())

	return cmd
}

func newDomainsAdd() *cobra.Command {
	const (
		short = "Add a custom domain to a site"
		long  = `Add a custom domain to a static site and print the DNS records to set
at your registrar. It then waits, up to 15 minutes, for the certificate
to be issued; pass --no-wait to return at once.`
	)

	cmd := command.New("add <hostname>", short, long, run(runDomainsAdd), requireSession)
	cmd.Args = cobra.ExactArgs(1)
	cmd.Example = `  fly pages domains add www.example.com --name my-site
  fly pages domains add www.example.com --name my-site --no-wait --json`
	commonFlags(cmd, true)
	flag.Add(cmd,
		flag.Bool{Name: "no-wait", Description: "Don't wait for the certificate to be issued"},
		flag.YesNoop(),
	)

	return cmd
}

// domainPoll is how often, and how many times, domains add rechecks the certificate.
var (
	domainPoll  = 5 * time.Second
	domainPolls = 180
)

func runDomainsAdd(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	jsonOut := config.FromContext(ctx).JSONOutput
	hostname := strings.ToLower(strings.TrimSpace(flag.FirstArg(ctx)))

	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	site, err := findSite(ctx, client)
	if err != nil {
		return err
	}
	d, err := client.AddDomain(ctx, site.ID, hostname)
	if err != nil {
		return err
	}

	if !jsonOut {
		fmt.Fprintf(io.Out, "Added %s to %s\n\n", d.Hostname, site.Name)
		printRecords(io, d.DNSRecords)
	}

	if d.CertStatus != "active" && !flag.GetBool(ctx, "no-wait") {
		if !jsonOut {
			fmt.Fprintln(io.ErrOut, "\nWaiting for the certificate (set the DNS records above)")
		}
		if d, err = waitForCert(ctx, client, site.ID, d); err != nil {
			return err
		}
	}

	if jsonOut {
		return render.JSON(io.Out, d)
	}
	switch d.CertStatus {
	case "active":
		fmt.Fprintf(io.Out, "\n%s %s is live over HTTPS.\n", io.ColorScheme().SuccessIcon(), d.Hostname)
	default:
		fmt.Fprintf(io.Out, "\nCertificate: %s. HTTPS works once it is issued; check with fly pages domains list.\n", d.CertStatus)
	}

	return nil
}

func waitForCert(ctx context.Context, client *flypages.Client, siteID string, d *flypages.Domain) (*flypages.Domain, error) {
	io := iostreams.FromContext(ctx)
	last := d.CertStatus
	for i := 0; i < domainPolls; i++ {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(domainPoll):
		}
		cur, err := client.GetDomain(ctx, siteID, d.ID)
		if err != nil {
			continue // DNS and issuance are slow; keep checking
		}
		d = cur
		if d.CertStatus != last {
			fmt.Fprintf(io.ErrOut, "  %s\n", d.CertStatus)
			last = d.CertStatus
		}
		if d.CertStatus == "active" {
			break
		}
	}

	return d, nil
}

func printRecords(io *iostreams.IOStreams, records []flypages.DNSRecord) {
	if len(records) == 0 {
		fmt.Fprintln(io.Out, "(No DNS records returned: certificates are set up by hand for this deployment.)")
		return
	}
	rows := make([][]string, 0, len(records))
	for _, r := range records {
		rows = append(rows, []string{r.Type, r.Name, r.Value, r.Purpose})
	}
	_ = render.Table(io.Out, "Set these DNS records at your registrar", rows, "Type", "Name", "Value", "Purpose")
}

func newDomainsList() *cobra.Command {
	const (
		short = "List a site's custom domains"
		long  = `List a static site's custom domains and the state of each one's
certificate (active once HTTPS works).`
	)

	cmd := command.New("list", short, long, run(runDomainsList), requireSession)
	cmd.Aliases = []string{"ls"}
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly pages domains list --name my-site
  fly pages domains list --name my-site --json`
	commonFlags(cmd, true)

	return cmd
}

func runDomainsList(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	site, err := findSite(ctx, client)
	if err != nil {
		return err
	}
	domains, err := client.ListDomains(ctx, site.ID)
	if err != nil {
		return err
	}
	if config.FromContext(ctx).JSONOutput {
		if domains == nil {
			domains = []flypages.Domain{}
		}

		return render.JSON(io.Out, domains)
	}
	if len(domains) == 0 {
		fmt.Fprintf(io.Out, "%s has no custom domains. Add one with: fly pages domains add <hostname> --name %s\n", site.Name, site.Name)
		return nil
	}
	rows := make([][]string, 0, len(domains))
	for _, d := range domains {
		rows = append(rows, []string{d.Hostname, d.CertStatus})
	}

	return render.Table(io.Out, "", rows, "Hostname", "Certificate")
}

func newDomainsRemove() *cobra.Command {
	const (
		short = "Remove a custom domain from a site"
		long  = `Remove a custom domain from a static site. Its certificate is deleted
and requests for it are no longer routed to the site.`
	)

	cmd := command.New("remove <hostname>", short, long, run(runDomainsRemove), requireSession)
	cmd.Aliases = []string{"rm"}
	cmd.Args = cobra.ExactArgs(1)
	cmd.Example = `  fly pages domains remove www.example.com --name my-site
  fly pages domains remove www.example.com --name my-site --yes`
	commonFlags(cmd, true)
	flag.Add(cmd, flag.Yes())

	return cmd
}

func runDomainsRemove(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	hostname := strings.ToLower(strings.TrimSpace(flag.FirstArg(ctx)))
	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	site, err := findSite(ctx, client)
	if err != nil {
		return err
	}
	domains, err := client.ListDomains(ctx, site.ID)
	if err != nil {
		return err
	}
	var target *flypages.Domain
	for i := range domains {
		if domains[i].Hostname == hostname {
			target = &domains[i]
		}
	}
	if target == nil {
		return fmt.Errorf("%s has no custom domain %q", site.Name, hostname)
	}

	if !flag.GetYes(ctx) {
		ok, err := prompt.Confirmf(ctx, "Remove %s from %s? Its certificate is deleted.", hostname, site.Name)
		switch {
		case prompt.IsNonInteractive(err):
			return prompt.NonInteractiveError("--yes is required to remove a domain when not running interactively")
		case err != nil:
			return err
		case !ok:
			return nil
		}
	}

	if err := client.DeleteDomain(ctx, site.ID, target.ID); err != nil {
		return err
	}
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, map[string]any{"deleted": true, "domain": target})
	}
	fmt.Fprintf(io.Out, "%s %s removed from %s\n", io.ColorScheme().SuccessIcon(), hostname, site.Name)

	return nil
}
