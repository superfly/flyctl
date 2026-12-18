package pages

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/superfly/flyctl/gql"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/secrets"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/flypages"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/render"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/macaroon"
	"github.com/superfly/macaroon/flyio"
	"github.com/superfly/macaroon/resset"
)

func newBackend() *cobra.Command {
	const (
		short = "Route a path on a site to your own backend"
		long  = `Route requests under a path on a static site (default /api) to a
backend: a Fly app, a Sprite, or any URL, so the site and its API share an
origin. A site can have several backends at different paths; the longest
matching path wins.`
	)

	cmd := command.New("backend", short, long, nil)
	cmd.AddCommand(newBackendConnect(), newBackendDisconnect(), newBackendList(), newBackendVerify(), newBackendRotateSecret())

	return cmd
}

func prefixFlag(def, desc string) flag.String {
	return flag.String{Name: "prefix", Description: desc, Default: def}
}

func newBackendConnect() *cobra.Command {
	const (
		short = "Route a path on a site to a backend"
		long  = `Route requests under --prefix (default /api) on a static site to a
backend, and print the shared secret the site sends it.

  --upstream <url>         any URL
  --app <name>             a Fly app's public URL, https://<name>.fly.dev
  --app <name> --signed    a Fly app that accepts only requests Fly signs as
                           coming from Fly Pages; FLYPAGES_SECRET is set on it
  --app <name> --network   a Fly app reached over your organization's private
                           network at <name>.flycast, with no public IP
  --sprite <host>          a Sprite's public URL
  --sprite <name> --private  a private Sprite, with --sprite-token

Ownership checks and private networking use tokens minted from your Fly
login, unless you pass them with --verify-token or --network-token.`
	)

	cmd := command.New("connect", short, long, run(runBackendConnect), requireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly pages backend connect --name my-site --app my-api
  fly pages backend connect --name my-site --app my-api --signed
  fly pages backend connect --name my-site --app my-api --network --port 8080
  fly pages backend connect --name my-site --upstream https://api.example.com --prefix /search`
	commonFlags(cmd, true)
	flag.Add(cmd,
		prefixFlag("/api", "The path to route to the backend"),
		flag.String{Name: "upstream", Description: "The backend's URL (http or https)"},
		flag.String{Name: "app", Shorthand: "a", Description: "A Fly app to route to"},
		flag.String{Name: "sprite", Description: "A Sprite's public host or URL, or its name with --private"},
		flag.Bool{Name: "signed", Description: "With --app: accept only requests Fly signs as coming from Fly Pages"},
		flag.Bool{Name: "network", Description: "With --app: reach <app>.flycast over your organization's private network"},
		flag.Int{Name: "port", Description: "With --network: the app's Flycast port (default 80)"},
		flag.Bool{Name: "private", Description: "With --sprite: reach a private Sprite with a token scoped to it"},
		flag.String{Name: "sprite-token", Description: "A private Sprite's token, sent as Authorization: Bearer (env SPRITE_TOKEN)"},
		flag.String{Name: "upstream-header", Description: "A header to send the backend, 'Name: Value'"},
		flag.Bool{Name: "no-set-secret", Description: "With --signed: print the shared secret instead of setting FLYPAGES_SECRET on the app"},
		flag.String{Name: "verify-token", Description: "A read-only Fly token for the organization, to check the app or Sprite is yours (default: minted)"},
		flag.String{Name: "network-token", Description: "With --network: a Fly organization token to manage WireGuard peers with (default: minted)"},
		flag.YesNoop(),
	)

	return cmd
}

func runBackendConnect(ctx context.Context) error {
	var (
		io       = iostreams.FromContext(ctx)
		jsonOut  = config.FromContext(ctx).JSONOutput
		prefix   = flag.GetString(ctx, "prefix")
		upstream = flag.GetString(ctx, "upstream")
		app      = flag.GetString(ctx, "app")
		sprite   = flag.GetString(ctx, "sprite")
		signed   = flag.GetBool(ctx, "signed")
		network  = flag.GetBool(ctx, "network")
		private  = flag.GetBool(ctx, "private")
		header   = flag.GetString(ctx, "upstream-header")
	)
	spriteToken := flag.GetString(ctx, "sprite-token")
	if spriteToken == "" && private {
		spriteToken = os.Getenv("SPRITE_TOKEN")
	}

	req := map[string]any{"prefix": prefix}
	mode := ""
	switch {
	case network && (app == "" || sprite != "" || private || signed):
		return errors.New("--network goes with --app <name>")
	case signed && (app == "" || sprite != "" || private):
		return errors.New("--signed goes with --app <name>")
	case private && (sprite == "" || app != ""):
		return errors.New("--private goes with --sprite <name>")
	case (signed || private || network) && (upstream != "" || header != ""):
		return errors.New("--signed, --private and --network don't take --upstream or --upstream-header")
	case network:
		mode = "network"
		req["mode"], req["app"] = "network", app
		if port := flag.GetInt(ctx, "port"); port > 0 {
			req["port"] = port
		}
	case signed:
		mode = "signed"
		req["mode"], req["app"] = "signed", app
	case private:
		if spriteToken == "" {
			// Minting a Sprite token isn't ported from flypages yet.
			return fmt.Errorf("--private needs --sprite-token (or SPRITE_TOKEN). Create one with:\n  fly tokens create sprites --sprite %s=read,proxy --privilege service.proxy --expiry 8760h", sprite)
		}
		mode = "sprite"
		req["mode"], req["sprite"], req["sprite_token"] = "sprite", sprite, spriteToken
	default:
		up, err := resolveUpstream(upstream, app, sprite)
		if err != nil {
			return err
		}
		req["upstream"] = up
		name, value, err := resolveUpstreamAuth(spriteToken, header)
		if err != nil {
			return err
		}
		if name != "" {
			req["auth_header"], req["auth_value"] = name, value
		}
	}

	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	site, err := findSite(ctx, client)
	if err != nil {
		return err
	}

	switch mode {
	case "signed", "sprite":
		tok := flag.GetString(ctx, "verify-token")
		if tok == "" {
			fmt.Fprintln(io.ErrOut, "Minting a read-only Fly token for the organization (Fly Pages checks ownership with it)")
			if tok, err = mintOrgToken(ctx, "flypages backend "+site.Name, true); err != nil {
				return fmt.Errorf("%w\nPass a token with --verify-token (fly tokens create readonly)", err)
			}
		}
		req["verify_token"] = tok
	case "network":
		tok := flag.GetString(ctx, "network-token")
		if tok == "" {
			fmt.Fprintln(io.ErrOut, "Minting a Fly organization token (Fly Pages manages its WireGuard peers with it)")
			if tok, err = mintOrgToken(ctx, "flypages network "+site.Name, false); err != nil {
				return fmt.Errorf("%w\nPass a token with --network-token (fly tokens create org)", err)
			}
		}
		req["token"] = tok
	}

	b, err := client.ConnectBackend(ctx, site.ID, req)
	if err != nil {
		return err
	}
	secret := b.Secret
	if mode != "" {
		if b, err = waitVerified(ctx, client, site.ID, b); err != nil {
			return err
		}
		b.Secret = secret
	}

	secretSet := false
	if mode == "signed" && secret != "" && !flag.GetBool(ctx, "no-set-secret") {
		fmt.Fprintf(io.ErrOut, "Setting FLYPAGES_SECRET on %s (its Machines restart to pick it up)\n", app)
		if err := setAppSecret(ctx, app, secret); err != nil {
			fmt.Fprintf(io.ErrOut, "! couldn't set FLYPAGES_SECRET on %s: %v\n", app, err)
		} else {
			secretSet = true
		}
	}

	if jsonOut {
		return render.JSON(io.Out, map[string]any{"backend": b, "site": map[string]string{"default_url": site.DefaultURL}, "secret_set": secretSet})
	}

	cs := io.ColorScheme()
	fmt.Fprintf(io.Out, "%s %s%s -> %s (%s", cs.SuccessIcon(), strings.TrimRight(site.DefaultURL, "/"), b.Prefix, backendTarget(*b), b.ModeName())
	if b.Status != "" {
		fmt.Fprintf(io.Out, ", %s", b.Status)
	}
	fmt.Fprintln(io.Out, ")")
	for _, w := range b.Warnings {
		fmt.Fprintf(io.Out, "  ! %s\n", w)
	}
	switch {
	case mode == "network":
		fmt.Fprintln(io.Out, "The app needs no public IP: Fly Pages reaches it over a WireGuard peer in your")
		fmt.Fprintln(io.Out, "organization, created on the first request from each region.")
	case secretSet:
		fmt.Fprintf(io.Out, "FLYPAGES_SECRET is set on %s. Your app should accept requests whose\nX-Fly-Pages-Secret header equals it.\n", app)
	case secret != "":
		fmt.Fprintf(io.Out, "\nShared secret (shown once). Require it in your backend and reject requests without it:\n  X-Fly-Pages-Secret: %s\n", secret)
	}
	if mode == "signed" && !secretSet && b.Expect != nil {
		fmt.Fprintf(io.Out, "\nYour app must accept only requests where Fly-Src-Signature verifies Fly-Src,\nand Fly-Src says app=%s;org=%s with a ts under a minute old.\n", b.Expect.FlySrcApp, b.Expect.FlySrcOrg)
	}

	return nil
}

// resolveUpstream turns --upstream, --app or --sprite into a URL.
func resolveUpstream(upstream, app, sprite string) (string, error) {
	switch {
	case upstream != "":
		return upstream, nil
	case app != "":
		return "https://" + app + ".fly.dev", nil
	case sprite != "":
		if strings.Contains(sprite, "://") {
			return sprite, nil
		}

		return "https://" + sprite, nil
	default:
		return "", errors.New("name a backend: --upstream <url>, --app <name> or --sprite <host>")
	}
}

// resolveUpstreamAuth turns --sprite-token or --upstream-header into a header
// the site sends the backend.
func resolveUpstreamAuth(spriteToken, header string) (string, string, error) {
	switch {
	case spriteToken != "" && header != "":
		return "", "", errors.New("use either --sprite-token or --upstream-header, not both")
	case spriteToken != "":
		return "Authorization", "Bearer " + spriteToken, nil
	case header != "":
		name, value, ok := strings.Cut(header, ":")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if !ok || name == "" || value == "" {
			return "", "", errors.New("--upstream-header must be 'Name: Value'")
		}

		return name, value, nil
	default:
		return "", "", nil
	}
}

// verifyWait bounds how long connect waits for a backend to be verified.
var verifyWait = 10 * time.Second

// waitVerified polls until the backend is verified or failed. The API
// verifies during connect today, so this usually returns at once.
func waitVerified(ctx context.Context, client *flypages.Client, siteID string, b *flypages.Backend) (*flypages.Backend, error) {
	deadline := time.Now().Add(verifyWait)
	for b.Status != "verified" && b.Status != "failed" && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
		detail, err := client.GetSite(ctx, siteID)
		if err != nil {
			continue
		}
		for _, cur := range detail.Site.Backends {
			if cur.Prefix == b.Prefix {
				c := cur
				b = &c
			}
		}
	}
	if b.Status == "failed" {
		return nil, fmt.Errorf("backend %s failed verification: %s", b.Prefix, b.StatusReason)
	}

	return b, nil
}

