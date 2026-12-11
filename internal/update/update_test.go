package update

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLatestReleaseRejectsErrorResponse(t *testing.T) {
	oldTransport := http.DefaultClient.Transport
	http.DefaultClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Status:     "503 Service Unavailable",
			Body:       io.NopCloser(strings.NewReader(`{"error":"unavailable"}`)),
			Request:    req,
		}, nil
	})
	t.Cleanup(func() {
		http.DefaultClient.Transport = oldTransport
	})

	release, err := LatestRelease(context.Background(), "stable")
	assert.Nil(t, release)
	assert.ErrorContains(t, err, "503 Service Unavailable")
}

func TestLatestHomebrewReleaseRejectsErrorResponse(t *testing.T) {
	oldTransport := http.DefaultClient.Transport
	http.DefaultClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Status:     "429 Too Many Requests",
			Body:       io.NopCloser(strings.NewReader(`{"versions":{"stable":""}}`)),
			Request:    req,
		}, nil
	})
	t.Cleanup(func() {
		http.DefaultClient.Transport = oldTransport
	})

	release, err := latestHomebrewRelease(context.Background(), "stable")
	assert.Nil(t, release)
	assert.ErrorContains(t, err, "429 Too Many Requests")
}
