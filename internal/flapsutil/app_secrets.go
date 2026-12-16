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

// ListAppSecretsForCreate requires create-only support before the caller
// provisions resources. The list is advisory. The write still has to reject
// a secret created in the meantime.
func ListAppSecretsForCreate(ctx context.Context, client FlapsClient, appName string, minVersion *uint64) ([]fly.AppSecret, error) {
	path := fmt.Sprintf("/apps/%s/secrets", url.PathEscape(appName))
	if minVersion != nil {
		path += fmt.Sprintf("?min_version=%d", *minVersion)
	}

	var out struct {
		fly.ListAppSecretsResp
		SupportsCreateOnly bool `json:"supports_create_only"`
	}
	if err := sendRequest(ctx, client, http.MethodGet, path, &out); err != nil {
		return nil, fmt.Errorf("listing app secrets: %w", err)
	}
	if !out.SupportsCreateOnly {
		return nil, errors.New("cannot attach until the Machines API confirms support for create-only secrets")
	}
	if out.Secrets == nil {
		return nil, errors.New("the Machines API did not return the app's secret list")
	}

	return out.Secrets, nil
}

// CreateAppSecret sets the app secret name to value only if the app has no
// secret by that name, through the Machines API's create-only route, which
// fly-go has no method for. The API never overwrites an existing secret: it
// answers 409 instead, which IsSecretConflict reports. When the API doesn't
// have the route yet, IsMissingRoute reports the error. A Version of 0 means
// the secret was created but the answer didn't say which version it is.
func CreateAppSecret(ctx context.Context, client FlapsClient, appName, name, value string) (*fly.SetAppSecretResp, error) {
	resp, _, err := CreateAppSecretWithStatus(ctx, client, appName, name, value)
	return resp, err
}

// CreateAppSecretWithStatus also returns the HTTP status for callers that
// need a confirmed 201 Created before recording a dependent resource.
func CreateAppSecretWithStatus(ctx context.Context, client FlapsClient, appName, name, value string) (*fly.SetAppSecretResp, int, error) {
	path := fmt.Sprintf("/apps/%s/secrets/%s/create", url.PathEscape(appName), url.PathEscape(name))

	// A retry after an answer that hides a finished create would see the
	// secret this call set and report a conflict. So a 502 or 503, which the
	// overwriting setter retries, is returned here: whether the secret was
	// created is unknown, and the caller can check before trying again.
	ctx = fly.WithoutHTTPRetries(ctx)

	var out fly.SetAppSecretResp
	status, err := sendRequestWithBody(ctx, client, http.MethodPost, path, fly.SetAppSecretRequest{Value: value}, &out)
	if errors.Is(err, errResponseNotDecoded) {
		// The API created the secret; only its answer is unreadable.
		return &fly.SetAppSecretResp{}, status, nil
	}
	if err != nil {
		return nil, status, err
	}

	return &out, status, nil
}

// IsSecretConflict reports whether err is the Machines API refusing to create
// a secret that already exists.
func IsSecretConflict(err error) bool {
	var apiErr *flaps.FlapsError

	return errors.As(err, &apiErr) && apiErr.ResponseStatusCode == http.StatusConflict
}
