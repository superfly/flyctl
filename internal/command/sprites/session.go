package sprites

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/hashicorp/go-cleanhttp"
	"github.com/spf13/cobra"
	"github.com/superfly/fly-go/tokens"
	sprites "github.com/superfly/sprites-go"
	"go.opentelemetry.io/otel/propagation"

	"github.com/superfly/flyctl/internal/command"
	"github.com/superfly/flyctl/internal/command/orgs"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag"
	"github.com/superfly/flyctl/internal/flag/flagnames"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/flyutil"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/internal/spritestate"
	"github.com/superfly/flyctl/internal/state"
	"github.com/superfly/flyctl/internal/tracing"
	"github.com/superfly/flyctl/iostreams"
)

const (
	defaultAPIURL = "https://api.sprites.dev"

	// tokenEnv supplies a Sprites API token directly, bypassing the Fly.io
	// login. The standalone sprite CLI reads the same variable.
	tokenEnv = "SPRITE_TOKEN"

	// orgEnv names the organization, as the sprite CLI reads it. It is a
	// fallback for FLY_ORG, which wins when both are set.
	orgEnv = "SPRITE_ORG"

	spriteFlagName = "sprite"
)

// createToken exchanges a Fly.io macaroon for a Sprites API token. It is a
// variable so tests can replace it.
var createToken = func(ctx context.Context, flyMacaroon, org, apiURL string) (string, error) {
	return spritestate.MintToken(ctx, apiURL, org, flyMacaroon)
}

// revokeToken revokes a Sprites API token. It is a variable so tests can
// replace it.
var revokeToken = func(ctx context.Context, flyMacaroon, org, apiURL, token string) error {
	return spritestate.RevokeToken(ctx, apiURL, org, flyMacaroon, token)
}

// apiURL returns the Sprites API endpoint, honoring the environment variables
// the standalone sprite CLI uses.
func apiURL() string {
	for _, name := range []string{"SPRITES_API_URL", "SPRITE_URL"} {
		if v := strings.TrimRight(os.Getenv(name), "/"); v != "" {
			return v
		}
	}

	return defaultAPIURL
}

// session is everything a sprites command needs to talk to the Sprites API.
type session struct {
	// Org is the organization slug. It is empty when a token from
	// SPRITE_TOKEN is used and no organization was named.
	Org    string
	APIURL string
	Token  string
	Client *sprites.Client

	// cached reports whether Token came from the state file, in which case a
	// rejected token is worth replacing.
	cached bool

	// mintedWith is the Fly.io macaroon Token was minted with for this run
	// only, which is not saved and so is revoked when the run ends. It is
	// empty for any other token.
	mintedWith string
}

// close ends the session, revoking a token minted for this run alone so that
// it does not outlive the run.
func (s *session) close(ctx context.Context) {
	s.Client.Close() //nolint:errcheck

	if s.mintedWith == "" {
		return
	}

	// Revoke even when the run was interrupted.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	if err := revokeToken(ctx, s.mintedWith, s.Org, s.APIURL, s.Token); err != nil {
		fmt.Fprintf(iostreams.FromContext(ctx).ErrOut,
			"Warning: the Sprites API token minted for this run could not be revoked (%v), so it remains valid. Revoke it in the Sprites dashboard, or set %s to avoid minting one per run.\n",
			err, tokenEnv)
	}
}

// orgDisplay names the organization in messages.
func (s *session) orgDisplay() string {
	if s.Org == "" {
		return "of the " + tokenEnv + " token"
	}

	return s.Org
}

// runner is a sprites command body.
type runner func(ctx context.Context, s *session) error

// newCommand builds a sprites subcommand that takes the shared --org and
// --sprite flags and runs with a session.
func newCommand(usage, short, long string, fn runner) *cobra.Command {
	cmd := newBaseCommand(usage, short, long, fn)

	flag.Add(cmd,
		flag.String{
			Name:        spriteFlagName,
			Shorthand:   "s",
			Description: "The target sprite. Defaults to the one set with 'fly sprites use'",
		},
	)

	return cmd
}

// newBaseCommand builds a sprites subcommand that takes --org and runs with a
// session. newCommand and newOrgCommand add how it takes --sprite.
func newBaseCommand(usage, short, long string, fn runner) *cobra.Command {
	cmd := command.New(usage, short, long, withSession(fn), requireSession)

	flag.Add(cmd, flag.Org())

	return cmd
}

