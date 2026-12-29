package appsecrets

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/superfly/fly-go"

	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/logger"
)

// List returns a list of app secrets. client must be a flaps client for appName.
// List will use the best known minvers for appName when listing secrets.
func List(ctx context.Context, client flapsutil.FlapsClient, appName string) ([]fly.AppSecret, error) {
	minver, err := GetMinvers(appName)
	if err != nil {
		return nil, err
	}

	return client.ListAppSecrets(ctx, appName, minver, false)
}

// Update sets setSecrets and unsets unsetSecrets. client must be a flaps client for appName.
// It is not an error to unset a secret that does not exist.
// Update will keep track of the secrets minvers for appName after successfully changing secrets.
func Update(ctx context.Context, client flapsutil.FlapsClient, appName string, setSecrets map[string]string, unsetSecrets []string) error {
	update := map[string]*string{}
	for name, value := range setSecrets {
		update[name] = &value
	}
	for _, name := range unsetSecrets {
		update[name] = nil
	}

	if len(update) == 0 {
		return nil
	}

	resp, err := client.UpdateAppSecrets(ctx, appName, update)
	if err != nil {
		return err
	}

	if err := SetMinvers(ctx, appName, resp.Version); err != nil {
		return &VersionSaveError{Err: err}
	}

	return nil
}

// ErrSecretExists reports that Create found the app already has a secret by
// that name and left it unchanged.
var ErrSecretExists = errors.New("secret already exists")

// Create sets the secret name to value only if appName has no secret by that
// name, and keeps track of the secrets minvers like Update. The API checks and
// writes in one step, so a secret set by someone else in the meantime is never
// overwritten: Create returns an error wrapping ErrSecretExists instead.
//
// When the API has no create-only route, Create falls back to Update, which
// overwrites, so callers should still check for the secret beforehand.
func Create(ctx context.Context, client flapsutil.FlapsClient, appName, name, value string) error {
	resp, err := flapsutil.CreateAppSecret(ctx, client, appName, name, value)
	switch {
	case flapsutil.IsMissingRoute(err):
		logger.MaybeFromContext(ctx).Debugf("the Machines API has no create-only secrets route (%v); setting secret %s with the overwriting setter", err, name)

		return Update(ctx, client, appName, map[string]string{name: value}, nil)
	case flapsutil.IsSecretConflict(err):
		return fmt.Errorf("%w: %s", ErrSecretExists, name)
	case err != nil:
		return err
	}

	if resp.Version == 0 {
		// The API didn't say which version the secret is in: ask for the
		// latest one, as `fly secrets sync` does.
		if err := Sync(ctx, client, appName); err != nil {
			var saveErr *VersionSaveError
			if !errors.As(err, &saveErr) {
				err = &VersionSaveError{Err: err}
			}

			return err
		}

		return nil
	}

	if err := SetMinvers(ctx, appName, resp.Version); err != nil {
		return &VersionSaveError{Err: err}
	}

	return nil
}

// VersionSaveError reports that Update or Create changed the secrets remotely
// but could not learn or save their new minimum version locally. Its message is the underlying
// error's, unchanged, so callers that only print it keep their existing
// output; callers that need to tell the user the remote change went through
// can detect it with errors.As.
type VersionSaveError struct{ Err error }

func (e *VersionSaveError) Error() string { return e.Err.Error() }
func (e *VersionSaveError) Unwrap() error { return e.Err }

// Sync sets the min version for the app to the current min version, allowing
// any previously set secret to be visible in deploys.
func Sync(ctx context.Context, client flapsutil.FlapsClient, appName string) error {
	// This is somewhat of a hack -- we unset an non-existent secret and
	// we get back the latest min version after the unset.
	rand := make([]byte, 8)
	_, _ = crand.Read(rand)
	bogusDummySecret := fmt.Sprintf("BogusDummySecret_%s", hex.EncodeToString(rand))
	unsetSecrets := []string{bogusDummySecret}

	return Update(ctx, client, appName, nil, unsetSecrets)
}
