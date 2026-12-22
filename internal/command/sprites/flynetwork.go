package sprites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	sprites "github.com/superfly/sprites-go"

	"github.com/superfly/flyctl/gql"
	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/orgs"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/iostreams"
)

// The organization's Fly network connection is the one connection with this
// provider and type. Its routes take no Sprites-Api-Version header: flyctl
// sends one only under withSprites2API, and until superfly/sprites-api#2850
// reaches production the two /fly routes answer 404 to a request with one.
const (
	flyNetworkProvider = "fly"
	flyNetworkType     = "network"
)

// flyTokenExpiry is how long a Fly.io token flyctl creates for the
// connection lasts. Sprites uses the token only to create, replace or delete
// the connection, so sprites keep their access after it expires.
const flyTokenExpiry = 24 * time.Hour

func newFlyNetwork() *cobra.Command {
	const (
		short = "Connect Sprites to your Fly.io private network"

		long = `Manage the organization's Fly network connection, which lets Sprites 2
sprites reach its Fly.io private network: apps by their .internal and .flycast
names, and Managed Postgres. Sprites holds the WireGuard key and the Fly.io
token, so neither reaches a sprite. Connections go one way: nothing on the
private network can open one to a sprite.

An organization has at most one connection. Its access policy decides which
sprites can use it: every sprite (--allow-all), or those with all of the
--sprite-label labels, those whose names start with --name-prefix, or both.
No sprite can use it until the policy lets it. Its destinations decide what
those sprites can reach, and default to everything on the private network.

Creating or replacing the connection needs a Fly.io token for the
organization. flyctl creates one from your login that expires in 24 hours,
unless you pass your own with --fly-token.
`
	)

	cmd := command.New("fly-network", short, long, nil)

	cmd.AddCommand(
		newFlyNetworkShow(),
		newFlyNetworkConnect(),
		newFlyNetworkUpdate(),
		newFlyNetworkRotateToken(),
		newFlyNetworkDisconnect(),
	)

	return cmd
}

func newFlyNetworkShow() *cobra.Command {
	const (
		short = "Show the Fly network connection"

		long = `Show the organization's Fly network connection: which sprites can use it,
what they can reach, and how many sprites its access policy lets in.
`
	)

	cmd := newOrgCommand("show [flags]", short, long, runFlyNetworkShow)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly sprites fly-network show
  fly sprites fly-network show --json`

	flag.Add(cmd, flag.JSONOutput())

	return cmd
}

func newFlyNetworkConnect() *cobra.Command {
	const (
		short = "Connect sprites to the organization's Fly.io private network"

		long = `Connect the organization's sprites to its Fly.io private network, or
replace the connection it has: its token, access policy and destinations all
change, and sprites using it lose their open connections. It asks before
replacing a connection unless --yes is set.

One of --allow-all, --sprite-label or --name-prefix is required. --destination
limits what the sprites can reach: an exact name such as mydb.flycast, "*."
followed by internal, flycast, flympg.net or a name, or "*" for everything,
including fdaa: addresses. Without a port, every port on the host is allowed.

A new connection can take about 15 seconds to work. This needs a Sprites 2
organization.
`
	)

	cmd := newOrgCommand("connect [flags]", short, long, runFlyNetworkConnect)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly sprites fly-network connect --sprite-label fly
  fly sprites fly-network connect --name-prefix worker- --destination mydb.flycast:5432 --destination '*.internal:8080'
  fly sprites fly-network connect --allow-all --fly-token "$(fly tokens create org --org my-org --expiry 24h)"`

	flag.Add(cmd, flag.Yes(), flag.JSONOutput())
	flag.Add(cmd, flyAccessPolicyFlags()...)
	flag.Add(cmd,
		flag.StringArray{
			Name:        "destination",
			Description: "Host the sprites may reach, as HOST or HOST:PORT[,PORT...], such as mydb.flycast:5432 (can be repeated). Default: everything",
		},
		flyTokenFlag(),
	)

	return cmd
}

