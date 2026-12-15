package flapsutil

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	fly "github.com/superfly/fly-go"
)

// This file calls the Machines API's list of a Machine's config versions,
// which fly-go has no method for, through sendRequest.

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
	if err := sendRequest(ctx, client, http.MethodGet, path, &out); err != nil {
		return nil, err
	}

	return out, nil
}