// mintOrgToken creates a token for the organization pagesClient resolved,
// read-only when readOnly is set, as fly tokens create org|readonly do.
func mintOrgToken(ctx context.Context, name string, readOnly bool) (string, error) {
	org := orgFromContext(ctx)
	if org == nil {
		return "", errors.New("no Fly organization to mint a token for")
	}
	resp, err := gql.CreateLimitedAccessToken(ctx, flyutil.ClientFromContext(ctx).GenqClient(),
		name, org.ID, "deploy_organization", &gql.LimitedAccessTokenOptions{}, "8760h")
	if err != nil {
		return "", fmt.Errorf("creating a token: %w", err)
	}
	token := resp.CreateLimitedAccessToken.LimitedAccessToken.TokenHeader
	if !readOnly {
		return token, nil
	}

	perm, diss, err := macaroon.ParsePermissionAndDischargeTokens(token, flyio.LocationPermission)
	if err != nil {
		return "", err
	}
	mac, err := macaroon.Decode(perm)
	if err != nil {
		return "", err
	}
	cavs := macaroon.GetCaveats[*flyio.Organization](&mac.UnsafeCaveats)
	if len(cavs) != 1 {
		return "", errors.New("the new token doesn't name exactly one organization")
	}
	if err := mac.Add(&flyio.Organization{ID: cavs[0].ID, Mask: resset.ActionRead}); err != nil {
		return "", err
	}
	if perm, err = mac.Encode(); err != nil {
		return "", err
	}

	return macaroon.ToAuthorizationHeader(append([][]byte{perm}, diss...)...), nil
}