func newFlyNetworkUpdate() *cobra.Command {
	const (
		short = "Change which sprites can use the Fly network connection"

		long = `Replace the Fly network connection's access policy, keeping its token and
destinations. One of --allow-all, --sprite-label or --name-prefix is required.

Changing the policy ends every open connection through the Fly network
connection at once, including those of sprites that keep access; they can
reconnect straight away. A sprite the new policy lets in can connect within a
few seconds, or about 30 seconds if it looked up a private name while it was
blocked. Later, a sprite whose labels or name stop matching loses its
connections within about a minute.
`
	)

	cmd := newOrgCommand("update [flags]", short, long, runFlyNetworkUpdate)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly sprites fly-network update --sprite-label fly --sprite-label prod
  fly sprites fly-network update --name-prefix worker-`

	flag.Add(cmd, flag.YesNoop(), flag.JSONOutput())
	flag.Add(cmd, flyAccessPolicyFlags()...)

	return cmd
}

func newFlyNetworkRotateToken() *cobra.Command {
	const (
		short = "Replace the Fly network connection's Fly.io token"

		long = `Replace the Fly.io token the Fly network connection holds, and its
destinations when --destination is given, keeping its WireGuard peer and
access policy. Without --destination the current destinations stay; use
--destination '*' to allow everything again. Every open connection through
it ends at once; sprites can reconnect straight away.

Sprites needs a token that hasn't expired to remove the connection's
WireGuard peer when it is disconnected. This needs a Sprites 2 organization.
`
	)

	cmd := newOrgCommand("rotate-token [flags]", short, long, runFlyNetworkRotateToken)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly sprites fly-network rotate-token
  fly sprites fly-network rotate-token --destination mydb.flycast:5432`

	flag.Add(cmd, flag.YesNoop(), flag.JSONOutput())
	flag.Add(cmd,
		flag.StringArray{
			Name:        "destination",
			Description: "Host the sprites may reach, as HOST or HOST:PORT[,PORT...], replacing the current destinations (can be repeated)",
		},
		flyTokenFlag(),
	)

	return cmd
}

func newFlyNetworkDisconnect() *cobra.Command {
	const (
		short = "Disconnect sprites from the Fly.io private network"

		long = `Delete the Fly network connection. Sprites lose access at once, and
Sprites removes the connection's WireGuard peer from the organization. If the
token the connection holds has expired, the peer stays; run 'fly sprites
fly-network rotate-token' first to avoid that, or remove it afterwards with
'fly wireguard remove'. It asks for confirmation unless --yes is set.
`
	)

	cmd := newOrgCommand("disconnect [flags]", short, long, runFlyNetworkDisconnect)
	cmd.Args = cobra.NoArgs
	cmd.Example = `  fly sprites fly-network disconnect
  fly sprites fly-network disconnect --yes`

	flag.Add(cmd, flag.Yes(), flag.JSONOutput())

	return cmd
}

// flyAccessPolicyFlags are the flags that set the connection's access policy.
func flyAccessPolicyFlags() []flag.Flag {
	return []flag.Flag{
		flag.Bool{
			Name:        "allow-all",
			Description: "Let every sprite in the organization use the connection, including ones created later",
		},
		flag.StringArray{
			Name:        "sprite-label",
			Description: "Let sprites with this label use the connection; a sprite needs every label given (can be repeated)",
		},
		flag.String{
			Name:        "name-prefix",
			Description: "Let sprites whose names start with this use the connection",
		},
	}
}

func flyTokenFlag() flag.String {
	return flag.String{
		Name:        "fly-token",
		Description: "Fly.io token for the organization, such as one from 'fly tokens create org'. Default: one flyctl creates that expires in 24 hours",
	}
}

// flyAccessPolicy returns the access policy the policy flags set, or an
// error when they set none.
func flyAccessPolicy(ctx context.Context) (map[string]any, error) {
	var (
		allowAll = flag.GetBool(ctx, "allow-all")
		labels   = normalizeLabels(flag.GetStringArray(ctx, "sprite-label"))
		prefix   = strings.TrimSpace(flag.GetString(ctx, "name-prefix"))
	)

	switch {
	case flag.IsSpecified(ctx, "name-prefix") && prefix == "":
		return nil, errors.New("invalid --name-prefix: must not be empty")
	case allowAll && (len(labels) > 0 || prefix != ""):
		return nil, errors.New("--allow-all cannot be combined with --sprite-label or --name-prefix")
	case allowAll:
		return map[string]any{"allow_all": true}, nil
	case len(labels) == 0 && prefix == "":
		return nil, errors.New("one of --allow-all, --sprite-label or --name-prefix is required: no sprite can use the connection until its access policy lets it")
	}

	policy := map[string]any{}
	if len(labels) > 0 {
		policy["sprite_labels"] = labels
	}
	if prefix != "" {
		policy["name_prefix"] = prefix
	}

	return policy, nil
}