// newOrgCommand builds a sprites subcommand that acts on an organization
// rather than one sprite. It takes --org. --sprite is accepted, so scripts
// that pass it to every sprites command keep working, but hidden and ignored.
func newOrgCommand(usage, short, long string, fn runner) *cobra.Command {
	cmd := newBaseCommand(usage, short, long, fn)

	flag.Add(cmd,
		flag.String{
			Name:        spriteFlagName,
			Shorthand:   "s",
			Description: "Ignored: this command covers the whole organization",
			Hidden:      true,
		},
	)

	return cmd
}

// requireSession requires a Fly.io login unless a Sprites token is supplied
// through the environment.
func requireSession(ctx context.Context) (_ context.Context, err error) {
	defer func() {
		err = tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorSpritesAuthentication)
	}()

	given := flag.GetString(ctx, flagnames.AccessToken)

	if os.Getenv(tokenEnv) != "" {
		// The Sprites token makes --access-token irrelevant, but -t having
		// swallowed the next word still leaves the command short of it.
		if given != "" {
			if accessTokenSwallowed(ctx, given) {
				return ctx, badAccessTokenError(ctx, given)
			}

			fmt.Fprintf(iostreams.FromContext(ctx).ErrOut,
				"Warning: --access-token is ignored because %s is set.\n", tokenEnv)
		}

		return ctx, nil
	}

	// Check --access-token before any sprites API call sees it. The Sprites
	// API, or the org lookup before it, would only answer with a 401 that
	// says nothing about the flag. flyctl's own startup may already have
	// used it, for example to check a fly.toml app's host issues.
	if given != "" && len(tokens.Parse(given).GetMacaroonTokens()) == 0 {
		return ctx, badAccessTokenError(ctx, given)
	}

	return command.RequireSession(ctx)
}

// withSession runs fn with a session. A saved token that the API rejects is
// replaced once, since tokens can be revoked from the dashboard.
func withSession(fn runner) command.Runner {
	return func(ctx context.Context) error {
		s, err := newSession(ctx)
		if err != nil {
			return err
		}

		err = fn(ctx, s)
		s.close(ctx)

		if err == nil || !s.cached || !isUnauthorized(err) {
			return explainNotFound(ctx, explainLimit(err), s)
		}

		if err := forgetToken(ctx, s); err != nil {
			return err
		}

		if s, err = newSession(ctx); err != nil {
			return err
		}
		defer s.close(ctx)

		return explainNotFound(ctx, explainLimit(fn(ctx, s)), s)
	}
}

// explainNotFound names the organization that was searched when a command
// found no sprite by the name it was given, and how to find the right one.
func explainNotFound(ctx context.Context, err error, s *session) error {
	var notFound *spriteNotFoundError
	if err == nil || !errors.As(err, &notFound) {
		return err
	}

	notFound.org = s.orgDisplay()

	// The token decides the organization, and --org is ignored.
	list := "Run 'fly sprites list' to see the sprites " + tokenEnv + " can reach"
	use := "'fly sprites use <sprite>'"
	if s.Org != "" {
		// list and use go by FLY_ORG even where a .sprite file's
		// organization won, so name the organization that was searched.
		list = "Run 'fly sprites list --org " + s.Org + "' to see the sprites in this organization"
		use = "'fly sprites use --org " + s.Org + " <sprite>'"
	}

	// The .sprite file names a sprite that is gone. Passing --org would only
	// conflict with the file, so point at replacing it instead.
	if spriteNamedByFile(ctx, notFound.name) {
		return flyerr.WithSuggestion(err, list+", then "+use+" to pick one for this directory.")
	}

	if s.Org == "" {
		return flyerr.WithSuggestion(err, list+", or use a token for another organization.")
	}

	return flyerr.WithSuggestion(err, list+", or pass --org to look in another.")
}

// spriteNamedByFile reports whether the command took the sprite name from the
// directory's .sprite file rather than from its arguments.
func spriteNamedByFile(ctx context.Context, name string) bool {
	if !spriteFromFile(ctx) {
		return false
	}

	sf, _, err := readSpriteFile(state.WorkingDirectory(ctx))

	return err == nil && sf != nil && sf.Sprite == name
}