// setAppSecret sets FLYPAGES_SECRET on app and deploys it, as fly secrets set does.
func setAppSecret(ctx context.Context, app, secret string) error {
	flapsClient := flapsutil.ClientFromContext(ctx)
	if flapsClient == nil {
		return errors.New("no Machines API client")
	}
	a, err := flapsClient.GetApp(ctx, app)
	if err != nil {
		return err
	}

	return secrets.SetSecretsAndDeploy(ctx, flapsClient, a, map[string]string{"FLYPAGES_SECRET": secret}, secrets.DeploymentArgs{IgnoreYes: true})
}

func backendTarget(b flypages.Backend) string {
	switch b.Mode {
	case "signed":
		return fmt.Sprintf("app %s (%s)", b.App, b.Upstream)
	case "sprite":
		return fmt.Sprintf("Sprite %s (%s)", b.Sprite, b.Upstream)
	case "network":
		return fmt.Sprintf("app %s (%s.flycast:%d, private network)", b.App, b.App, b.Port)
	default:
		return b.Upstream
	}
}

// backendStatus is the state shown by backend list and verify.
func backendStatus(b flypages.Backend) string {
	switch {
	case b.Mode == "" || b.Mode == "public":
		if b.Private {
			return "public URL, auth-gated"
		}

		return "public"
	case b.Status == "failed":
		return "FAILED: " + b.StatusReason + " (not routed)"
	case b.LastError != "":
		return b.Status + " (last check: " + b.LastError + ")"
	default:
		return b.Status
	}
}

