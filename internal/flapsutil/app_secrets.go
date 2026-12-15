package flapsutil

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
)

// CreateAppSecret sets the app secret name to value only if the app has no
// secret by that name, through the Machines API's create-only route, which
// fly-go has no method for. The API never overwrites an existing secret: it
// answers 409 instead, which IsSecretConflict reports. When the API doesn't
// have the route yet, IsMissingRoute reports the error.
func CreateAppSecret(ctx context.Context, client FlapsClient, appName, name, value string) (*fly.SetAppSecretResp, error) {
	path := fmt.Sprintf("/apps/%s/secrets/%s/create", url.PathEscape(appName), url.PathEscape(name))

	// A retry after an answer that hides a finished create would see the
	// secret this call set and report a conflict.
	ctx = fly.WithoutHTTPRetries(ctx)

	var out fly.SetAppSecretResp
	if err := sendAPIRequest(ctx, client, http.MethodPost, path, fly.SetAppSecretRequest{Value: value}, &out); err != nil {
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
