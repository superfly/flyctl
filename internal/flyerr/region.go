package flyerr

import (
	"net/http"
	"regexp"

	"github.com/superfly/fly-go/flaps"
)

// The API gives this refusal no separate error code. Match only the two
// complete suggestions it returns when a region is closed to new resources.
var deprecatedRegionRefusal = regexp.MustCompile("^Region [a-z]{3} is deprecated and cannot have new resources provisioned\\. " +
	"(Please consider using an alternate region such as [a-z]{3}|Please use an alternative region \\(see `fly platform regions`\\)\\.)$")

// IsDeprecatedRegionRefusal reports whether the API rejected a resource
// create because the requested region is closed to this organization.
func IsDeprecatedRegionRefusal(err *flaps.FlapsError) bool {
	return err != nil && err.ResponseStatusCode == http.StatusBadRequest && deprecatedRegionRefusal.MatchString(err.Error())
}
