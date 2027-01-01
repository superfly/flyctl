package launchdarkly

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/launchdarkly/go-sdk-common/v3/ldcontext"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// serveFlags points evalURL at a server returning the given status and flags,
// and records the context each request evaluated.
func serveFlags(t *testing.T, status int, flags map[string]FeatureFlag) *[]ldcontext.Context {
	t.Helper()

	var seen []ldcontext.Context

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, b64, ok := strings.Cut(r.URL.Path, "/contexts/")
		if !ok {
			t.Errorf("unexpected path %q", r.URL.Path)
			http.NotFound(w, r)

			return
		}

		raw, err := base64.URLEncoding.DecodeString(b64)
		if err != nil {
			t.Errorf("decoding context: %v", err)
		}

		var ldc ldcontext.Context
		if err := json.Unmarshal(raw, &ldc); err != nil {
			t.Errorf("parsing context: %v", err)
		}
		seen = append(seen, ldc)

		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(flags)
	}))
	t.Cleanup(srv.Close)

	prev := evalURL
	evalURL = srv.URL + "/sdk/evalx"
	t.Cleanup(func() { evalURL = prev })

	return &seen
}

func TestWireGuardTokenModeEnabled(t *testing.T) {
	cases := map[string]struct {
		flags map[string]FeatureFlag
		want  bool
	}{
		"on":       {flags: map[string]FeatureFlag{WireGuardTokenModeFlag: {Value: true}}, want: true},
		"off":      {flags: map[string]FeatureFlag{WireGuardTokenModeFlag: {Value: false}}, want: false},
		"unset":    {flags: map[string]FeatureFlag{"something-else": {Value: true}}, want: false},
		"mistyped": {flags: map[string]FeatureFlag{WireGuardTokenModeFlag: {Value: "yes"}}, want: false},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			serveFlags(t, http.StatusOK, tc.flags)

			c := NewOrgClient(7)

			if c.WireGuardTokenModeEnabled() {
				t.Error("flag on before any Refresh")
			}

			if err := c.Refresh(context.Background()); err != nil {
				t.Fatalf("Refresh: %v", err)
			}

			if got := c.WireGuardTokenModeEnabled(); got != tc.want {
				t.Errorf("WireGuardTokenModeEnabled() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestNewContextUnknownUserKeepsSharedKey(t *testing.T) {
	ldc, err := newContext(UserInfo{OrganizationID: "17"})
	if err != nil {
		t.Fatal(err)
	}

	user := ldc.IndividualContextByKind(ldcontext.Kind("user"))
	if got := user.Key(); got != "flyctl" {
		t.Errorf("unknown user key = %q, want flyctl", got)
	}

	org := ldc.IndividualContextByKind(ldcontext.Kind("organization"))
	if got := org.GetValue("id").IntValue(); got != 17 {
		t.Errorf("org id = %d, want 17", got)
	}
}

func TestRefreshKeepsLastFlagsOnHTTPError(t *testing.T) {
	c := NewOrgClient(7)
	serveFlags(t, http.StatusOK, map[string]FeatureFlag{WireGuardTokenModeFlag: {Value: true}})
	if err := c.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !c.WireGuardTokenModeEnabled() {
		t.Fatal("flag off after initial refresh")
	}

	serveFlags(t, http.StatusServiceUnavailable, map[string]FeatureFlag{})
	if err := c.Refresh(t.Context()); err == nil {
		t.Error("Refresh succeeded on HTTP 503")
	}
	if !c.WireGuardTokenModeEnabled() {
		t.Error("failed refresh cleared the flag")
	}

	serveFlags(t, http.StatusOK, map[string]FeatureFlag{})
	if err := c.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c.WireGuardTokenModeEnabled() {
		t.Error("successful refresh with no flags kept the old flag")
	}
}

func TestRefreshFailureKeepsDefaults(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	prev := evalURL
	evalURL = srv.URL
	t.Cleanup(func() { evalURL = prev })

	c := NewOrgClient(1)
	if err := c.Refresh(context.Background()); err == nil {
		t.Error("Refresh succeeded against a failing server")
	}

	if c.WireGuardTokenModeEnabled() {
		t.Error("flag on after a failed Refresh")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestNewClientPolling(t *testing.T) {
	cases := map[string]struct {
		failFirst bool
		startup   int32 // fetches before the first 30 second wait
	}{
		"waits after a successful fetch": {startup: 1},
		"retries a failed fetch at once": {failFirst: true, startup: 2},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var fetches atomic.Int32

				prev := http.DefaultClient.Transport
				http.DefaultClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
					if fetches.Add(1) == 1 && tc.failFirst {
						return nil, errors.New("connection refused")
					}

					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
				})
				t.Cleanup(func() { http.DefaultClient.Transport = prev })

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				if _, err := NewClient(ctx, UserInfo{OrganizationID: "17"}); err != nil {
					t.Fatal(err)
				}

				synctest.Wait()
				if got := fetches.Load(); got != tc.startup {
					t.Errorf("fetches at startup = %d, want %d", got, tc.startup)
				}

				time.Sleep(30 * time.Second)
				synctest.Wait()
				if got := fetches.Load(); got != tc.startup+1 {
					t.Errorf("fetches after 30s = %d, want %d", got, tc.startup+1)
				}

				cancel()
				time.Sleep(time.Minute)
				if got := fetches.Load(); got != tc.startup+1 {
					t.Errorf("fetches after cancellation = %d, want %d", got, tc.startup+1)
				}
			})
		})
	}
}

// Ensure fetches are traced until one works, and the polls after it are not.
func TestMonitorTracing(t *testing.T) {
	cases := map[string]struct {
		fails func(fetch int32) bool
		want  int // update_feature_flags spans
	}{
		"every fetch works":          {fails: func(int32) bool { return false }, want: 1},
		"first fetch fails":          {fails: func(n int32) bool { return n == 1 }, want: 2},
		"first two fetches fail":     {fails: func(n int32) bool { return n <= 2 }, want: 3},
		"only the first fetch works": {fails: func(n int32) bool { return n > 1 }, want: 1},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			recorder := tracetest.NewSpanRecorder()
			prevProvider := otel.GetTracerProvider()
			otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
			t.Cleanup(func() { otel.SetTracerProvider(prevProvider) })

			synctest.Test(t, func(t *testing.T) {
				var fetches atomic.Int32

				prev := http.DefaultClient.Transport
				http.DefaultClient.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
					if tc.fails(fetches.Add(1)) {
						return nil, errors.New("connection refused")
					}

					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
				})
				t.Cleanup(func() { http.DefaultClient.Transport = prev })

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				if _, err := NewClient(ctx, UserInfo{OrganizationID: "17"}); err != nil {
					t.Fatal(err)
				}

				time.Sleep(5 * time.Minute)
				synctest.Wait()
				if got := fetches.Load(); got < 10 {
					t.Errorf("fetches in 5 minutes = %d, want at least 10", got)
				}

				var spans int
				for _, span := range recorder.Ended() {
					if span.Name() == "update_feature_flags" {
						spans++
					}
				}
				if spans != tc.want {
					t.Errorf("update_feature_flags spans = %d, want %d", spans, tc.want)
				}
			})
		})
	}
}