// peerText lists the regions where a network backend has a WireGuard peer.
func peerText(b flypages.Backend) string {
	if b.Mode != "network" {
		return ""
	}
	if len(b.Peers) == 0 {
		return "none yet"
	}
	parts := make([]string, 0, len(b.Peers))
	for _, p := range b.Peers {
		if p.Status == "active" {
			parts = append(parts, p.Region)
		} else {
			parts = append(parts, p.Region+" ("+p.Status+")")
		}
	}

	return strings.Join(parts, ", ")
}

func backendRows(bs []flypages.Backend) [][]string {
	rows := make([][]string, 0, len(bs))
	for _, b := range bs {
		rows = append(rows, []string{b.Prefix, backendTarget(b), b.ModeName(), backendStatus(b), peerText(b)})
	}

	return rows
}

func newBackendList() *cobra.Command {
	const (
		short = "List a site's backends"
		long  = `List a static site's backends: the path each one is routed from,
where it goes, its mode and whether it is verified. Secrets aren't shown.`
	)

	cmd := command.New("list", short, long, run(runBackendList), requireSession)
	cmd.Aliases = []string{"ls"}
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly pages backend list --name my-site
  fly pages backend list --name my-site --json`
	commonFlags(cmd, true)

	return cmd
}

func runBackendList(ctx context.Context) error {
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
	bs := detail.Site.Backends
	if config.FromContext(ctx).JSONOutput {
		if bs == nil {
			bs = []flypages.Backend{}
		}

		return render.JSON(io.Out, bs)
	}
	if len(bs) == 0 {
		fmt.Fprintf(io.Out, "%s has no backends. Connect one with: fly pages backend connect --name %s --app <name>\n", site.Name, site.Name)
		return nil
	}

	return render.Table(io.Out, "", backendRows(bs), "Prefix", "Target", "Mode", "Status", "Peers")
}

func newBackendDisconnect() *cobra.Command {
	const (
		short = "Stop routing a path on a site to its backend"
		long  = `Remove a static site's backend at --prefix, or every backend when
--prefix isn't given. Requests to the path are then served from the
site's files.`
	)

	cmd := command.New("disconnect", short, long, run(runBackendDisconnect), requireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly pages backend disconnect --name my-site --prefix /api
  fly pages backend disconnect --name my-site --yes`
	commonFlags(cmd, true)
	flag.Add(cmd, prefixFlag("", "Remove only the backend at this path (default: all)"), flag.YesNoop())

	return cmd
}

func runBackendDisconnect(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	prefix := flag.GetString(ctx, "prefix")
	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	site, err := findSite(ctx, client)
	if err != nil {
		return err
	}
	if err := client.DisconnectBackend(ctx, site.ID, prefix); err != nil {
		return err
	}
	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, map[string]any{"removed": true, "prefix": prefix})
	}
	if prefix != "" {
		fmt.Fprintf(io.Out, "%s backend %s removed\n", io.ColorScheme().SuccessIcon(), prefix)
	} else {
		fmt.Fprintf(io.Out, "%s all backends removed\n", io.ColorScheme().SuccessIcon())
	}

	return nil
}

func newBackendVerify() *cobra.Command {
	const (
		short = "Recheck a site's backends"
		long  = `Recheck a static site's private backends now: that each app or Sprite
still belongs to the organization and answers. Pass --prefix for one.`
	)

	cmd := command.New("verify", short, long, run(runBackendVerify), requireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly pages backend verify --name my-site
  fly pages backend verify --name my-site --prefix /api --json`
	commonFlags(cmd, true)
	flag.Add(cmd, prefixFlag("", "Verify only the backend at this path (default: all)"))

	return cmd
}