// explainLimit adds what the API said about a rate or concurrency limit, and
// what to do about it, to an error caused by one.
func explainLimit(err error) error {
	var apiErr *sprites.APIError
	if err == nil || !errors.As(err, &apiErr) || !apiErr.IsRateLimitError() {
		return err
	}

	var advice []string

	switch {
	case apiErr.IsCreationRateLimited():
		if apiErr.Limit > 0 && apiErr.WindowSeconds > 0 {
			advice = append(advice, fmt.Sprintf("The limit is %d sprites per %ds.", apiErr.Limit, apiErr.WindowSeconds))
		}
	case apiErr.IsActiveSpriteLimitExceeded():
		// The SDK already explains how to free a running slot. Keep Retry-After below.
	case apiErr.IsConcurrentLimitExceeded():
		if apiErr.Limit > 0 && apiErr.CurrentCount > 0 {
			advice = append(advice, fmt.Sprintf("%d of %d concurrent sprites are in use.", apiErr.CurrentCount, apiErr.Limit))
		}

		advice = append(advice, "Run 'fly sprites list' to see them and 'fly sprites destroy <name>' to free one up.")
	}

	if retryAfter := apiErr.GetRetryAfterSeconds(); retryAfter > 0 {
		advice = append(advice, fmt.Sprintf("Try again in %ds.", retryAfter))
	}

	if apiErr.UpgradeURL != "" {
		advice = append(advice, "To raise the limit, see "+apiErr.UpgradeURL)
	}

	return flyerr.WithSuggestion(err, strings.Join(advice, " "))
}

// isUnauthorized reports whether err is the API rejecting the token. The SDK
// reports that as an APIError from most calls, but as plain text from the
// filesystem and WebSocket ones.
func isUnauthorized(err error) bool {
	var apiErr *sprites.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusUnauthorized
	}

	msg := err.Error()

	return strings.Contains(msg, "status 401") ||
		strings.Contains(msg, "HTTP 401") ||
		strings.Contains(msg, "401 Unauthorized")
}

func newSession(ctx context.Context) (*session, error) {
	s := &session{APIURL: apiURL()}

	org, err := resolveOrg(ctx)
	if err != nil {
		return nil, err
	}
	s.Org = org

	if s.Token, s.cached, err = resolveToken(ctx, s.APIURL, s.Org); err != nil {
		return nil, tracing.WithWorkflowErrorFallback(err, tracing.WorkflowErrorSpritesTokenSetup)
	}

	// A Fly.io token supplied for this run mints a token that is not saved.
	if os.Getenv(tokenEnv) == "" && hasExternalFlyToken(ctx) {
		s.mintedWith = config.Tokens(ctx).Flaps()
	}

	s.Client = sprites.New(s.Token,
		sprites.WithBaseURL(s.APIURL),
		sprites.WithDisableControl(),
		sprites.WithHTTPClient(sessionHTTPClient(ctx)),
	)

	return s, nil
}

// resolveOrg picks the organization: the --org flag, FLY_ORG or SPRITE_ORG,
// then the .sprite file, then the saved default, then a prompt. As with
// fly.toml, a .sprite file that supplies the sprite also supplies its
// organization ahead of FLY_ORG (and SPRITE_ORG), which is often exported for
// other fly commands; see
// spriteFileOrg. None of that applies with a token from the environment.
func resolveOrg(ctx context.Context) (string, error) {
	// A token from the environment works in its own organization whatever
	// else names one, so no other organization is reported or recorded.
	if os.Getenv(tokenEnv) != "" {
		// Only an --org passed to this command is worth a warning. FLY_ORG
		// is often exported for other fly commands, and is ignored quietly.
		if slug := flag.GetString(ctx, flagnames.Org); slug != "" {
			fmt.Fprintf(iostreams.FromContext(ctx).ErrOut,
				"Warning: --org %s is ignored because %s is set; the token decides the organization.\n", slug, tokenEnv)
		}

		return "", nil
	}

	sf, _, err := readSpriteFile(state.WorkingDirectory(ctx))
	if err != nil {
		return "", err
	}

	if org := spriteFileOrg(ctx, sf); org != "" {
		return org, nil
	}

	if slug := namedOrg(ctx); slug != "" {
		return canonicalOrg(ctx, slug)
	}

	if sf != nil && sf.Organization != "" {
		return sf.Organization, nil
	}

	configDir := state.ConfigDirectory(ctx)

	// The saved default belongs to the saved login. A Fly.io token supplied
	// for this run may be someone else's, so it neither uses nor sets it.
	external := hasExternalFlyToken(ctx)

	if !external {
		st, err := spritestate.Load(configDir)
		if err = warnCorruptState(ctx, err); err != nil {
			return "", err
		}

		if st.DefaultOrg != "" {
			return st.DefaultOrg, nil
		}
	}

	org, err := prompt.Org(ctx)
	if err != nil {
		if prompt.IsNonInteractive(err) {
			// A command that acts on a sprite, run where nothing names one,
			// is missing the sprite as much as the organization. Saying only
			// the organization is missing sends people looking for an org
			// when what they forgot is 'fly sprites use'.
			if hint, missing := missingSpriteHint(ctx); missing {
				return "", flyerr.WithSuggestion(errNoSprite, hint)
			}

			return "", flyerr.WithSuggestion(
				errors.New("no organization specified"),
				"Pass --org, or run 'fly sprites use <sprite> --org <org>' to set one for this directory.",
			)
		}

		return "", err
	}

	slug := org.RawSlug
	if slug == "" {
		slug = org.Slug
	}

	if external {
		return slug, nil
	}

	// Remember the choice so the prompt appears once, not on every command.
	unlock, err := spritestate.LockMint(ctx, configDir)
	if err != nil {
		return "", err
	}
	defer unlock()

	if err := checkSavedLogin(ctx); err != nil {
		return "", err
	}

	// Record who chose it, so a later login as the same user keeps it.
	userID := currentUserID(ctx)

	err = spritestate.Update(ctx, configDir, func(st *spritestate.State) {
		st.DefaultOrg, st.DefaultOrgUser = slug, userID
	})
	if err = warnCorruptState(ctx, err); err != nil {
		return "", fmt.Errorf("failed to save the default organization: %w", err)
	}

	return slug, nil
}

