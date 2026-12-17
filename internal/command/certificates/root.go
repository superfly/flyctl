package certificates

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/dustin/go-humanize"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/iostreams"

	"github.com/spf13/cobra"
)

func New() *cobra.Command {
	const (
		short = "Manage certificates"
		long  = `Manage TLS certificates for the custom hostnames an app serves. Add a
hostname with ` + "`fly certs add`" + `, point its DNS at the app, and the platform
issues a certificate for it once it can validate the hostname.
You can also upload your own certificate with ` + "`fly certs import`" + `.

Check progress and DNS problems with ` + "`fly certs check`" + `, and see DNS
record options with ` + "`fly certs setup`" + `.`
	)
	cmd := command.New("certs", short, long, nil)
	cmd.AddCommand(
		newCertificatesList(),
		newCertificatesAdd(),
		newCertificatesUpdate(),
		newCertificatesImport(),
		newCertificatesRemove(),
		newCertificatesCheck(),
		newCertificatesSetup(),
	)

	return cmd
}

// certificatesPageSize is how many certificates `fly certs list` asks for per request.
const certificatesPageSize = 50

func newCertificatesList() *cobra.Command {
	const (
		short = "List certificates for an app"
		long  = `List the certificates of the app from ` + "`--app`" + `, ` + "`FLY_APP`" + ` or fly.toml, with
each hostname, its source (Fly-managed or custom) and its status. See one
hostname in detail with ` + "`fly certs check`" + `.`
	)
	cmd := command.New("list", short, long, runCertificatesList,
		command.RequireSession,
		command.RequireAppName,
	)
	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.JSONOutput(),
	)
	cmd.Args = cobra.NoArgs

	return cmd
}

func newCertificatesAdd() *cobra.Command {
	const (
		short = "Add a certificate for an app"
		long  = `Request a Fly-managed TLS certificate for a hostname, such as
` + "`www.example.com`" + ` or ` + "`'*.example.com'`" + ` (quoted, so your shell doesn't expand
the asterisk). fly prints the DNS records to create: A and AAAA records
pointing at the app's IPs, plus a CNAME for the ACME DNS challenge for
wildcard hostnames. If fly reports that the app has no public IPs, run
` + "`fly ips allocate`" + `, then ` + "`fly certs setup`" + ` for the records to create.

After creating the records, follow validation with ` + "`fly certs check`" + `,
and see other DNS setups with ` + "`fly certs setup`" + `.

Each hostname gets an ECDSA and an RSA certificate, on P-384 and RSA 2048
by default. Pick other key types with ` + "`--key-type`" + `, such as
` + "`--key-type ecdsa-p256`" + `, and change them later with ` + "`fly certs update`" + `.`
	)
	cmd := command.New("add <hostname>", short, long, runCertificatesAdd,
		command.RequireSession,
		command.RequireAppName,
	)
	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.JSONOutput(),
		keyTypeFlag(),
	)
	cmd.Args = cobra.ExactArgs(1)
	cmd.Aliases = []string{"create"}

	return cmd
}

// keyTypeFlag picks the key types of a hostname's Fly-managed certificates. The values aren't
// checked here, so key types the platform adds later work without a new flyctl.
func keyTypeFlag() flag.StringSlice {
	return flag.StringSlice{
		Name: "key-type",
		Description: "Key types of the Fly-managed certificates, at most one ECDSA and one RSA: " +
			"ecdsa-p256, ecdsa-p384, rsa-2048, rsa-3072. Repeat or separate with commas. Only the listed " +
			"types get a certificate; the default is ecdsa-p384 and rsa-2048. Without an RSA certificate, " +
			"clients that don't support ECDSA can't connect.",
	}
}

func keyTypesFromFlag(ctx context.Context) []string {
	var keyTypes []string
	for _, k := range flag.GetStringSlice(ctx, "key-type") {
		if k = strings.ToLower(strings.TrimSpace(k)); k != "" {
			keyTypes = append(keyTypes, k)
		}
	}

	return keyTypes
}

