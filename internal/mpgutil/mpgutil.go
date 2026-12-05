package mpgutil

import (
	"fmt"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/superfly/fly-go/flaps"
)

// Defaults for a Managed Postgres cluster.
const (
	DefaultUsername       = "fly-user"
	DefaultDatabase       = "fly-db"
	DefaultPort           = 5432
	DefaultPGMajorVersion = 17

	// DefaultLocalProxyPort is the local port fly mpg proxy listens on
	// unless told otherwise.
	DefaultLocalProxyPort = "16380"

	// ConnectLocalProxyPort is the local port fly mpg connect asks for: "0"
	// picks a free one, so several connects can run at once and none of them
	// collides with a running fly mpg proxy.
	ConnectLocalProxyPort = "0"
)

// LocalBindAddr returns the address a local proxy binds to: bindAddr, or
// loopback when it's empty. fly mpg connect has no --bind-addr flag, and an
// empty address would make its proxy listen on every interface.
func LocalBindAddr(bindAddr string) string {
	if bindAddr == "" {
		return "127.0.0.1"
	}

	return bindAddr
}

// ListenPort returns the port of a proxy's local listen address, as
// proxy.StartListener returns it.
func ListenPort(addr net.Addr) (string, error) {
	if tcp, ok := addr.(*net.TCPAddr); ok {
		return strconv.Itoa(tcp.Port), nil
	}

	_, port, err := net.SplitHostPort(addr.String())
	if err != nil {
		return "", fmt.Errorf("local proxy address %s has no port: %w", addr, err)
	}

	return port, nil
}

// supportedPGMajorVersions lists the Postgres major versions a new cluster can
// run, oldest first.
var supportedPGMajorVersions = []int{16, 17, 18}

// SupportedPGMajorVersionsText lists the supported Postgres major versions for
// help and error text, as in "16, 17 and 18".
func SupportedPGMajorVersionsText() string {
	names := make([]string, len(supportedPGMajorVersions))
	for i, version := range supportedPGMajorVersions {
		names[i] = strconv.Itoa(version)
	}

	last := len(names) - 1

	return strings.Join(names[:last], ", ") + " and " + names[last]
}

// ValidatePGMajorVersion reports whether a new cluster can run the given
// Postgres major version.
func ValidatePGMajorVersion(version int) error {
	if slices.Contains(supportedPGMajorVersions, version) {
		return nil
	}

	return fmt.Errorf("invalid Postgres major version: %d. Supported versions are %s", version, SupportedPGMajorVersionsText())
}

// developerPlan is the key of the Developer plan.
const developerPlan = "dev-256"

// AppEndpoint returns the endpoint an app's DATABASE_URL points at: the direct
// one on the Developer plan (dev-256), the pooler on the others.
func AppEndpoint(c flaps.ManagedPostgresCluster) flaps.ManagedPostgresEndpoint {
	if c.Plan == developerPlan {
		return c.Endpoints.Primary.Direct
	}

	return c.Endpoints.Primary.Pooler
}

// ConnectionURI builds a libpq connection string for the cluster's default user
// and database via AppEndpoint, using the given password. The API returns no
// connection string, so flyctl assembles it client-side.
func ConnectionURI(c flaps.ManagedPostgresCluster, password string) string {
	endpoint := AppEndpoint(c)
	host := endpoint.Host
	if endpoint.Port != 0 && endpoint.Port != DefaultPort {
		host = fmt.Sprintf("%s:%d", host, endpoint.Port)
	}

	u := url.URL{
		Scheme: "postgresql",
		User:   url.UserPassword(DefaultUsername, password),
		Host:   host,
		Path:   "/" + DefaultDatabase,
	}

	return u.String()
}