// namedOrg returns the organization named by the --org flag, FLY_ORG or
// SPRITE_ORG, in that order, or "" when none of them is set.
func namedOrg(ctx context.Context) string {
	if slug := flag.GetOrg(ctx); slug != "" {
		return slug
	}

	return os.Getenv(orgEnv)
}

// currentUserID returns the logged-in Fly.io user's ID, or "" if it can't be
// found, which only means the saved default won't outlast the next login.
func currentUserID(ctx context.Context) string {
	client := flyutil.ClientFromContext(ctx)
	if client == nil {
		return ""
	}

	user, err := client.GetCurrentUser(ctx)
	if err != nil || user == nil {
		return ""
	}

	return user.ID
}

// canonicalOrg turns the "personal" alias into the organization's real slug,
// which is what the Sprites API and the .sprite file use.
func canonicalOrg(ctx context.Context, slug string) (string, error) {
	if slug != "personal" {
		return slug, nil
	}

	org, err := orgs.OrgFromSlug(ctx, slug)
	if err != nil {
		return "", err
	}

	if org.RawSlug != "" {
		return org.RawSlug, nil
	}

	return org.Slug, nil
}

// resolveToken returns a Sprites API token for org: from the environment,
// from the state file, or freshly minted from the Fly.io login. Minted tokens
// are saved, because each mint creates a lasting token in the organization.
// The exception is a Fly.io token supplied just for this run.
func resolveToken(ctx context.Context, apiURL, org string) (token string, cached bool, err error) {
	if token := os.Getenv(tokenEnv); token != "" {
		return token, false, nil
	}

	toks := config.Tokens(ctx)
	if toks == nil {
		toks = tokens.Parse("")
	}

	if len(toks.GetMacaroonTokens()) == 0 {
		// A token from the environment overrides the login, so logging in
		// wouldn't help.
		if name := envTokenName(); name != "" {
			advice := "Set " + name + " to a macaroon token from 'fly tokens create', or unset it to use your 'fly auth login' login."
			if isUserToken(os.Getenv(name)) {
				advice = "It's a user token, and sprites commands need a macaroon token. " + advice
			}

			return "", false, flyerr.WithSuggestion(
				fmt.Errorf("the token in %s can't be used by sprites commands", name), advice)
		}

		return "", false, flyerr.WithSuggestion(
			errors.New("sprites commands need a Fly.io login token"),
			"Run 'fly auth login', or set "+tokenEnv+" to a Sprites API token.",
		)
	}

	// Saved tokens were minted from the saved login. A Fly.io token supplied
	// for this run, with --access-token or the environment, may be another
	// user's or a deliberately limited one, so it neither reads nor adds to
	// them: it is exchanged afresh each time.
	saved := !hasExternalFlyToken(ctx)

	configDir := state.ConfigDirectory(ctx)

	key := spritestate.TokenKey(apiURL, org)

	if saved {
		// Login and logout take the same lock. Validate the prepared login
		// after acquiring it, before reading or writing any cached token.
		unlock, err := spritestate.LockMint(ctx, configDir)
		if err != nil {
			return "", false, err
		}
		defer unlock()

		if err := checkSavedLogin(ctx); err != nil {
			return "", false, err
		}

		st, err := spritestate.Load(configDir)
		if err = warnCorruptState(ctx, err); err != nil {
			return "", false, err
		}

		if token := st.Tokens[key]; token != "" {
			return token, true, nil
		}
	}

	token, err = createToken(ctx, toks.Flaps(), org, apiURL)
	if err != nil {
		err = fmt.Errorf("failed to get a Sprites token for organization %s: %w", org, err)

		// The API answers 401 both for an organization the token can't
		// reach, usually a mistyped slug, and for an expired token. Logging
		// in only helps when the saved login is the token in use.
		if isUnauthorized(err) {
			advice := fmt.Sprintf("Check that %s is one of your organizations with 'fly orgs list'.", org)
			if saved {
				advice += " If it is, run 'fly auth login' to refresh your login."
			} else {
				advice += " If it is, check that the token passed with --access-token, " +
					config.APITokenEnvKey + " or " + config.AccessTokenEnvKey + " can reach it and hasn't expired."
			}

			err = flyerr.WithSuggestion(err, advice)
		}

		return "", false, err
	}

	if !saved {
		return token, false, nil
	}

	err = spritestate.Update(ctx, configDir, func(st *spritestate.State) {
		if st.Tokens == nil {
			st.Tokens = map[string]string{}
		}
		st.Tokens[key] = token
	})
	if err = warnCorruptState(ctx, err); err != nil {
		return "", false, fmt.Errorf("failed to save the Sprites token: %w", err)
	}

	return token, false, nil
}