func newCertificatesUpdate() *cobra.Command {
	const (
		short = "Change a hostname's certificate settings"
		long  = `Change the key types of a hostname's Fly-managed certificates with
` + "`--key-type`" + `, such as ` + "`--key-type ecdsa-p256,rsa-2048`" + `, or go back to the
defaults (ecdsa-p384 and rsa-2048) with ` + "`--default-key-types`" + `.

Only the listed types get a certificate: ` + "`--key-type ecdsa-p384`" + ` alone means no RSA
certificate, so clients that don't support ECDSA can't connect once the current
RSA certificate expires. A type left out isn't renewed; its current certificate
is served until it expires.

Certificates of other key types are replaced as soon as the platform can issue
new ones; follow progress with ` + "`fly certs check`" + `.

fly asks you to confirm. Pass ` + "`--yes`" + ` to skip the prompt; it's required
without a terminal.`
	)
	cmd := command.New("update <hostname>", short, long, runCertificatesUpdate,
		command.RequireSession,
		command.RequireAppName,
	)
	cmd.Example = `  fly certs update example.com --key-type ecdsa-p384,rsa-2048
  fly certs update example.com --key-type ecdsa-p384
  fly certs update example.com --default-key-types`
	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.JSONOutput(),
		flag.Yes(),
		keyTypeFlag(),
		flag.Bool{
			Name:        "default-key-types",
			Description: "Go back to the default key types, ecdsa-p384 and rsa-2048",
		},
	)
	cmd.Args = cobra.ExactArgs(1)

	return cmd
}

func runCertificatesUpdate(ctx context.Context) error {
	flapsClient := flapsutil.ClientFromContext(ctx)
	appName := appconfig.NameFromContext(ctx)
	hostname := flag.FirstArg(ctx)
	keyTypes := keyTypesFromFlag(ctx)
	defaults := flag.GetBool(ctx, "default-key-types")

	switch {
	case defaults && len(keyTypes) > 0:
		return fmt.Errorf("cannot specify both --key-type and --default-key-types")
	case !defaults && len(keyTypes) == 0:
		return fmt.Errorf("nothing to update: specify --key-type or --default-key-types")
	}

	io := iostreams.FromContext(ctx)
	if !flag.GetYes(ctx) {
		if confirmed, err := confirmKeyTypes(ctx, io, appName, hostname, keyTypes); err != nil || !confirmed {
			return err
		}
	}

	resp, err := flapsClient.UpdateCertificate(ctx, appName, hostname, fly.UpdateCertificateRequest{KeyTypes: keyTypes})
	if err != nil {
		return err
	}

	if config.FromContext(ctx).JSONOutput {
		render.JSON(io.Out, resp)

		return nil
	}

	colorize := io.ColorScheme()
	fmt.Fprintf(io.Out, "Key types for %s: %s\n", resp.Hostname, strings.Join(resp.KeyTypes, ", "))
	if pending := pendingKeyTypes(resp); len(pending) > 0 {
		fmt.Fprintf(io.Out, "Requesting new certificates for %s. Run %s to follow progress.\n",
			strings.Join(pending, ", "), colorize.Bold("fly certs check "+quoteHostname(hostname)))
	}

	return nil
}

// confirmKeyTypes asks before changing a hostname's key types, warning when only one is given:
// the hostname then gets one certificate, and the other type isn't renewed. Nil keyTypes means
// the defaults.
func confirmKeyTypes(ctx context.Context, io *iostreams.IOStreams, appName, hostname string, keyTypes []string) (bool, error) {
	if keyTypes == nil {
		return prompt.Confirm(ctx, fmt.Sprintf("Go back to the default key types (ecdsa-p384, rsa-2048) for %s on app %s?", hostname, appName))
	}

	if len(keyTypes) == 1 {
		certType, _, _ := strings.Cut(keyTypes[0], "-")
		other := "RSA"
		if certType == "rsa" {
			other = "ECDSA"
		}
		warning := fmt.Sprintf("%s will only get an %s certificate: %s certificates won't be issued or renewed.",
			hostname, strings.ToUpper(certType), other)
		if other == "RSA" {
			warning += " Clients that don't support ECDSA can't connect once any current RSA certificate expires."
		}
		fmt.Fprintf(io.ErrOut, "%s %s\n", io.ColorScheme().WarningIcon(), warning)
	}

	return prompt.Confirm(ctx, fmt.Sprintf("Change the key types for %s on app %s to %s?", hostname, appName, strings.Join(keyTypes, ", ")))
}

