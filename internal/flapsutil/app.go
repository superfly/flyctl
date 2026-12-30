package flapsutil

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flyerr"
)

// PostgresAppRole is the app role Flaps reports for Fly Postgres clusters.
const PostgresAppRole = "postgres_cluster"

type appDeleteKey struct{}

// DeleteApp makes one attempt. A lost response can hide a successful delete
// and the name may belong to a different app by the time we retry.
func DeleteApp(ctx context.Context, name string) error {
	// FlapsError doesn't carry Retry-After. Capture it for this request only.
	var delay string
	ctx = context.WithValue(fly.WithoutHTTPRetries(ctx), appDeleteKey{}, &delay)
	err := ClientFromContext(ctx).DeleteApp(ctx, name)
	// This limit has no status code in the response body. Other 429s can
	// also carry Retry-After, without sharing the organization's quota.
	apiErr, ok := errors.AsType[*flaps.FlapsError](err)
	if !ok || ctx.Err() != nil || apiErr.ResponseStatusCode != http.StatusTooManyRequests ||
		apiErr.Error() != "app deletions limited to 100/minute" {
		return err
	}
	seconds, parseErr := strconv.ParseUint(delay, 10, 8)
	if parseErr != nil || seconds == 0 || seconds > 60 {
		return err
	}

	return flyerr.WithSuggestion(err, fmt.Sprintf("Pause app deletions across this organization for %ds. Check that %q is still the intended app before trying again.", seconds, name))
}

// IsPostgresApp reports whether app is a Fly Postgres cluster.
func IsPostgresApp(app *flaps.App) bool {
	return app != nil && app.AppRole == PostgresAppRole
}

// DefaultNetwork is the name Flaps reports for an organization's default
// network. The web API and WireGuard tunnels identify that network by an
// empty name instead.
const DefaultNetwork = "default"

// NetworkName returns the app's network name in the form the web API and
// WireGuard tunnels expect: empty for the organization's default network,
// and the custom network's name otherwise.
func NetworkName(app *flaps.App) string {
	if app == nil || app.Network == DefaultNetwork {
		return ""
	}

	return app.Network
}

// NormalizeNetworkName turns a user-supplied network name into the form
// NetworkName returns: surrounding whitespace is dropped, and both an empty
// value and "default" mean the organization's default network ("").
func NormalizeNetworkName(name string) string {
	name = strings.TrimSpace(name)
	if name == DefaultNetwork {
		return ""
	}

	return name
}
