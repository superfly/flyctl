package flapsutil

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"

	"github.com/superfly/fly-go/flaps"
)

// ListAppFlycastAddresses returns only app-wide private addresses.
// GetIPAssignments decodes both null and "" into the same Go string.
// Older addresses can have an empty service name, which is still scoped
// to a service. Only an explicit null belongs to the whole app.
func ListAppFlycastAddresses(ctx context.Context, client FlapsClient, appName string) ([]flaps.IPAssignment, error) {
	var response struct {
		IPs []struct {
			flaps.IPAssignment
			ServiceName json.RawMessage `json:"service_name"`
		} `json:"ips"`
	}
	path := "/apps/" + url.PathEscape(appName) + "/ip_assignments"
	if err := sendRequest(ctx, client, http.MethodGet, path, &response); err != nil {
		return nil, err
	}
	if response.IPs == nil {
		return nil, errors.New("missing IP assignments")
	}

	var addresses []flaps.IPAssignment
	for _, ip := range response.IPs {
		if ip.Type() == flaps.IPAssignmentTypePrivateV6 && !ip.Shared && string(ip.ServiceName) == "null" {
			addresses = append(addresses, ip.IPAssignment)
		}
	}

	return addresses, nil
}