// pendingKeyTypes returns the requested key types no issued Fly-managed certificate has yet.
func pendingKeyTypes(resp *fly.CertificateDetailResponse) []string {
	have := map[string]bool{}
	issuedAny := false
	for _, cert := range resp.Certificates {
		if cert.Source == "custom" {
			continue
		}
		for _, issued := range cert.Issued {
			issuedAny = true
			have[issued.KeyType] = true
		}
	}
	if !issuedAny {
		// Nothing issued yet: the first certificates get these key types.
		return nil
	}

	var pending []string
	for _, k := range resp.KeyTypes {
		if !have[k] {
			pending = append(pending, k)
		}
	}

	return pending
}

func newCertificatesImport() *cobra.Command {
	const (
		short = "Import a custom certificate"
		long  = `Upload your own TLS certificate for a hostname. Pass the certificate chain and private key as PEM files
with ` + "`--fullchain`" + ` and ` + "`--private-key`" + `.

If fly still needs proof that you own the domain, it prints the DNS record
to add; add it, then run ` + "`fly certs check`" + `. Remove only the
custom certificate later with ` + "`fly certs remove --custom`" + `.`
	)
	cmd := command.New("import <hostname>", short, long, runCertificatesImport,
		command.RequireSession,
		command.RequireAppName,
	)
	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.String{
			Name:        "fullchain",
			Description: "Path to certificate chain file (PEM format)",
		},
		flag.String{
			Name:        "private-key",
			Description: "Path to private key file (PEM format)",
		},
		flag.JSONOutput(),
	)
	cmd.Args = cobra.ExactArgs(1)
	cmd.MarkFlagRequired("fullchain")
	cmd.MarkFlagRequired("private-key")

	return cmd
}

func runCertificatesImport(ctx context.Context) error {
	flapsClient := flapsutil.ClientFromContext(ctx)
	appName := appconfig.NameFromContext(ctx)
	hostname := flag.FirstArg(ctx)

	fullchainPath := flag.GetString(ctx, "fullchain")
	privateKeyPath := flag.GetString(ctx, "private-key")

	fullchain, err := os.ReadFile(fullchainPath)
	if err != nil {
		return fmt.Errorf("failed to read certificate file: %w", err)
	}

	privateKey, err := os.ReadFile(privateKeyPath)
	if err != nil {
		return fmt.Errorf("failed to read private key file: %w", err)
	}

	resp, err := flapsClient.CreateCustomCertificate(ctx, appName, fly.ImportCertificateRequest{
		Hostname:   hostname,
		Fullchain:  string(fullchain),
		PrivateKey: string(privateKey),
	})
	if err != nil {
		return err
	}

	io := iostreams.FromContext(ctx)
	colorize := io.ColorScheme()

	if config.FromContext(ctx).JSONOutput {
		render.JSON(io.Out, resp)

		return nil
	}

	fmt.Fprintf(io.Out, "Certificate uploaded for %s\n", colorize.Bold(resp.Hostname))

	var customCert *fly.CertificateDetail
	for i := range resp.Certificates {
		if resp.Certificates[i].Source == "custom" {
			customCert = &resp.Certificates[i]

			break
		}
	}

	if customCert == nil {
		return fmt.Errorf("unexpected response: no custom certificate in response")
	}

	switch customCert.Status {
	case "pending_ownership":
		ov := resp.DNSRequirements.Ownership
		fmt.Fprintln(io.Out)
		if strings.HasPrefix(hostname, "*.") {
			fmt.Fprintf(io.Out, "%s Your custom certificate is uploaded but not yet active. Add a TXT record to verify domain ownership.\n", colorize.WarningIcon())
		} else {
			fmt.Fprintf(io.Out, "%s Your custom certificate is uploaded but not yet active. Add a TXT or AAAA record to verify domain ownership.\n", colorize.WarningIcon())
		}
		fmt.Fprintln(io.Out)
		fmt.Fprintf(io.Out, "    %s  %s  %s\n", ov.Name, colorize.Cyan("TXT"), ov.AppValue)
		fmt.Fprintln(io.Out)
		fmt.Fprintf(io.Out, "Run %s to verify.\n", colorize.Bold("fly certs check "+quoteHostname(hostname)))
	case "active":
		fmt.Fprintln(io.Out)
		fmt.Fprintf(io.Out, "%s Certificate is active!\n", colorize.SuccessIcon())
		if customCert.ExpiresAt != nil && !customCert.ExpiresAt.IsZero() {
			fmt.Fprintf(io.Out, "Expires: %s\n", humanize.Time(*customCert.ExpiresAt))
		}
	}

	return nil
}

