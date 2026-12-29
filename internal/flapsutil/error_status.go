package flapsutil

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/superfly/fly-go/flaps"
)

func IsAuthorizationError(err error) bool {
	var apiErr *flaps.FlapsError
	return errors.As(err, &apiErr) && (apiErr.ResponseStatusCode == http.StatusUnauthorized || apiErr.ResponseStatusCode == http.StatusForbidden)
}

// IsMissingRoute reports whether err is the Machines API's answer to a path
// it has no route for, such as a route newer than the API serving it. Its
// router answers those with a plain-text 404 (or a 405 when the path exists
// for other methods). Everything the API's handlers answer, a missing app
// included, is a JSON body with an "error" field.
func IsMissingRoute(err error) bool {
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

const VolumePlacementCapacityStatus = flaps.StatusCode("volume_placement_capacity")

// HasErrorStatusCode reports whether err or any error it wraps carries status.
// Error pools can join several Flaps errors, so errors.As alone is insufficient:
// it can stop at an earlier Flaps error with a different status.
func HasErrorStatusCode(err error, status flaps.StatusCode) bool {
	if statusErr, ok := err.(flaps.ErrorStatusCode); ok {
		if actual := statusErr.StatusCode(); actual != nil && *actual == status {
			return true
		}
	}

	switch err := err.(type) {
	case interface{ Unwrap() []error }:
		for _, inner := range err.Unwrap() {
			if HasErrorStatusCode(inner, status) {
				return true
			}
		}
	case interface{ Unwrap() error }:
		return HasErrorStatusCode(err.Unwrap(), status)
	}

	return false
}
