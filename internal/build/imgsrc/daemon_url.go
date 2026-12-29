package imgsrc

import (
	"fmt"
	"net"
	"net/url"
	"strings"
)

func builderAPIURL(daemonHost, path string) (string, error) {
	parsed, err := url.Parse(daemonHost)
	if err != nil {
		return "", err
	}

	hostname := parsed.Hostname()
	if hostname == "" {
		return "", fmt.Errorf("failed to parse daemon host %q: missing hostname", daemonHost)
	}

	if parsed.Scheme == "https" {
		// The WireGuard-less client dials the public builder over TLS itself.
		// Keep the request URL as HTTP so the transport does not start a
		// second TLS handshake, but omit :8080 from the Host header.
		parsed.Host = hostname
		if strings.Contains(hostname, ":") {
			parsed.Host = "[" + hostname + "]"
		}
		parsed.Scheme = "http"
	} else {
		parsed.Host = net.JoinHostPort(hostname, "8080")
		parsed.Scheme = "http"
	}
	parsed.Path = path

	return parsed.String(), nil
}
