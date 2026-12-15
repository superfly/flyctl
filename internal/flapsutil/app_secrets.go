package flapsutil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
)

// ErrCreateAppSecretUnsupported reports that the Machines API has no
// create-only secrets route, so CreateAppSecret could not run.
var ErrCreateAppSecretUnsupported = errors.New("the Machines API has no create-only secrets route")

// CreateAppSecret sets the app secret name to value only if the app has no
// secret by that name, through the Machines API's create-only route, which
// fly-go has no method for. The API never overwrites an existing secret: it
// answers 409 instead, which IsSecretConflict reports. When the API doesn't
// have the route, the error is ErrCreateAppSecretUnsupported.
func CreateAppSecret(ctx context.Context, client FlapsClient, appName, name, value string) (*fly.SetAppSecretResp, error) {
	path := fmt.Sprintf("/apps/%s/secrets/%s/create", url.PathEscape(appName), url.PathEscape(name))

	// A retry after an answer that hides a finished create would see the
	// secret this call set and report a conflict.
	ctx = fly.WithoutHTTPRetries(ctx)

	var out fly.SetAppSecretResp
	err := sendAPIRequest(ctx, client, http.MethodPost, path, fly.SetAppSecretRequest{Value: value}, &out)
	if isMissingRoute(err) {
		return nil, ErrCreateAppSecretUnsupported
	}
	if err != nil {
		return nil, err
	}

	return &out, nil
}

// IsSecretConflict reports whether err is the Machines API refusing to create
// a secret that already exists.
func IsSecretConflict(err error) bool {
	var apiErr *flaps.FlapsError

	return errors.As(err, &apiErr) && apiErr.ResponseStatusCode == http.StatusConflict
}

// isMissingRoute reports whether err is the Machines API's answer to a path
// it has no route for. Its router answers those with a plain-text 404 (or a
// 405 when the path exists for other methods). Everything the API's handlers
// answer, a missing app included, is a JSON body with an "error" field.
func isMissingRoute(err error) bool {
	var apiErr *flaps.FlapsError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.ResponseStatusCode != http.StatusNotFound && apiErr.ResponseStatusCode != http.StatusMethodNotAllowed {
		return false
	}

	var payload struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(apiErr.ResponseBody, &payload) == nil && strings.TrimSpace(payload.Error) != "" {
		return false
	}

	return true
}