func newCertificatesRemove() *cobra.Command {
	const (
		short = "Remove a certificate from an app"
		long  = `Remove the certificates for a hostname from the app. Pass
` + "`--custom`" + ` to remove only an imported certificate and keep the
Fly-managed (ACME) one, or ` + "`--acme`" + ` to stop ACME issuance and keep the
custom one.

fly asks you to confirm. Pass ` + "`--yes`" + ` to skip the prompt; it's required
without a terminal.`
	)
	cmd := command.New("remove <hostname>", short, long, runCertificatesRemove,
		command.RequireSession,
		command.RequireAppName,
	)
	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.Yes(),
		flag.Bool{
			Name:        "custom",
			Description: "Remove only the custom certificate, keeping ACME certificates",
			Default:     false,
		},
		flag.Bool{
			Name:        "acme",
			Description: "Stop ACME certificate issuance, keeping custom certificates",
			Default:     false,
		},
	)
	cmd.Args = cobra.ExactArgs(1)
	cmd.Aliases = []string{"delete"}

	return cmd
}

func newCertificatesCheck() *cobra.Command {
	const (
		short = "Show certificate and DNS status"
		long  = `Ask the platform to check a hostname's certificates and DNS, then show
each certificate's status and any validation problems with suggested
fixes. If no certificate is active yet, fly prints the TXT record to add
when ownership still needs verifying, or points you to
` + "`fly certs setup`" + ` for DNS instructions. Run it again after changing DNS.`
	)
	cmd := command.New("check <hostname>", short, long, runCertificatesCheck,
		command.RequireSession,
		command.RequireAppName,
	)
	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.JSONOutput(),
	)
	cmd.Args = cobra.ExactArgs(1)
	cmd.Aliases = []string{"show"}

	return cmd
}

func newCertificatesSetup() *cobra.Command {
	const (
		short = "Show certificate setup instructions"
		long  = `Show the DNS records you can create to point a hostname at the app and
get its certificate validated: A and AAAA records, a CNAME alternative, the
ACME DNS challenge record and the ownership TXT record, with notes on when
each is needed. Run it after adding the hostname with ` + "`fly certs add`" + `
or ` + "`fly certs import`" + `.`
	)
	cmd := command.New("setup <hostname>", short, long, runCertificatesSetup,
		command.RequireSession,
		command.RequireAppName,
	)
	flag.Add(cmd,
		flag.App(),
		flag.AppConfig(),
		flag.JSONOutput(),
	)
	cmd.Args = cobra.ExactArgs(1)

	return cmd
}

