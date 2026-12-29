package spritestate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/superfly/flyctl/internal/buildinfo"
)

// DefaultAPIURL is the Sprites API flyctl talks to unless SPRITES_API_URL or
// SPRITE_URL names another.
const DefaultAPIURL = "https://api.sprites.dev"

// APIURL returns the Sprites API endpoint, honoring the environment variables
// the standalone sprite CLI uses.
func APIURL() string {
	for _, name := range []string{"SPRITES_API_URL", "SPRITE_URL"} {
		if v := strings.TrimRight(os.Getenv(name), "/"); v != "" {
			return v
		}
	}

	return DefaultAPIURL
}

// Narrowing is a request for a narrower Sprites token, in the API's fields
// (POST /v1/tokens/attenuate). Every field only narrows; unset ones add
// nothing.
type Narrowing struct {
	// TTL limits the token to this many seconds from now.
	TTL int64 `json:"ttl,omitempty"`
	// Sprites maps Sprite names to the actions allowed on each.
	Sprites map[string][]string `json:"sprites,omitempty"`
	// Privileges limits the token to these privileges. A pointer to an
	// empty list is the read-only token.
	Privileges *[]string `json:"privileges,omitempty"`
	Labels     []string  `json:"labels,omitempty"`
	NamePrefix string    `json:"name_prefix,omitempty"`
	// MaxSprites caps how many Sprites the token may create.
	MaxSprites *int `json:"max_sprites,omitempty"`
}

// Empty reports whether n narrows nothing.
func (n Narrowing) Empty() bool {
	return n.TTL == 0 && len(n.Sprites) == 0 && n.Privileges == nil &&
		len(n.Labels) == 0 && n.NamePrefix == "" && n.MaxSprites == nil
}

// TokenDescription is what the API says about a token (GET /v1/tokens/self).
type TokenDescription struct {
	ID        string            `json:"id"`
	Format    string            `json:"format"`
	ExpiresAt *time.Time        `json:"expires_at"`
	Caveats   []json.RawMessage `json:"caveats"`
}

// MintNamedToken exchanges a Fly.io macaroon for a new Sprites API token in
// org, listed in the organization under description.
func MintNamedToken(ctx context.Context, apiURL, org, flyMacaroon, description string) (string, error) {
	resp, err := tokenRequest(ctx, http.MethodPost, apiURL, org, flyMacaroon,
		map[string]string{"description": description})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", tokenError(resp)
	}

	var result struct {
		Token string `json:"token"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("failed to read the token response: %w", err)
	}

	if result.Token == "" {
		return "", errors.New("the API returned no token")
	}

	return result.Token, nil
}

// AttenuateToken narrows a Sprites token by n and returns the narrower copy.
// The API does it, since Sprite names resolve to ids there, but it is the
// same narrowing the token's holder could do offline: the copy shares the
// token's identity and is revoked with it.
func AttenuateToken(ctx context.Context, apiURL, token string, n Narrowing) (string, error) {
	data, err := json.Marshal(n)
	if err != nil {
		return "", err
	}

	resp, err := spritesTokenRequest(ctx, http.MethodPost, apiURL+"/v1/tokens/attenuate", token, data)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		return "", tokenError(resp)
	}

	var result struct {
		Token string `json:"token"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("failed to read the token response: %w", err)
	}

	if result.Token == "" {
		return "", errors.New("the API returned no token")
	}

	return result.Token, nil
}

// DescribeToken asks the API what token allows.
func DescribeToken(ctx context.Context, apiURL, token string) (*TokenDescription, error) {
	resp, err := spritesTokenRequest(ctx, http.MethodGet, apiURL+"/v1/tokens/self", token, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		return nil, tokenError(resp)
	}

	var desc TokenDescription
	if err := json.NewDecoder(resp.Body).Decode(&desc); err != nil {
		return nil, fmt.Errorf("failed to read the token description: %w", err)
	}

	return &desc, nil
}

// spritesTokenRequest is a request authenticated with a Sprites token.
func spritesTokenRequest(ctx context.Context, method, endpoint, token string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(endpoint, "/"), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", buildinfo.UserAgent())
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	return tokenClient().Do(req)
}