// parseFlyDestinations reads --destination HOST[:PORT[,PORT...]] values into
// the connection's destinations. It returns nil when there are none.
func parseFlyDestinations(values []string) ([]map[string]any, error) {
	var destinations []map[string]any

	for _, v := range values {
		host, portList, hasPorts := strings.Cut(strings.TrimSpace(v), ":")
		if host == "" {
			return nil, fmt.Errorf("invalid --destination %q: the host is empty", v)
		}

		destination := map[string]any{"host": host}

		if hasPorts {
			var ports []int

			for _, p := range strings.Split(portList, ",") {
				port, err := strconv.Atoi(strings.TrimSpace(p))
				if err != nil || port < 1 || port > 65535 {
					return nil, fmt.Errorf("invalid --destination %q: ports must be numbers from 1 to 65535, separated by commas", v)
				}

				ports = append(ports, port)
			}

			destination["ports"] = ports
		}

		destinations = append(destinations, destination)
	}

	return destinations, nil
}

// mintFlyToken creates a Fly.io organization token, as 'fly tokens create
// org' does, that expires after flyTokenExpiry. Tests replace it. It is the
// token the Sprites docs ask for; 'fly tokens create wireguard' makes a
// narrower one that may be enough, but that hasn't been tried against the
// Sprites API.
var mintFlyToken = func(ctx context.Context, orgSlug string) (string, error) {
	org, err := orgs.OrgFromSlug(ctx, orgSlug)
	if err != nil {
		return "", err
	}

	resp, err := gql.CreateLimitedAccessToken(ctx, flyutil.ClientFromContext(ctx).GenqClient(),
		"Sprites Fly network connection", org.ID, "deploy_organization", &gql.LimitedAccessTokenOptions{},
		flyTokenExpiry.String())
	if err != nil {
		return "", err
	}

	return resp.CreateLimitedAccessToken.LimitedAccessToken.TokenHeader, nil
}

// flyToken returns the Fly.io token --fly-token passes, or one minted for the
// session's organization.
func flyToken(ctx context.Context, s *session) (string, error) {
	if flag.IsSpecified(ctx, "fly-token") {
		token := strings.TrimSpace(flag.GetString(ctx, "fly-token"))
		if token == "" {
			return "", errors.New("invalid --fly-token: must not be empty")
		}

		return token, nil
	}

	// A Sprites token from the environment doesn't say which Fly.io
	// organization it belongs to, and there may be no Fly.io login.
	if s.Org == "" {
		return "", flyerr.WithSuggestion(
			fmt.Errorf("--fly-token is required when %s is set", tokenEnv),
			"Create a token with 'fly tokens create org --org <org> --expiry 24h' and pass it with --fly-token.",
		)
	}

	fmt.Fprintf(progressOut(ctx), "Creating a Fly.io token for organization %s that expires in %s...\n", s.Org, "24 hours")

	token, err := mintFlyToken(ctx, s.Org)
	if err != nil {
		return "", flyerr.WithSuggestion(
			fmt.Errorf("failed to create a Fly.io token for organization %s: %w", s.Org, err),
			"Create one with 'fly tokens create org' and pass it with --fly-token.",
		)
	}

	return token, nil
}

// flyConnection is the part of a connection, as the API describes it, that
// the fly-network commands show.
type flyConnection struct {
	ID             string `json:"id"`
	Provider       string `json:"provider"`
	ConnectionType string `json:"connection_type"`
	AccessPolicy   struct {
		AllowAll     bool     `json:"allow_all"`
		SpriteLabels []string `json:"sprite_labels"`
		NamePrefix   string   `json:"name_prefix"`
	} `json:"access_policy"`
	ProviderInfo struct {
		FlyOrgSlug string `json:"fly_org_slug"`
		Peer       struct {
			Name string `json:"name"`
		} `json:"peer"`
		Destinations []struct {
			Host  string `json:"host"`
			Ports []int  `json:"ports"`
		} `json:"destinations"`
	} `json:"provider_info"`
	SpriteCount *int   `json:"sprite_count"`
	UpdatedAt   string `json:"updated_at"`
}