func runCertificatesList(ctx context.Context) error {
	appName := appconfig.NameFromContext(ctx)
	flapsClient := flapsutil.ClientFromContext(ctx)

	// Follow the cursor so the list, and --json in particular, has every certificate.
	certs := []fly.CertificateSummary{} // non-nil, so --json prints [] for an app with none
	cursor := ""
	for {
		resp, err := flapsClient.ListCertificates(ctx, appName, &flaps.ListCertificatesOpts{
			Limit:  certificatesPageSize,
			Cursor: cursor,
		})
		if err != nil {
			return err
		}
		if resp == nil {
			break
		}
		certs = append(certs, resp.Certificates...)
		if resp.NextCursor == "" {
			break
		}
		// Stop rather than loop forever if the API stops making progress.
		if resp.NextCursor == cursor || len(resp.Certificates) == 0 {
			return fmt.Errorf("listing certificates for %s: the API stopped making progress at cursor %q", appName, resp.NextCursor)
		}
		cursor = resp.NextCursor
	}

	return printCertificates(ctx, certs)
}

func runCertificatesCheck(ctx context.Context) error {
	flapsClient := flapsutil.ClientFromContext(ctx)
	appName := appconfig.NameFromContext(ctx)
	hostname := flag.FirstArg(ctx)

	resp, err := flapsClient.CheckCertificate(ctx, appName, hostname)
	if err != nil {
		return err
	}

	io := iostreams.FromContext(ctx)
	colorize := io.ColorScheme()

	if config.FromContext(ctx).JSONOutput {
		render.JSON(io.Out, resp)

		return nil
	}

	printCertificateDetail(ctx, resp)

	if len(resp.ValidationErrors) > 0 {
		fmt.Fprintln(io.Out)
		for _, ve := range resp.ValidationErrors {
			fmt.Fprintf(io.Out, "%s %s\n", colorize.WarningIcon(), colorize.Yellow(ve.Message))
			if ve.Remediation != "" {
				fmt.Fprintf(io.Out, "  %s\n", ve.Remediation)
			}
		}
	}

	hasActive := false
	hasPendingOwnership := false
	for _, cert := range resp.Certificates {
		if cert.Status == "active" {
			hasActive = true
		}
		if cert.Status == "pending_ownership" {
			hasPendingOwnership = true
		}
	}

	fmt.Fprintln(io.Out)

	if hasActive {
		fmt.Fprintf(io.Out, "%s %s\n", colorize.SuccessIcon(), colorize.Green("Certificate is verified and active"))

		return nil
	}

	if hasPendingOwnership {
		ownership := resp.DNSRequirements.Ownership
		if ownership.Name != "" {
			fmt.Fprintln(io.Out, "Add this DNS record to verify domain ownership:")
			fmt.Fprintln(io.Out)
			fmt.Fprintf(io.Out, "  TXT %s → %s\n", ownership.Name, ownership.AppValue)
			fmt.Fprintln(io.Out)
			fmt.Fprintf(io.Out, "Run %s after adding the record.\n", colorize.Bold("fly certs check "+quoteHostname(hostname)))
		}

		return nil
	}

	fmt.Fprintf(io.Out, "Run %s to view DNS setup instructions.\n", colorize.Bold("fly certs setup "+quoteHostname(hostname)))

	return nil
}

func runCertificatesAdd(ctx context.Context) error {
	flapsClient := flapsutil.ClientFromContext(ctx)
	appName := appconfig.NameFromContext(ctx)
	hostname := flag.FirstArg(ctx)

	resp, err := tracing.WorkflowStep(ctx, "request_certificate", func(ctx context.Context) (*fly.CertificateDetailResponse, error) {
		return flapsClient.CreateACMECertificate(ctx, appName, fly.CreateCertificateRequest{
			Hostname: hostname,
			KeyTypes: keyTypesFromFlag(ctx),
		})
	})
	if err != nil {
		return err
	}

	if config.FromContext(ctx).JSONOutput {
		io := iostreams.FromContext(ctx)
		render.JSON(io.Out, resp)

		return nil
	}

	printCertAdded(ctx, hostname, resp)

	return nil
}

