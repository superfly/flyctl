package flapsutil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	fly "github.com/superfly/fly-go"
)

// CreateAppSecret uses the create-only endpoint. A separate check followed by
// UpdateAppSecrets could overwrite a secret another writer just created.
func CreateAppSecret(ctx context.Context, client FlapsClient, app, name, value string) (uint64, error) {
	path := fmt.Sprintf("/apps/%s/secrets/%s/create", url.PathEscape(app), url.PathEscape(name))
	// Replaying a successful write after losing the response would return a conflict.
	res, err := doRequest(fly.WithoutHTTPRetries(ctx), client, http.MethodPost, path, fly.SetAppSecretRequest{Value: value})
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()

	// The body can include the secret. Only use the status and version.
	switch res.StatusCode {
	case http.StatusCreated:
		var result struct {
			Version uint64 `json:"version"`
		}
		if err := json.NewDecoder(res.Body).Decode(&result); err != nil {
			// The write succeeded, but the client has no minimum version to save.
			return 0, nil
		}

		return result.Version, nil
	case http.StatusConflict:
		return 0, errors.New("secret already exists")
	default:
		return 0, fmt.Errorf("secret creation returned HTTP %d", res.StatusCode)
	}
}