// badAccessTokenError explains an --access-token value with no macaroon in
// it, which sprites commands can't mint a Sprites token from.
//
// The value may be a real token that isn't a macaroon (a fo1_ user token or a
// legacy personal token), so the error says only that sprites can't use it.
// More often it is a mistake: -t is --access-token's shorthand, so 'fly
// sprites exec -t bash' or '-t -- bash', written by someone expecting
// docker's -t, passes "bash" or "--" as the token. exec stops parsing flags
// at its first argument, so the value can be anything.
//
// The value is echoed back only when it can't be a credential, since a real
// token in an error would end up in logs: see couldBeCredential.
func badAccessTokenError(ctx context.Context, given string) error {
	hasTTY := hasTTYFlag(ctx)

	if accessTokenSwallowed(ctx, given) {
		err := fmt.Errorf("-t is short for --access-token, so it took %q as a Fly.io token", given)
		if hasTTY {
			return flyerr.WithSuggestion(err, "For a terminal, use --tty.")
		}

		return flyerr.WithSuggestion(err, "Put a token after -t, or leave -t out.")
	}

	shorthand := usedAccessTokenShorthand()

	name := "--access-token"
	if shorthand {
		name = "--access-token (-t)"
	}

	err := fmt.Errorf("the token passed with %s can't be used by sprites commands", name)
	fallback := "leave out --access-token to " + loginFallback()

	switch {
	case isUserToken(given):
		return flyerr.WithSuggestion(err,
			"It's a user token, and sprites commands need a macaroon token: pass one from 'fly tokens create', or "+fallback+".")
	case shorthand && hasTTY:
		return flyerr.WithSuggestion(err,
			"-t is short for --access-token. For a terminal, use --tty. Otherwise pass a token from 'fly tokens create', or "+fallback+".")
	default:
		return flyerr.WithSuggestion(err, "Pass a token from 'fly tokens create', or "+fallback+".")
	}
}

// accessTokenSwallowed reports whether -t took the next word of the command
// line rather than a token: the shorthand was typed and the value can't be a
// credential. On a command with --tty that is the docker-style mistake.
// Elsewhere only a value that is itself a flag is clearly one.
func accessTokenSwallowed(ctx context.Context, given string) bool {
	if !usedAccessTokenShorthand() || couldBeCredential(given) || isUserToken(given) {
		return false
	}

	return hasTTYFlag(ctx) || strings.HasPrefix(given, "-")
}

func hasTTYFlag(ctx context.Context) bool {
	fs := flag.FromContext(ctx)

	return fs != nil && fs.Lookup("tty") != nil
}

// commandLineArgs returns flyctl's arguments. It is a variable so tests can
// replace it.
var commandLineArgs = func() []string { return os.Args[1:] }

// usedAccessTokenShorthand reports whether --access-token was given as -t
// (including clustered, as in -ti) rather than spelled out. Flag parsing
// keeps no record of which form was used, so this reads the command line, up
// to the "--" that ends flyctl's own flags.
func usedAccessTokenShorthand() bool {
	for _, arg := range commandLineArgs() {
		if arg == "--" {
			return false
		}

		if strings.HasPrefix(arg, "-t") {
			return true
		}
	}

	return false
}

// isUserToken reports whether value holds a Fly.io user token, in any form
// Fly.io tokens are written: bare, after an authorization scheme ("Bearer",
// "FlyV1"), or in a comma-separated list.
func isUserToken(value string) bool {
	for _, tok := range tokens.Parse(value).GetUserTokens() {
		if strings.HasPrefix(tok, "fo1_") {
			return true
		}
	}

	return false
}

// envTokenName returns the environment variable that supplies the Fly.io
// token, in the order flyctl reads them, or "" when neither is set.
func envTokenName() string {
	for _, key := range []string{config.AccessTokenEnvKey, config.APITokenEnvKey} {
		if os.Getenv(key) != "" {
			return key
		}
	}

	return ""
}