func quoteHostname(hostname string) string {
	if strings.Contains(hostname, "*") {
		return "'" + hostname + "'"
	}

	return hostname
}

func printCertAdded(ctx context.Context, hostname string, resp *fly.CertificateDetailResponse) {
	io := iostreams.FromContext(ctx)
	colorize := io.ColorScheme()

	var ipV4, ipV6 string
	if len(resp.DNSRequirements.A) > 0 {
		ipV4 = resp.DNSRequirements.A[0]
	}
	if len(resp.DNSRequirements.AAAA) > 0 {
		ipV6 = resp.DNSRequirements.AAAA[0]
	}

	isWildcard := strings.HasPrefix(hostname, "*.")
	quoted := quoteHostname(hostname)

	fmt.Fprintf(io.Out, "%s Certificate created for %s\n", colorize.SuccessIcon(), colorize.Bold(hostname))
	fmt.Fprintln(io.Out)

	if ipV4 == "" && ipV6 == "" {
		fmt.Fprintf(io.Out, "%s Your app has no public IP addresses.\n", colorize.WarningIcon())
		fmt.Fprintf(io.Out, "Run %s to allocate IPs.\n", colorize.Bold("fly ips allocate"))
	} else {
		fmt.Fprintln(io.Out, colorize.Bold("Recommended DNS setup:"))
		if ipV4 != "" {
			fmt.Fprintf(io.Out, "  %s    %s \u2192 %s\n", colorize.Cyan("A"), hostname, ipV4)
		}
		if ipV6 != "" {
			fmt.Fprintf(io.Out, "  %s %s \u2192 %s\n", colorize.Cyan("AAAA"), hostname, ipV6)
		}

		if ipV4 == "" {
			fmt.Fprintln(io.Out)
			fmt.Fprintf(io.Out, "Run %s to add an IPv4 address.\n", colorize.Bold("fly ips allocate"))
		}
	}

	if isWildcard {
		acme := resp.DNSRequirements.ACMEChallenge
		if acme.Name != "" && acme.Target != "" {
			fmt.Fprintln(io.Out)
			fmt.Fprintf(io.Out, "%s Wildcard certificates require DNS validation:\n", colorize.WarningIcon())
			fmt.Fprintf(io.Out, "  %s %s \u2192 %s\n", colorize.Cyan("CNAME"), acme.Name, acme.Target)
		}
	}

	if !isWildcard && needsAlternateHostname(hostname) {
		alternateHostname := getAlternateHostname(hostname)
		if strings.HasPrefix(alternateHostname, "www.") {
			fmt.Fprintln(io.Out)
			fmt.Fprintf(io.Out, "%s Run %s to cover the www subdomain.\n", colorize.Gray("Tip:"), colorize.Bold("fly certs add "+alternateHostname))
		}
	}

	fmt.Fprintln(io.Out)
	fmt.Fprintf(io.Out, "Run %s to check validation progress.\n", colorize.Bold("fly certs check "+quoted))
	fmt.Fprintf(io.Out, "Run %s for alternative DNS setups.\n", colorize.Bold("fly certs setup "+quoted))
}

