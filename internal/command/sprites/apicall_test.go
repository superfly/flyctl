package sprites

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sprites "github.com/superfly/sprites-go"
)

// withBackend answers a request for a sprite's details as the API does for a
// sprite on backend, and passes every other request to next.
func withBackend(backend string, next http.HandlerFunc) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		rest, ok := strings.CutPrefix(r.URL.Path, "/v1/sprites/")
		if r.Method == http.MethodGet && ok && rest != "" && !strings.Contains(rest, "/") {
			writeJSONResponse(w, map[string]any{"name": rest, "backend": backend})
			return
		}

		next(w, r)
	}
}

func TestAPICallTimesOutWaitingForAReplyButStreamsDoNot(t *testing.T) {
	original := apiClient
	apiClient = &http.Client{Transport: apiTransport(50 * time.Millisecond)}
	t.Cleanup(func() { apiClient = original })

	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		writeJSONResponse(w, map[string]any{"ok": true})
	})

	resp, err := testSession(api).apiCall(context.Background(), http.MethodGet, "/v1/sprites/dev", nil)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorContains(t, err, "timeout awaiting response headers")

	resp, err = testSession(api).apiStream(context.Background(), http.MethodGet, "/v1/sprites/dev/logs", nil)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
}

func TestAPICallReadsNestedErrors(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Fly-Request-Id", "req-1")
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusBadRequest)
		writeJSONResponse(w, map[string]any{"error": map[string]any{"code": "invalid_keep_awake_duration", "message": "at most an hour"}})
	})

	resp, err := testSession(api).apiCall(context.Background(), http.MethodPost, "/v1/sprites/dev/keep-awake", map[string]any{"duration_ms": 1})
	if resp != nil {
		_ = resp.Body.Close()
	}

	var apiErr *sprites.APIError
	require.True(t, errors.As(err, &apiErr), "got %v", err)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	assert.Equal(t, "invalid_keep_awake_duration", apiErr.ErrorCode)
	assert.Equal(t, "at most an hour", apiErr.Message)
	assert.Equal(t, "req-1", apiErr.RequestID)
	assert.Equal(t, 7, apiErr.RetryAfterHeader, "the rate-limit headers survive for explainLimit")
	assert.JSONEq(t, `{"duration_ms":1}`, api.bodies[0])
}

func TestAPICallReadsFlatErrors(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		writeJSONResponse(w, map[string]any{"error": "sprite not found"})
	})

	resp, err := testSession(api).apiCall(context.Background(), http.MethodGet, "/v1/sprites/gone", nil)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.ErrorContains(t, err, "sprite not found")
	assert.Equal(t, []string{""}, api.bodies, "a request without a body sends none")
}

func TestAPICallNamesTheRuleAtFault(t *testing.T) {
	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		writeJSONResponse(w, map[string]any{"error": "unknown_policy_key", "rule": 0, "key": "ports"})
	})

	resp, err := testSession(api).apiCall(context.Background(), http.MethodPost, "/v1/sprites/dev/policy/network", map[string]any{"rules": []any{}})
	if resp != nil {
		_ = resp.Body.Close()
	}

	var apiErr *sprites.APIError
	require.True(t, errors.As(err, &apiErr), "got %v", err)
	assert.Equal(t, "unknown_policy_key", apiErr.ErrorCode)
	assert.EqualError(t, err, `unknown_policy_key (rules[0], key "ports")`)
}

func TestRequireSprites2(t *testing.T) {
	for _, tc := range []struct {
		backend string
		wantErr string
	}{
		{"sprites_2", ""},
		{"", ""},
		{"sprites_1", "stop is not available for sprite dev, which runs on Sprites 1"},
	} {
		api := newFakeAPI(t, withBackend(tc.backend, func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}))

		err := testSession(api).requireSprites2(context.Background(), "dev", "stop")
		if tc.wantErr == "" {
			require.NoError(t, err, tc.backend)
		} else {
			require.EqualError(t, err, tc.wantErr)
		}

		assert.Equal(t, []string{"GET /v1/sprites/dev"}, api.requests)
	}
}