// flyNetworkConnection returns the organization's Fly network connection as
// the API describes it, and the fields shown from it, or nils when there is
// none.
func (s *session) flyNetworkConnection(ctx context.Context) (json.RawMessage, *flyConnection, error) {
	var list struct {
		Connections []json.RawMessage `json:"connections"`
	}

	if err := s.getJSON(ctx, "/v1/oauth/connections?provider="+url.QueryEscape(flyNetworkProvider), &list); err != nil {
		return nil, nil, fmt.Errorf("failed to list the organization's connections: %w", err)
	}

	for _, raw := range list.Connections {
		var c flyConnection
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, nil, fmt.Errorf("failed to read the organization's connections: %w", err)
		}

		if c.Provider == flyNetworkProvider && c.ConnectionType == flyNetworkType {
			return raw, &c, nil
		}
	}

	return nil, nil, nil
}

// requireFlyNetworkConnection is flyNetworkConnection for a command that
// needs the connection to exist.
func (s *session) requireFlyNetworkConnection(ctx context.Context) (json.RawMessage, *flyConnection, error) {
	raw, c, err := s.flyNetworkConnection(ctx)
	if err == nil && c == nil {
		err = flyerr.WithSuggestion(
			fmt.Errorf("organization %s has no Fly network connection", s.orgDisplay()),
			"Create one with 'fly sprites fly-network connect'.",
		)
	}

	return raw, c, err
}

// flyNetworkError adds advice to the errors the API gives for the Fly
// network connection, which are bare codes.
func flyNetworkError(err error) error {
	advice := map[string]string{
		"fly_network_requires_sprites_2": "The Fly network connection needs an organization whose new sprites are on Sprites 2.",
		"fly_credentials_rejected":       "The Fly.io token can't read the organization: it may be revoked, expired or for another organization.",
		"fly_peer_rejected":              "Fly.io refused to add or change the WireGuard peer with this token. Check that it is an organization token, such as one from 'fly tokens create org'.",
		"invalid_fly_token":              "Pass a Fly.io macaroon token, such as one from 'fly tokens create org'.",
		"invalid_fly_destinations":       "Each --destination is HOST or HOST:PORT[,PORT...], with up to 64 destinations and 32 ports each.",
		"invalid_fly_access_policy":      "Set the access policy with --allow-all, --sprite-label or --name-prefix.",
		"fly_credentials_unavailable":    "Sprites couldn't reach Fly.io to check the token. Try again in a moment.",
		"fly_network_unavailable":        "The Fly network connection isn't available on this Sprites API right now.",
		"forbidden":                      "Managing the Fly network connection needs an organization admin's Sprites token with full access.",
	}

	var apiErr *sprites.APIError
	if errors.As(err, &apiErr) {
		if hint, ok := advice[apiErr.ErrorCode]; ok {
			return flyerr.WithSuggestion(err, hint)
		}
	}

	return err
}