func runCertificatesRemove(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	colorize := io.ColorScheme()
	flapsClient := flapsutil.ClientFromContext(ctx)
	appName := appconfig.NameFromContext(ctx)
	hostname := flag.FirstArg(ctx)
	customOnly := flag.GetBool(ctx, "custom")
	acmeOnly := flag.GetBool(ctx, "acme")

	if customOnly && acmeOnly {
		return fmt.Errorf("cannot specify both --custom and --acme")
	}

	if !flag.GetYes(ctx) {
		var message string
		if customOnly {
			message = fmt.Sprintf("Remove custom certificate for %s from app %s?", hostname, appName)
		} else if acmeOnly {
			message = fmt.Sprintf("Stop ACME certificate issuance for %s on app %s?", hostname, appName)
		} else {
			message = fmt.Sprintf("Remove certificate %s from app %s?", hostname, appName)
		}

		confirm, err := prompt.Confirm(ctx, message)
		if err != nil {
			return err
		}

		if !confirm {
			return nil
		}
	}

	var err error
	if customOnly {
		err = flapsClient.DeleteCustomCertificate(ctx, appName, hostname)
	} else if acmeOnly {
		err = flapsClient.DeleteACMECertificate(ctx, appName, hostname)
	} else {
		err = flapsClient.DeleteCertificate(ctx, appName, hostname)
	}
	if err != nil {
		return err
	}

	if customOnly {
		fmt.Fprintf(io.Out, "%s Custom certificate for %s deleted from app %s\n",
			colorize.SuccessIcon(),
			colorize.Bold(hostname),
			colorize.Bold(appName),
		)
	} else if acmeOnly {
		fmt.Fprintf(io.Out, "%s ACME certificate issuance stopped for %s on app %s\n",
			colorize.SuccessIcon(),
			colorize.Bold(hostname),
			colorize.Bold(appName),
		)
	} else {
		fmt.Fprintf(io.Out, "%s Certificate %s deleted from app %s\n",
			colorize.SuccessIcon(),
			colorize.Bold(hostname),
			colorize.Bold(appName),
		)
	}

	return nil
}

func runCertificatesSetup(ctx context.Context) error {
	flapsClient := flapsutil.ClientFromContext(ctx)
	appName := appconfig.NameFromContext(ctx)
	hostname := flag.FirstArg(ctx)

	resp, err := flapsClient.CheckCertificate(ctx, appName, hostname)
	if err != nil {
		return err
	}

	opts := computeDNSOptions(hostname, resp)

	if config.FromContext(ctx).JSONOutput {
		return render.JSON(iostreams.FromContext(ctx).Out, CertificatesSetupResponse{
			CertificateDetailResponse: resp,
			DNSOptions:                opts.forJSON(),
		})
	}

	printDNSOptions(ctx, opts)

	return nil
}

func printCertificateDetail(ctx context.Context, resp *fly.CertificateDetailResponse) {
	io := iostreams.FromContext(ctx)
	colorize := io.ColorScheme()

	myprnt := func(label string, value string) {
		fmt.Fprintf(io.Out, "  %s = %s\n", colorize.Gray(fmt.Sprintf("%-23s", label)), value)
	}

	var customCert, flyCert *fly.CertificateDetail
	for i := range resp.Certificates {
		if resp.Certificates[i].Source == "custom" {
			customCert = &resp.Certificates[i]
		} else {
			flyCert = &resp.Certificates[i]
		}
	}

	if customCert == nil {
		if flyCert != nil {
			printCertSection(colorize, myprnt, resp.Hostname, flyCert, "")
		} else {
			// No certificate rows yet. If validation already passed the
			// server is issuing; only an unconfigured hostname is "Not verified".
			if resp.Configured {
				myprnt("Status", colorize.Yellow("Issuing..."))
			} else {
				myprnt("Status", colorize.Yellow("Not verified"))
			}
			myprnt("Hostname", resp.Hostname)
		}

		return
	}

	fmt.Fprintf(io.Out, "%s\n", colorize.Bold("Custom Certificate"))
	printCertSection(colorize, myprnt, resp.Hostname, customCert, "")
	fmt.Fprintln(io.Out)

	fmt.Fprintf(io.Out, "%s\n", colorize.Bold("Fly-Managed Certificate"))
	if flyCert != nil {
		flyStatus := ""
		if customCert.Status == "active" {
			flyStatus = "Fallback"
		}
		printCertSection(colorize, myprnt, resp.Hostname, flyCert, flyStatus)
	} else {
		myprnt("Status", colorize.Gray("disabled"))
	}
}

func friendlyStatus(source, rawStatus string) string {
	switch rawStatus {
	case "active":
		if source == "custom" {
			return "Verified"
		}

		return "Issued"
	case "pending_ownership":
		return "Not verified"
	default:
		if source == "custom" {
			return "Not verified"
		}

		return "Issuing..."
	}
}

