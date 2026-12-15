package flapsutil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	clientsignals "github.com/superfly/client-signals/go"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/buildinfo"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/requestauth"
	"github.com/superfly/flyctl/internal/tracing"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// This file calls the Machines API's list of a Machine's config versions,
// which fly-go has no method for. The client builds the request, so the base
// URL and the credentials are the ones its own methods use, and failures are
// *flaps.FlapsError like theirs.

// MachineVersion is one stored config of a Machine. Version is a ULID, so it
// sorts by creation time. UserConfig is the config as the create or update
// request gave it.
type MachineVersion struct {
	Version    string             `json:"version"`
	UserConfig *fly.MachineConfig `json:"user_config"`
}

// ListMachineVersions lists every stored config version of a Machine, in the
// order the API returns them.
func ListMachineVersions(ctx context.Context, client FlapsClient, appName, machineID string) ([]MachineVersion, error) {
	for _, id := range []string{appName, machineID} {
		if id == "" || id == "." || id == ".." {
			return nil, errors.New("invalid app name or Machine ID")
		}
	}

	path := fmt.Sprintf("/apps/%s/machines/%s/versions", url.PathEscape(appName), url.PathEscape(machineID))

	var out []MachineVersion
	if err := sendMachinesRequest(ctx, client, http.MethodGet, path, &out); err != nil {
		return nil, err
	}

	return out, nil
}

func sendMachinesRequest(ctx context.Context, client FlapsClient, method, path string, out any) error {
	req, err := client.NewRequest(ctx, method, path, nil, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", buildinfo.UserAgent())

	signals := clientsignals.DetectOnce()
	transport := signals.WrapTransport(tracing.NewTransport(requestauth.Transport(nil)))
	httpClient, err := fly.NewHTTPClient(logger.MaybeFromContext(ctx), otelhttp.NewTransport(transport))
	if err != nil {
		return fmt.Errorf("can't set up HTTP client: %w", err)
	}

	res, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return fmt.Errorf("failed to read response body: %w", err)
	}

	if res.StatusCode < 200 || res.StatusCode > 299 {
		return &flaps.FlapsError{
			OriginalError:      machinesAPIError(res.StatusCode, body),
			ResponseStatusCode: res.StatusCode,
			ResponseBody:       body,
			FlyRequestId:       res.Header.Get("fly-request-id"),
		}
	}

	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("failed decoding response: %w", err)
	}

	return nil
}

func machinesAPIError(status int, body []byte) error {
	var payload struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &payload) == nil && strings.TrimSpace(payload.Error) != "" {
		return errors.New(payload.Error)
	}

	snippet := strings.TrimSpace(string(body))
	if len(snippet) > 200 {
		snippet = snippet[:200] + "…"
	}
	if snippet == "" {
		snippet = http.StatusText(status)
	}

	return fmt.Errorf("the Machines API returned status %d: %s", status, snippet)
}