// loginFallback says what flyctl uses when no --access-token is given: the
// environment's token if there is one, or else the saved login.
func loginFallback() string {
	if name := envTokenName(); name != "" {
		return "use the token in " + name
	}

	return "use your 'fly auth login' login"
}

// maxEchoedTokenLen is the longest --access-token value that error messages
// repeat. Commands and words that -t swallows by mistake ("bash", "i",
// "/bin/sh") are short. Fly.io tokens, including legacy personal ones, are
// far longer.
const maxEchoedTokenLen = 16

// couldBeCredential reports whether an --access-token value might be a real
// secret, and so must not be repeated in output. A value starting with "-"
// is a flag -t swallowed.
func couldBeCredential(given string) bool {
	return !strings.HasPrefix(given, "-") && len(given) > maxEchoedTokenLen
}

// hasExternalFlyToken reports whether the Fly.io token for this run was
// supplied with --access-token or the environment rather than by `fly auth
// login`.
func hasExternalFlyToken(ctx context.Context) bool {
	for _, key := range []string{config.AccessTokenEnvKey, config.APITokenEnvKey} {
		if os.Getenv(key) != "" {
			return true
		}
	}

	return flag.GetString(ctx, flagnames.AccessToken) != ""
}

// forgetToken drops the saved token for the session's organization.
func forgetToken(ctx context.Context, s *session) error {
	unlock, err := spritestate.LockMint(ctx, state.ConfigDirectory(ctx))
	if err != nil {
		return err
	}
	defer unlock()

	if err := checkSavedLogin(ctx); err != nil {
		return err
	}

	err = spritestate.Update(ctx, state.ConfigDirectory(ctx), func(st *spritestate.State) {
		key := spritestate.TokenKey(s.APIURL, s.Org)
		if st.Tokens[key] == s.Token {
			delete(st.Tokens, key)
		}
	})

	return warnCorruptState(ctx, err)
}

// warnCorruptState turns spritestate.ErrCorrupt, which leaves a usable empty
// state, into a warning. Other errors are returned as they are.
func warnCorruptState(ctx context.Context, err error) error {
	if !errors.Is(err, spritestate.ErrCorrupt) {
		return err
	}

	fmt.Fprintf(iostreams.FromContext(ctx).ErrOut, "Warning: %v\n", err)

	return nil
}

// checkSavedLogin must be called while holding LockMint. An older command
// must not inherit a newer login's cached credentials, or save its own after
// that login has cleared the cache. Discharge refreshes keep the OAuth token.
func checkSavedLogin(ctx context.Context) error {
	saved, err := config.ReadAccessToken(state.ConfigFile(ctx))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("failed to read the saved login: %w", err)
	}

	current := tokens.Parse(saved)
	prepared := config.Tokens(ctx)
	if prepared == nil {
		prepared = tokens.Parse("")
	}

	if len(current.GetUserTokens()) > 0 || len(prepared.GetUserTokens()) > 0 {
		current, prepared = current.UserTokenOnly(), prepared.UserTokenOnly()
	}

	// Equal also compares the file provenance, which differs between the
	// freshly parsed disk value and config.Load's ParseFromFile value.
	if current.All() != prepared.All() {
		return errors.New("the saved Fly.io login changed; run the sprites command again")
	}

	return nil
}

// sessionHTTPClient lets large transfers run until canceled. The SDK uses a
// background context for Stat, ReadDir and ReadFile, so those requests inherit
// the command's context here. Explicit contexts, such as the one exec signals
// an interrupted command with, retain their own lifetime.
func sessionHTTPClient(ctx context.Context) *http.Client {
	return &http.Client{Transport: &sessionTransport{ctx: ctx, base: cleanhttp.DefaultPooledTransport()}}
}

type sessionTransport struct {
	ctx  context.Context
	base http.RoundTripper
}

func (t *sessionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Context().Done() == nil {
		req = req.Clone(t.ctx)
	} else {
		req = req.Clone(req.Context())
	}

	// The SDK's REST calls send Go's default User-Agent; name flyctl instead.
	req.Header.Set("User-Agent", userAgent())
	propagation.TraceContext{}.Inject(req.Context(), propagation.HeaderCarrier(req.Header))

	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}

	// The SDK's filesystem drops status codes from structured error bodies.
	// Preserve this one before it does, so withSession can replace the token.
	if resp.StatusCode == http.StatusUnauthorized {
		_ = resp.Body.Close()

		return nil, &sprites.APIError{StatusCode: resp.StatusCode, Message: "authentication failed"}
	}

	return resp, nil
}