func printCertSection(colorize *iostreams.ColorScheme, myprnt func(string, string), hostname string, cert *fly.CertificateDetail, statusOverride string) {
	status := friendlyStatus(cert.Source, cert.Status)
	if statusOverride != "" {
		status = statusOverride
	}

	var coloredStatus string
	switch status {
	case "Verified", "Issued":
		coloredStatus = colorize.Green(status)
	case "Issuing...":
		coloredStatus = colorize.Yellow(status)
	case "Not verified":
		coloredStatus = colorize.Yellow(status)
	default:
		coloredStatus = colorize.Gray(status)
	}
	myprnt("Status", coloredStatus)
	myprnt("Hostname", hostname)

	for _, issued := range cert.Issued {
		if issued.CertificateAuthority != "" {
			myprnt("Certificate Authority", readableCertAuthority(issued.CertificateAuthority))

			break
		}
	}

	if cert.Issuer != "" {
		myprnt("Issuer", cert.Issuer)
	}

	if len(cert.Issued) > 0 {
		var certTypes []string
		for _, issued := range cert.Issued {
			if issued.KeyType != "" {
				certTypes = append(certTypes, issued.KeyType)
			} else {
				certTypes = append(certTypes, issued.Type)
			}
		}
		myprnt("Issued", strings.Join(certTypes, ","))
	}

	if cert.CreatedAt != nil && !cert.CreatedAt.IsZero() {
		myprnt("Added to App", humanize.Time(*cert.CreatedAt))
	}

	if cert.ExpiresAt != nil && !cert.ExpiresAt.IsZero() {
		myprnt("Expires", humanize.Time(*cert.ExpiresAt))
	} else if len(cert.Issued) > 0 && !cert.Issued[0].ExpiresAt.IsZero() {
		myprnt("Expires", humanize.Time(cert.Issued[0].ExpiresAt))
	}
}

func readableCertAuthority(ca string) string {
	if ca == "lets_encrypt" {
		return "Let's Encrypt"
	}

	return ca
}

func printCertificates(ctx context.Context, certs []fly.CertificateSummary) error {
	io := iostreams.FromContext(ctx)

	if config.FromContext(ctx).JSONOutput {
		render.JSON(io.Out, certs)

		return nil
	}

	colorize := io.ColorScheme()
	fmt.Fprintf(io.Out, "%s\n", colorize.Bold(fmt.Sprintf("%-30s %-10s %s", "HOSTNAME", "SOURCE", "STATUS")))

	for _, v := range certs {
		source := "-"
		if v.HasCustomCertificate {
			source = "Custom"
		} else if v.HasFlyCertificate || v.AcmeRequested {
			source = "Fly"
		}

		var status string
		if v.HasCustomCertificate {
			if v.Configured {
				status = "Verified"
			} else {
				status = "Not verified"
			}
		} else if v.Configured && v.HasFlyCertificate {
			status = "Issued"
		} else if v.Configured || v.AcmeDNSConfigured || v.AcmeALPNConfigured || v.AcmeHTTPConfigured {
			// Validation passed (or a validation method is in place) but no
			// certificate has been issued yet.
			status = "Issuing..."
		} else {
			status = "Not verified"
		}

		line := fmt.Sprintf("%-30s %-10s %s", v.Hostname, source, status)
		switch status {
		case "Verified", "Issued":
			line = colorize.Green(line)
		case "Not verified":
			line = colorize.Yellow(line)
		default:
			line = colorize.Yellow(line)
		}
		fmt.Fprintf(io.Out, "%s\n", line)
	}

	return nil
}

func needsAlternateHostname(hostname string) bool {
	return strings.Split(hostname, ".")[0] == "www" || len(strings.Split(hostname, ".")) == 2
}

func getAlternateHostname(hostname string) string {
	if strings.Split(hostname, ".")[0] == "www" {
		return strings.Replace(hostname, "www.", "", 1)
	} else {
		return "www." + hostname
	}
}
