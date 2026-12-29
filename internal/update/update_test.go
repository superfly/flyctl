package update

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/superfly/flyctl/iostreams"
)

func TestRelaunchCanceledDuringDelay(t *testing.T) {
	// Prevent a regression from recursively launching the test binary.
	args := os.Args
	t.Cleanup(func() { os.Args = args })
	os.Args = []string{filepath.Join(t.TempDir(), "missing-flyctl")}
	ios, _, _, _ := iostreams.Test()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(iostreams.NewContext(t.Context(), ios))
		defer cancel()
		time.AfterFunc(60*time.Millisecond, cancel)
		start := time.Now()
		assert.ErrorIs(t, Relaunch(ctx, true), context.Canceled)
		assert.Equal(t, 60*time.Millisecond, time.Since(start))
	})
}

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
