package imgsrc

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/url"

	xproxy "golang.org/x/net/proxy"
)

// dialDepotProxy opens a proxy tunnel for the worker's gRPC connection.
func dialDepotProxy(ctx context.Context, target string, proxy *url.URL) (net.Conn, error) {
	dialer := &net.Dialer{}
	var err error
	var conn net.Conn
	port := proxy.Port()
	switch proxy.Scheme {
	case "socks5", "socks5h":
		socks, err := xproxy.FromURL(proxy, dialer)
		if err != nil {
			return nil, err
		}

		// Both built-in SOCKS5 schemes implement ContextDialer.
		return socks.(xproxy.ContextDialer).DialContext(ctx, "tcp", target)
	case "http":
		if port == "" {
			port = "80"
		}
		conn, err = dialer.DialContext(ctx, "tcp", net.JoinHostPort(proxy.Hostname(), port))
	case "https":
		if port == "" {
			port = "443"
		}
		conn, err = (&tls.Dialer{NetDialer: dialer}).DialContext(ctx, "tcp", net.JoinHostPort(proxy.Hostname(), port))
	default:
		return nil, fmt.Errorf("unsupported builder proxy scheme %q", proxy.Scheme)
	}
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: target}, Host: target, Header: make(http.Header)}
	if proxy.User != nil {
		password, _ := proxy.User.Password()
		req.Header.Set("Proxy-Authorization", "Basic "+basicAuth(proxy.User.Username(), password))
	}
	if err := req.Write(conn); err != nil {
		conn.Close()

		return nil, err
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), req) //nolint:bodyclose // CONNECT transfers the socket to gRPC on success. Errors close it below.
	if err != nil {
		conn.Close()

		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		conn.Close()

		return nil, fmt.Errorf("builder proxy CONNECT returned HTTP %d", res.StatusCode)
	}
	// The TLS peer waits for our ClientHello before sending application bytes.
	if !stop() {
		conn.Close()

		return nil, ctx.Err()
	}

	return conn, nil
}