// sendFlyConnection sends a request that replies with the connection and
// returns the reply.
func (s *session) sendFlyConnection(ctx context.Context, method, path string, body any) (json.RawMessage, *flyConnection, error) {
	resp, err := s.apiCall(ctx, method, path, body)
	if err != nil {
		return nil, nil, flyNetworkError(err)
	}
	defer resp.Body.Close() //nolint:errcheck

	var reply struct {
		Connection json.RawMessage `json:"connection"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		return nil, nil, fmt.Errorf("failed to read the reply: %w", err)
	}

	var c flyConnection
	if err := json.Unmarshal(reply.Connection, &c); err != nil {
		return nil, nil, fmt.Errorf("failed to read the reply: %w", err)
	}

	return reply.Connection, &c, nil
}

// flyConnectionJSON is what the fly-network commands print with --json: the
// connection as the API describes it, null when there is none.
type flyConnectionJSON struct {
	Connection json.RawMessage `json:"connection"`
}

// printFlyConnection prints the connection, after msg when it isn't "", or
// the connection as JSON with --json.
func printFlyConnection(ctx context.Context, raw json.RawMessage, c *flyConnection, msg string) error {
	ios := iostreams.FromContext(ctx)

	if jsonOutput(ctx) {
		if raw == nil {
			raw = json.RawMessage("null")
		}

		return writeJSON(ios.Out, flyConnectionJSON{Connection: raw})
	}

	if msg != "" {
		fmt.Fprintf(ios.Out, "%s %s\n", ios.ColorScheme().SuccessIcon(), msg)
	}

	field := func(label, value string) {
		fmt.Fprintf(ios.Out, "%-14s%s\n", label+":", value)
	}

	field("ID", printable(c.ID))
	if c.ProviderInfo.FlyOrgSlug != "" {
		field("Fly org", printable(c.ProviderInfo.FlyOrgSlug))
	}
	field("Access", flyAccessSummary(c))
	field("Destinations", flyDestinationsSummary(c))
	if c.SpriteCount != nil {
		field("Sprites in", strconv.Itoa(*c.SpriteCount))
	}
	if c.UpdatedAt != "" {
		field("Updated", printable(c.UpdatedAt))
	}

	return nil
}

// flyAccessSummary describes which sprites the access policy lets in.
func flyAccessSummary(c *flyConnection) string {
	p := c.AccessPolicy

	var parts []string
	if len(p.SpriteLabels) > 0 {
		parts = append(parts, "labeled "+printable(strings.Join(p.SpriteLabels, ", ")))
	}
	if p.NamePrefix != "" {
		parts = append(parts, "named "+printable(p.NamePrefix)+"*")
	}

	switch {
	case p.AllowAll:
		return "every sprite in the organization"
	case len(parts) == 0:
		return "no sprites"
	default:
		return "sprites " + strings.Join(parts, " and ")
	}
}

// flyDestinationsSummary describes what the connection lets sprites reach.
func flyDestinationsSummary(c *flyConnection) string {
	if len(c.ProviderInfo.Destinations) == 0 {
		return "everything on the private network"
	}

	var out []string

	for _, d := range c.ProviderInfo.Destinations {
		if len(d.Ports) == 0 {
			out = append(out, printable(d.Host))
			continue
		}

		ports := make([]string, len(d.Ports))
		for i, p := range d.Ports {
			ports[i] = strconv.Itoa(p)
		}

		out = append(out, printable(d.Host)+":"+strings.Join(ports, ","))
	}

	return strings.Join(out, ", ")
}

func runFlyNetworkShow(ctx context.Context, s *session) error {
	raw, c, err := s.flyNetworkConnection(ctx)
	if err != nil {
		return err
	}

	if c == nil && !jsonOutput(ctx) {
		fmt.Fprintf(iostreams.FromContext(ctx).Out, "Organization %s has no Fly network connection.\n", s.orgDisplay())

		return nil
	}

	return printFlyConnection(ctx, raw, c, "")
}

func runFlyNetworkConnect(ctx context.Context, s *session) error {
	policy, err := flyAccessPolicy(ctx)
	if err != nil {
		return err
	}

	destinations, err := parseFlyDestinations(flag.GetStringArray(ctx, "destination"))
	if err != nil {
		return err
	}

	if err := s.requireSprites2Org(ctx, "the Fly network connection"); err != nil {
		return err
	}

	_, existing, err := s.flyNetworkConnection(ctx)
	if err != nil {
		return err
	}

	if existing != nil && !flag.GetYes(ctx) {
		msg := fmt.Sprintf("Replace the Fly network connection of organization %s? Its token, access policy and destinations are replaced, and sprites using it lose their open connections.", s.orgDisplay())
		if destinations == nil && len(existing.ProviderInfo.Destinations) > 0 {
			msg += " Without --destination, sprites it lets in can reach everything on the private network; to keep the destinations and replace only the token, use 'fly sprites fly-network rotate-token'."
		}

		switch confirmed, err := confirm(ctx, msg, "replacing the Fly network connection"); {
		case err != nil:
			return err
		case !confirmed:
			printCancelled(ctx)
			return nil
		}
	}

	token, err := flyToken(ctx, s)
	if err != nil {
		return err
	}

	body := map[string]any{"token": token, "access_policy": policy}
	if destinations != nil {
		body["destinations"] = destinations
	}

	raw, c, err := s.sendFlyConnection(ctx, http.MethodPost, "/v1/oauth/connections/fly", body)
	if err != nil {
		return fmt.Errorf("failed to connect the Fly private network: %w", err)
	}

	if err := printFlyConnection(ctx, raw, c, "Connected the Fly private network"); err != nil {
		return err
	}

	if !jsonOutput(ctx) {
		fmt.Fprintln(iostreams.FromContext(ctx).ErrOut, "It can take about 15 seconds before sprites can use the connection.")
	}

	return nil
}

func runFlyNetworkUpdate(ctx context.Context, s *session) error {
	policy, err := flyAccessPolicy(ctx)
	if err != nil {
		return err
	}

	_, c, err := s.requireFlyNetworkConnection(ctx)
	if err != nil {
		return err
	}

	raw, c, err := s.sendFlyConnection(ctx, http.MethodPatch, "/v1/oauth/connections/"+url.PathEscape(c.ID),
		map[string]any{"access_policy": policy})
	if err != nil {
		return fmt.Errorf("failed to update the Fly network connection: %w", err)
	}

	return printFlyConnection(ctx, raw, c, "Updated the Fly network connection's access policy")
}

func runFlyNetworkRotateToken(ctx context.Context, s *session) error {
	destinations, err := parseFlyDestinations(flag.GetStringArray(ctx, "destination"))
	if err != nil {
		return err
	}

	if err := s.requireSprites2Org(ctx, "the Fly network connection"); err != nil {
		return err
	}

	_, c, err := s.requireFlyNetworkConnection(ctx)
	if err != nil {
		return err
	}

	token, err := flyToken(ctx, s)
	if err != nil {
		return err
	}

	// Without destinations the API keeps the current ones.
	body := map[string]any{"token": token}
	if destinations != nil {
		body["destinations"] = destinations
	}

	raw, c, err := s.sendFlyConnection(ctx, http.MethodPut, "/v1/oauth/connections/"+url.PathEscape(c.ID)+"/fly", body)
	if err != nil {
		return fmt.Errorf("failed to replace the Fly network connection's token: %w", err)
	}

	return printFlyConnection(ctx, raw, c, "Replaced the Fly network connection's token")
}

func runFlyNetworkDisconnect(ctx context.Context, s *session) error {
	ios := iostreams.FromContext(ctx)

	_, c, err := s.requireFlyNetworkConnection(ctx)
	if err != nil {
		return err
	}

	if !flag.GetYes(ctx) {
		msg := fmt.Sprintf("Delete the Fly network connection of organization %s? Its sprites lose access to the private network at once.", s.orgDisplay())

		switch confirmed, err := confirm(ctx, msg, "disconnecting the Fly network connection"); {
		case err != nil:
			return err
		case !confirmed:
			printCancelled(ctx)
			return nil
		}
	}

	resp, err := s.apiCall(ctx, http.MethodDelete, "/v1/oauth/connections/"+url.PathEscape(c.ID), nil)
	if err != nil {
		return fmt.Errorf("failed to disconnect the Fly private network: %w", err)
	}
	resp.Body.Close() //nolint:errcheck

	if jsonOutput(ctx) {
		return writeJSON(ios.Out, map[string]any{"id": c.ID, "disconnected": true})
	}

	fmt.Fprintf(ios.Out, "%s Disconnected the Fly private network (connection %s)\n", ios.ColorScheme().SuccessIcon(), printable(c.ID))

	// Sprites removes the peer with the token the connection held, and only
	// logs a failure, such as an expired token, so say where it would be.
	if peer, slug := c.ProviderInfo.Peer.Name, c.ProviderInfo.FlyOrgSlug; peer != "" && slug != "" {
		fmt.Fprintf(ios.ErrOut, "If its token had expired, its WireGuard peer %s stays in organization %s: check with 'fly wireguard list %s' and remove it with 'fly wireguard remove %s %s'.\n",
			printable(peer), printable(slug), printable(slug), printable(slug), printable(peer))
	}

	return nil
}