// errNoSprite is returned when nothing names the sprite to act on.
var errNoSprite = errors.New("no sprite specified")

// How a command's arguments can name its sprite, recorded as an annotation
// on its --sprite flag with setSpriteArgs. A command without one never takes
// a sprite name as an argument: exec's arguments are the remote command,
// checkpoint info's a version ID, proxy's ports.
const (
	spriteArgsAnnotation = "sprites_sprite_args"

	// spriteArgsName: the first argument, if given, is the sprite's name.
	spriteArgsName = "name"
	// spriteArgsNew: the first argument names the sprite to create.
	spriteArgsNew = "new"
	// spriteArgsPath: arguments may name it inline, as <sprite>:<path>.
	spriteArgsPath = "path"
	// spriteArgsOptional: the command works without a sprite.
	spriteArgsOptional = "optional"
	// spriteArgsBeforeLast: with two arguments, the first is the sprite's
	// name; a lone argument names something in it, such as a service.
	spriteArgsBeforeLast = "before-last"
)

func setSpriteArgs(cmd *cobra.Command, mode string) {
	if err := cmd.Flags().SetAnnotation(spriteFlagName, spriteArgsAnnotation, []string{mode}); err != nil {
		panic(err)
	}
}

// commandAfterDashAnnotation marks a command whose arguments after "--" are
// a command to run in the sprite, so they never name the sprite.
const commandAfterDashAnnotation = "sprites_command_after_dash"

// setCommandAfterDash marks cmd as taking a command to run after "--".
func setCommandAfterDash(cmd *cobra.Command) {
	if err := cmd.Flags().SetAnnotation(spriteFlagName, commandAfterDashAnnotation, []string{"true"}); err != nil {
		panic(err)
	}
}

// inlineSprite returns the sprite named by a <sprite>:<path> argument.
func inlineSprite(arg string) (string, bool) {
	name, _, ok := strings.Cut(arg, ":")
	if !ok || name == "" || strings.Contains(name, "/") {
		return "", false
	}

	return name, true
}

const missingSpriteAdvice = "Pass --sprite and --org, or run 'fly sprites use <sprite> --org <org>' to set both for this directory."

// missingSpriteHint reports whether the command needs a sprite and was given
// nothing that names one: no --sprite, no .sprite file naming one, and no
// argument that does for this command (see setSpriteArgs). It returns the
// advice to give. Commands that act on an organization, like list, take no
// visible --sprite.
func missingSpriteHint(ctx context.Context) (string, bool) {
	fs := flag.FromContext(ctx)
	if fs == nil {
		return "", false
	}

	f := fs.Lookup(spriteFlagName)
	if f == nil || f.Hidden || f.Value.String() != "" {
		return "", false
	}

	// A .sprite file may name a sprite without an organization, which is
	// what's missing then. A file that can't be read was reported earlier.
	if sf, _, err := readSpriteFile(state.WorkingDirectory(ctx)); err == nil && sf != nil && sf.Sprite != "" {
		return "", false
	}

	args := namingArgs(fs)

	var mode string
	if v := f.Annotations[spriteArgsAnnotation]; len(v) > 0 {
		mode = v[0]
	}

	switch mode {
	case spriteArgsOptional:
		return "", false
	case spriteArgsName:
		return missingSpriteAdvice, len(args) == 0
	case spriteArgsBeforeLast:
		return missingSpriteAdvice, len(args) < 2
	case spriteArgsNew:
		return "Pass the new sprite's name and --org: 'fly sprites create <name> --org <org>'.", len(args) == 0
	case spriteArgsPath:
		for _, arg := range args {
			if _, ok := inlineSprite(arg); ok {
				return "", false
			}
		}

		return missingSpriteAdvice + " Or name it in the path, as <sprite>:<path>.", true
	default:
		return missingSpriteAdvice, true
	}
}

// argOrFlagSprite returns the sprite named by arg, a command's optional
// positional sprite name, or else by the --sprite flag. Naming two different
// sprites is an error. It returns "" when neither names one.
func argOrFlagSprite(ctx context.Context, arg string) (string, error) {
	flagName := flag.GetString(ctx, spriteFlagName)

	switch {
	case arg != "" && flagName != "" && arg != flagName:
		return "", fmt.Errorf("sprite name specified both as an argument (%s) and with --sprite (%s)", arg, flagName)
	case arg != "":
		return arg, nil
	default:
		return flagName, nil
	}
}