func runBackendVerify(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	site, err := findSite(ctx, client)
	if err != nil {
		return err
	}
	bs, err := client.VerifyBackends(ctx, site.ID, flag.GetString(ctx, "prefix"))
	if err != nil {
		return err
	}
	if config.FromContext(ctx).JSONOutput {
		if bs == nil {
			bs = []flypages.Backend{}
		}

		return render.JSON(io.Out, bs)
	}

	return render.Table(io.Out, "", backendRows(bs), "Prefix", "Target", "Mode", "Status", "Peers")
}

func newBackendRotateSecret() *cobra.Command {
	const (
		short = "Replace a backend's shared secret"
		long  = `Replace the shared secret a static site sends one of its backends.
The site switches to the new secret within a minute. For a signed Fly app
the new FLYPAGES_SECRET is set on the app too, unless --no-set-secret.`
	)

	cmd := command.New("rotate-secret", short, long, run(runBackendRotateSecret), requireSession)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly pages backend rotate-secret --name my-site
  fly pages backend rotate-secret --name my-site --prefix /search --json`
	commonFlags(cmd, true)
	flag.Add(cmd,
		prefixFlag("/api", "The backend's path"),
		flag.Bool{Name: "no-set-secret", Description: "Print the new secret instead of setting FLYPAGES_SECRET on a signed app"},
		flag.YesNoop(),
	)

	return cmd
}

func runBackendRotateSecret(ctx context.Context) error {
	io := iostreams.FromContext(ctx)
	prefix := flag.GetString(ctx, "prefix")
	ctx, client, err := pagesClient(ctx)
	if err != nil {
		return err
	}
	site, err := findSite(ctx, client)
	if err != nil {
		return err
	}
	b, err := client.RotateBackendSecret(ctx, site.ID, prefix)
	if flypages.IsCode(err, "backend_not_found") {
		return fmt.Errorf("%s has no backend at %s (see fly pages backend list --name %s)", site.Name, prefix, site.Name)
	}
	if err != nil {
		return err
	}

	if config.FromContext(ctx).JSONOutput {
		return render.JSON(io.Out, map[string]any{"prefix": b.Prefix, "mode": b.ModeName(), "secret": b.Secret})
	}

	fmt.Fprintf(io.Out, "%s new shared secret for %s%s (the site switches to it within a minute)\n", io.ColorScheme().SuccessIcon(), site.Name, b.Prefix)
	if b.Mode == "signed" && b.App != "" && !flag.GetBool(ctx, "no-set-secret") {
		fmt.Fprintf(io.ErrOut, "Setting FLYPAGES_SECRET on %s (its Machines restart to pick it up)\n", b.App)
		if err := setAppSecret(ctx, b.App, b.Secret); err == nil {
			fmt.Fprintf(io.Out, "%s FLYPAGES_SECRET set on %s\n", io.ColorScheme().SuccessIcon(), b.App)
			return nil
		} else {
			fmt.Fprintf(io.ErrOut, "! couldn't set it: %v\n", err)
		}
	}
	fmt.Fprintf(io.Out, "\nShared secret (shown once). Your backend must accept it from now on:\n  X-Fly-Pages-Secret: %s\n", b.Secret)

	return nil
}
