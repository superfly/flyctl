package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"

	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/iostreams"
)

type statusErr int

func (e statusErr) Error() string   { return fmt.Sprintf("failed (status %d)", int(e)) }
func (e statusErr) HTTPStatus() int { return int(e) }

func TestTransientHint(t *testing.T) {
	refused := &url.Error{Op: "Get", URL: "https://api.machines.dev/v1/apps", Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}}
	noHost := &url.Error{Op: "Post", URL: "https://api.fly.io/graphql", Err: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "api.fly.io"}}}
	reset := &url.Error{Op: "Post", URL: "https://api.machines.dev/v1/apps/x/machines", Err: io.EOF}

	for _, tc := range []struct {
		name string
		err  error
		want string // substring; "" means no hint
	}{
		{"connection refused", fmt.Errorf("failed to list VMs: %w", refused), "Couldn't connect to api.machines.dev, so this request made no change"},
		{"dns", noHost, "Couldn't connect to api.fly.io"},
		{"flaps 503", fmt.Errorf("failed to list VMs: %w", &flaps.FlapsError{OriginalError: errors.New("upstream unavailable"), ResponseStatusCode: 503}), "Fly.io returned 503 Service Unavailable"},
		{"flaps 408", &flaps.FlapsError{OriginalError: errors.New("timeout"), ResponseStatusCode: 408}, "check whether that change happened"},
		{"flaps 429", &flaps.FlapsError{OriginalError: errors.New("slow down"), ResponseStatusCode: 429}, "rate limiting"},
		{"api error 502", &fly.ApiError{Message: "502 Bad Gateway", Status: 502}, "returned 502 Bad Gateway"},
		{"graphql 503", errors.New("failed to run get_app: server returned a non-200 status code: 503"), "returned 503"},
		{"client with status", statusErr(500), "returned 500"},
		{"dropped connection", reset, "failed partway through the request"},

		{"flaps 404", &flaps.FlapsError{OriginalError: errors.New("app not found"), ResponseStatusCode: 404}, ""},
		{"plain error", errors.New("the config for your app is missing an app name"), ""},
		{"parse EOF", fmt.Errorf("reading fly.toml: %w", io.ErrUnexpectedEOF), ""},
		{"words that look like network errors", errors.New("permission refused thereof EOF"), ""},
		{"own deadline", fmt.Errorf("waiting for machine: %w", context.DeadlineExceeded), ""},
		{"canceled", context.Canceled, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := flyerr.GetErrorSuggestion(withTransientHint(tc.err))
			if tc.want == "" {
				assert.Empty(t, got)
			} else {
				assert.Contains(t, got, tc.want)
			}
		})
	}
}

func TestTransientHintKeepsExistingSuggestion(t *testing.T) {
	err := flyerr.WithSuggestion(&flaps.FlapsError{ResponseStatusCode: 503, OriginalError: errors.New("down")}, "Try increasing the --wait-timeout")

	assert.Equal(t, "Try increasing the --wait-timeout", flyerr.GetErrorSuggestion(withTransientHint(err)))
}

func TestTransientHintPrinted(t *testing.T) {
	ios, _, stdout, stderr := iostreams.Test()
	printError(ios, ios.ColorScheme(), nil, &flaps.FlapsError{OriginalError: errors.New("upstream unavailable"), ResponseStatusCode: 503})

	assert.Empty(t, stdout.String())
	assert.True(t, strings.HasPrefix(stderr.String(), "Error: upstream unavailable\nFly.io returned 503 Service Unavailable."), stderr.String())
}
