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
	"github.com/superfly/flyctl/iostreams"
)

const (
	defaultAPIURL = "https://api.sprites.dev"

	// tokenEnv supplies a Sprites API token directly, bypassing the Fly.io
	// login. The standalone sprite CLI reads the same variable.
	tokenEnv = "SPRITE_TOKEN"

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
func requireSession(ctx context.Context) (context.Context, error) {
	if os.Getenv(tokenEnv) != "" {
		return ctx, nil
	}

	// Check --access-token before any sprites API call sees it. The Sprites
	// API, or the org lookup before it, would only answer with a 401 that
	// says nothing about the flag. flyctl's own startup may already have
	// used it, for example to check a fly.toml app's host issues.
	if given := flag.GetString(ctx, flagnames.AccessToken); given != "" &&
		len(tokens.Parse(given).GetMacaroonTokens()) == 0 {
		hasTTY := flag.FromContext(ctx).Lookup("tty") != nil

		return ctx, badAccessTokenError(given, hasTTY)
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
			return explainLimit(err)
		}

		if err := forgetToken(ctx, s); err != nil {
			return err
		}

		if s, err = newSession(ctx); err != nil {
			return err
		}
		defer s.close(ctx)

		return explainLimit(fn(ctx, s))
	}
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
		return nil, err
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

// resolveOrg picks the organization: the --org flag or FLY_ORG, then the
// .sprite file, then the saved default, then a prompt. None of that applies
// with a token from the environment.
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

	if slug := flag.GetOrg(ctx); slug != "" {
		return canonicalOrg(ctx, slug)
	}

	if sf, _, err := readSpriteFile(state.WorkingDirectory(ctx)); err != nil {
		return "", err
	} else if sf != nil && sf.Organization != "" {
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
			if nothingNamesSprite(ctx) {
				return "", flyerr.WithSuggestion(errNoSprite,
					"Pass --sprite and --org, or run 'fly sprites use <sprite> --org <org>' to set both for this directory.")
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
func badAccessTokenError(given string, hasTTY bool) error {
	err := errors.New("the token passed with --access-token (-t) can't be used by sprites commands")

	if strings.HasPrefix(given, "fo1_") {
		return flyerr.WithSuggestion(err,
			"It's a user token, and sprites commands need a macaroon token: pass one from 'fly tokens create', or leave out --access-token to use your 'fly auth login' login.")
	}

	// On a command with --tty, a value that can't be a credential is the
	// docker-style mistake. Elsewhere only a swallowed flag is.
	swallowed := !couldBeCredential(given) && (hasTTY || strings.HasPrefix(given, "-"))

	switch {
	case swallowed:
		hint := fmt.Sprintf("-t is short for --access-token, so it took %q as the token.", given)
		if hasTTY {
			hint += " For a terminal, use --tty."
		}

		return flyerr.WithSuggestion(err, hint)
	case hasTTY:
		return flyerr.WithSuggestion(err,
			"-t is short for --access-token. For a terminal, use --tty. Otherwise pass a token from 'fly tokens create', or leave out --access-token to use your login.")
	default:
		return flyerr.WithSuggestion(err,
			"Pass a token from 'fly tokens create', or leave out --access-token to use your login.")
	}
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
	}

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

// nothingNamesSprite reports whether the command acts on a sprite but was
// given nothing that names one: no --sprite, no argument and no .sprite file
// naming a sprite. Commands that act on an organization, like list, take no
// visible --sprite. Arguments aren't always sprite names
// (exec's are the remote command), so any argument at all counts as possibly
// naming one.
func nothingNamesSprite(ctx context.Context) bool {
	fs := flag.FromContext(ctx)
	if fs == nil {
		return false
	}

	if f := fs.Lookup(spriteFlagName); f == nil || f.Hidden {
		return false
	}

	if flag.GetString(ctx, spriteFlagName) != "" || len(flag.Args(ctx)) > 0 {
		return false
	}

	// A .sprite file may name a sprite without an organization, which is
	// what's missing then. A file that can't be read was reported earlier.
	if sf, _, err := readSpriteFile(state.WorkingDirectory(ctx)); err == nil && sf != nil && sf.Sprite != "" {
		return false
	}

	return true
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
	// when the command targets a different one.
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

	return http.DefaultClient.Do(req)
}