// namedSprite resolves the sprite a command acts on without prompting. arg is
// the command's optional positional sprite name. Without one it falls back to
// the --sprite flag, then the .sprite file.
func (s *session) namedSprite(ctx context.Context, arg string) (string, error) {
	if name, err := argOrFlagSprite(ctx, arg); name != "" || err != nil {
		return name, err
	}

	sf, _, err := readSpriteFile(state.WorkingDirectory(ctx))
	if err != nil {
		return "", err
	}

	// A .sprite file names a sprite in one organization. It does not apply
	// when the command targets a different one, which only --org can make
	// it do; say so rather than that no sprite was named.
	if err := spriteFileOrgConflict(ctx, sf, s.Org); err != nil {
		return "", err
	}

	if sf != nil && sf.Sprite != "" && (sf.Organization == "" || s.Org == "" || sf.Organization == s.Org) {
		if s.Org == "" && sf.Organization != "" {
			if err := s.checkTokenOrg(ctx, sf); err != nil {
				return "", err
			}
		}

		return sf.Sprite, nil
	}

	return "", flyerr.WithSuggestion(errNoSprite,
		"Pass --sprite, or run 'fly sprites use <sprite>' to set one for this directory.")
}

// checkTokenOrg makes sure a .sprite file's sprite is the one a token from the
// environment reaches. Such a token works in its own organization, which the
// session doesn't know, so a same-named sprite there would otherwise be
// mistaken for the file's.
func (s *session) checkTokenOrg(ctx context.Context, sf *spriteFile) error {
	// The SDK reports a missing sprite only as an error string, so ask the
	// API directly.
	resp, err := s.request(ctx, http.MethodGet, "/v1/sprites/"+url.PathEscape(sf.Sprite))
	if err != nil {
		return fmt.Errorf("failed to look up sprite %s: %w", sf.Sprite, err)
	}
	defer resp.Body.Close() //nolint:errcheck

	suggestion := "Use a token for organization " + sf.Organization + ", unset " + tokenEnv +
		" to use your Fly.io login, or pass --sprite."

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return flyerr.WithSuggestion(
			fmt.Errorf("the .sprite file names sprite %s in organization %s, which %s cannot reach",
				sf.Sprite, sf.Organization, tokenEnv),
			suggestion,
		)
	default:
		return fmt.Errorf("failed to look up sprite %s: %w", sf.Sprite, responseError(resp))
	}

	var info struct {
		Organization string `json:"organization"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return fmt.Errorf("failed to look up sprite %s: %w", sf.Sprite, err)
	}

	// An API that doesn't say which organization the sprite is in gives
	// nothing to compare.
	if info.Organization != "" && info.Organization != sf.Organization {
		return flyerr.WithSuggestion(
			fmt.Errorf("the .sprite file names sprite %s in organization %s, but %s is for organization %s",
				sf.Sprite, sf.Organization, tokenEnv, info.Organization),
			suggestion,
		)
	}

	return nil
}

// spriteName is namedSprite, except that it offers a list to pick from when
// nothing names a sprite and the command is running interactively.
func (s *session) spriteName(ctx context.Context, arg string) (string, error) {
	name, err := s.namedSprite(ctx, arg)
	if !errors.Is(err, errNoSprite) || !iostreams.FromContext(ctx).IsInteractive() {
		return name, err
	}

	return s.selectSprite(ctx)
}

// sprite resolves the target sprite and returns a handle to it.
func (s *session) sprite(ctx context.Context, arg string) (*sprites.Sprite, error) {
	name, err := s.spriteName(ctx, arg)
	if err != nil {
		return nil, err
	}

	return s.Client.Sprite(name), nil
}

// selectSprite prompts for one of the organization's sprites.
func (s *session) selectSprite(ctx context.Context) (string, error) {
	if !iostreams.FromContext(ctx).IsInteractive() {
		return "", prompt.NonInteractiveError("a sprite must be specified when not running interactively")
	}

	result, err := s.Client.ListAllSpritesResult(ctx, "", nil)
	if err != nil {
		return "", listError(err)
	}

	if len(result.Sprites) == 0 {
		return "", flyerr.WithSuggestion(
			fmt.Errorf("no sprites found in organization %s", s.orgDisplay()),
			"Create one with 'fly sprites create <name>'.",
		)
	}

	options := make([]string, len(result.Sprites))
	for i, sp := range result.Sprites {
		options[i] = fmt.Sprintf("%s (%s)", sp.Name(), sp.Status)
	}

	var index int
	if err := prompt.Select(ctx, &index, "Select a sprite:", "", options...); err != nil {
		return "", err
	}

	return result.Sprites[index].Name(), nil
}

// request sends an authenticated request to the Sprites API for the few
// endpoints the SDK does not wrap.
func (s *session) request(ctx context.Context, method, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.APIURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.Token)
	req.Header.Set("User-Agent", userAgent())

	return http.DefaultClient.Do(req)
}
