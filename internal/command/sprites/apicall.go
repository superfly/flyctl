package sprites

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	sprites "github.com/superfly/sprites-go"
	"go.opentelemetry.io/otel/propagation"
)

// sprites2APIVersion is the Sprites API version whose request and reply
// shapes the services and logs commands use. A request without a version
// header gets the Sprites 1 shapes, even for a Sprites 2 sprite.
const sprites2APIVersion = "2026-12-01"

// sprites2APIKey marks a context whose API requests ask for sprites2APIVersion.
type sprites2APIKey struct{}

// withSprites2API returns ctx with every apiCall, apiStream and getJSON made
// under it sending the Sprites-Api-Version header for sprites2APIVersion.
// Use it only for requests to a sprite requireSprites2 has let through.
func withSprites2API(ctx context.Context) context.Context {
	return context.WithValue(ctx, sprites2APIKey{}, true)
}

// apiHeaderTimeout bounds how long apiCall waits for the API to start its
// reply, so a request the API never answers fails rather than hangs.
var apiHeaderTimeout = 60 * time.Second

var (
	// apiClient is for requests the API answers promptly.
	apiClient = &http.Client{Transport: apiTransport(apiHeaderTimeout)}

	// apiStreamClient is for streams and slow operations, which only the
	// context bounds once connected.
	apiStreamClient = &http.Client{Transport: apiTransport(0)}
)

// apiTransport is http.DefaultTransport, which keeps its proxy settings and
// dial timeout, with a response header timeout.
func apiTransport(headerTimeout time.Duration) http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = headerTimeout

	return t
}

// apiCall sends an authenticated request to the Sprites API for an endpoint
// the SDK does not wrap, failing if the reply doesn't start within
// apiHeaderTimeout. A non-nil body is sent as JSON. A response with an error
// status is closed and returned as an error, an *sprites.APIError when the
// API described it; otherwise the caller closes the body.
func (s *session) apiCall(ctx context.Context, method, path string, body any) (*http.Response, error) {
	return s.send(ctx, apiClient, method, path, body)
}

// apiStream is apiCall for an NDJSON stream, or an operation the API replies
// to only once it's done, such as one that restarts the sprite. Only ctx
// bounds it.
func (s *session) apiStream(ctx context.Context, method, path string, body any) (*http.Response, error) {
	return s.send(ctx, apiStreamClient, method, path, body)
}

func (s *session) send(ctx context.Context, client *http.Client, method, path string, body any) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}

		reader = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, s.APIURL+path, reader)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Authorization", "Bearer "+s.Token)
	req.Header.Set("User-Agent", userAgent())
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if ctx.Value(sprites2APIKey{}) != nil {
		req.Header.Set("Sprites-Api-Version", sprites2APIVersion)
	}
	propagation.TraceContext{}.Inject(ctx, propagation.HeaderCarrier(req.Header))

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode >= 400 {
		defer resp.Body.Close() //nolint:errcheck

		return nil, apiError(resp)
	}

	return resp, nil
}

// getJSON reads the JSON reply to a GET request for path into v.
func (s *session) getJSON(ctx context.Context, path string, v any) error {
	resp, err := s.apiCall(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close() //nolint:errcheck

	return json.NewDecoder(resp.Body).Decode(v)
}

// apiError describes a failed response. The SDK's parser keeps the status,
// request ID and rate-limit headers, but misreads two shapes newer endpoints
// use, so start from it and fix the code and message for those; anything
// else goes to responseError.
func apiError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

	apiErr := sprites.ParseAPIError(resp, body)

	// The code and message nested under "error".
	var structured struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}

	if apiErr != nil && json.Unmarshal(body, &structured) == nil && (structured.Error.Code != "" || structured.Error.Message != "") {
		apiErr.ErrorCode, apiErr.Message = structured.Error.Code, structured.Error.Message

		return apiErr
	}

	// A refused network policy names the rule at fault, by its index in
	// "rules", and the unknown field, next to a flat code.
	var flat struct {
		Error string `json:"error"`
		Rule  *int   `json:"rule"`
		Key   string `json:"key"`
	}

	if apiErr != nil && json.Unmarshal(body, &flat) == nil && flat.Error != "" && (flat.Rule != nil || flat.Key != "") {
		var where []string
		if flat.Rule != nil {
			where = append(where, fmt.Sprintf("rules[%d]", *flat.Rule))
		}
		if flat.Key != "" {
			where = append(where, fmt.Sprintf("key %q", flat.Key))
		}

		apiErr.ErrorCode, apiErr.Message = flat.Error, flat.Error+" ("+strings.Join(where, ", ")+")"

		return apiErr
	}

	resp.Body = io.NopCloser(bytes.NewReader(body))

	return responseError(resp)
}

// spritePath is the API path of a sprite, or of path below it when path is
// not empty.
func spritePath(name, path string) string {
	p := "/v1/sprites/" + url.PathEscape(name)
	if path != "" {
		p += "/" + path
	}

	return p
}

// requireSprites2 fails when the API says the sprite runs on Sprites 1,
// which lacks the operation what names, such as "stop". Asking first matters:
// a request for an operation a Sprites 1 sprite lacks would wake it before
// failing. A sprite the API does not say a backend for is let through.
func (s *session) requireSprites2(ctx context.Context, name, what string) error {
	backend, err := s.spriteBackend(ctx, name)
	if err != nil {
		return err
	}

	if backend == "sprites_1" {
		return fmt.Errorf("%s is not available for sprite %s, which runs on Sprites 1", what, name)
	}

	return nil
}

// spriteBackend returns the backend the API says the sprite runs on,
// "sprites_1" or "sprites_2", or "" when it doesn't say.
func (s *session) spriteBackend(ctx context.Context, name string) (string, error) {
	var info struct {
		Backend string `json:"backend"`
	}
	if err := s.getJSON(ctx, spritePath(name, ""), &info); err != nil {
		return "", fmt.Errorf("failed to look up sprite %s: %w", name, err)
	}

	return info.Backend, nil
}

// requireSprites2Org fails when the organization has never had Sprites 2,
// which what, such as "usage", only covers. The settings' macaroon_tokens
// flag turns on with Sprites 2 and stays on, so an organization whose new
// sprites went back to Sprites 1 still reaches its Sprites 2 sprites. When
// the settings can't be read, as with a token that may read usage but not
// settings, or don't say, the command is let through.
func (s *session) requireSprites2Org(ctx context.Context, what string) error {
	var reply struct {
		Settings struct {
			MacaroonTokens *bool `json:"macaroon_tokens"`
		} `json:"settings"`
	}

	if err := s.getJSON(ctx, "/v1/organization/settings", &reply); err != nil {
		return nil
	}

	if m := reply.Settings.MacaroonTokens; m != nil && !*m {
		return fmt.Errorf("%s is not available for organization %s, which runs on Sprites 1", what, s.orgDisplay())
	}

	return nil
}
