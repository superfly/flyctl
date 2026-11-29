package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"syscall"

	genq "github.com/Khan/genqlient/graphql"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"

	"github.com/superfly/flyctl/internal/flyerr"
)

const statusPageURL = "https://status.flyio.net"

// withTransientHint adds a suggestion to errors that look temporary: the
// network failed or a Fly.io API answered 5xx, 429 or 408. Without one, a
// person or agent can't tell "connection refused" from a real problem with
// their app, and tends to give up or start changing config that was fine.
//
// The advice depends on whether the request could have changed anything. A
// request that never connected made no change, so retrying is safe. After a
// 5xx, a timeout or a dropped connection the server may have acted, so the
// hint says to check before retrying something that changes state.
//
// Errors that already carry a suggestion keep it.
func withTransientHint(err error) error {
	if err == nil || flyerr.GetErrorSuggestion(err) != "" {
		return err
	}

	if hint := transientHint(err); hint != "" {
		return flyerr.WithSuggestion(err, hint)
	}

	return err
}

func transientHint(err error) string {
	// Ctrl-C, or the command's own deadline (often a --wait-timeout).
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return ""
	}

	host := requestHost(err)

	if neverConnected(err) {
		return fmt.Sprintf("Couldn't connect to %s, so this request made no change. This is usually a network problem or a brief outage: retrying is safe. If it keeps failing, check %s.", host, statusPageURL)
	}

	switch status := apiStatus(err); {
	case status == http.StatusTooManyRequests:
		return "Fly.io is rate limiting these requests. Wait a little, then retry."
	case status == http.StatusRequestTimeout, status >= 500 && status < 600:
		return fmt.Sprintf("%s returned %d %s. This is usually temporary. %s", host, status, http.StatusText(status), checkBeforeRetry)
	}

	if droppedOrTimedOut(err) {
		return fmt.Sprintf("The connection to %s failed partway through the request. This is usually temporary. %s", host, checkBeforeRetry)
	}

	return ""
}

const checkBeforeRetry = "If the command changes something, check whether that change happened (for example with `fly status`) before you retry. If it keeps failing, check " + statusPageURL + "."

// neverConnected reports a failure to open a connection at all: refused,
// unreachable, DNS lookup failed, or the dial timed out. Typed checks only,
// so a message that happens to contain "refused" or "EOF" doesn't count.
func neverConnected(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}

	var opErr *net.OpError

	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// droppedOrTimedOut reports an HTTP request that connected and then lost the
// connection or timed out waiting, when the server may already have acted.
func droppedOrTimedOut(err error) bool {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return false
	}

	if urlErr.Timeout() {
		return true
	}

	return errors.Is(urlErr, io.EOF) || errors.Is(urlErr, io.ErrUnexpectedEOF) || errors.Is(urlErr, syscall.ECONNRESET)
}

// The GraphQL client flyctl uses for hand-written queries reports a failed
// HTTP status only in its message.
var graphqlStatus = regexp.MustCompile(`server returned a non-200 status code: (\d{3})`)

// apiStatus returns the HTTP status of the failed API call behind err, or 0.
func apiStatus(err error) int {
	var flapsErr *flaps.FlapsError
	if errors.As(err, &flapsErr) && flapsErr.ResponseStatusCode != 0 {
		return flapsErr.ResponseStatusCode
	}

	var apiErr *fly.ApiError
	if errors.As(err, &apiErr) && apiErr.Status != 0 {
		return apiErr.Status
	}

	var gqlErr *genq.HTTPError
	if errors.As(err, &gqlErr) && gqlErr.StatusCode != 0 {
		return gqlErr.StatusCode
	}

	// Any other API client error that reports its status.
	var withStatus interface{ HTTPStatus() int }
	if errors.As(err, &withStatus) {
		return withStatus.HTTPStatus()
	}

	if m := graphqlStatus.FindStringSubmatch(err.Error()); m != nil {
		status, _ := strconv.Atoi(m[1])
		return status
	}

	return 0
}

// requestHost names the server the failed request went to, or "Fly.io" when
// the error doesn't say.
func requestHost(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if u, perr := url.Parse(urlErr.URL); perr == nil && u.Hostname() != "" {
			return u.Hostname()
		}
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.Name != "" {
		return dnsErr.Name
	}

	return "Fly.io"
}
