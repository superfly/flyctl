package sprites

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/superfly/flyctl/internal/flyerr"
)

// destroyReplies accepts a destroy, then answers each look at the sprite with
// the next of looks, and says the sprite is not found once they run out.
func destroyReplies(looks []http.HandlerFunc) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case len(looks) > 0:
			look := looks[0]
			looks = looks[1:]
			look(w, r)
		default:
			notFound(w, "sprite")
		}
	}
}

// statusReply answers with a sprite that has the given status.
func statusReply(status string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeJSONResponse(w, map[string]any{"name": "dev", "status": status})
	}
}

// errorReply answers with the given error status.
func errorReply(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		jsonReply(w, code, map[string]string{"error": "nope", "message": "nope"})
	}
}

// fastDestroy makes destroy --wait check on the sprite often, and give up after wait.
func fastDestroy(t *testing.T, wait time.Duration) {
	t.Helper()

	oldWait, oldInterval := destroyWait, destroyPollInterval
	destroyWait, destroyPollInterval = wait, time.Millisecond

	t.Cleanup(func() { destroyWait, destroyPollInterval = oldWait, oldInterval })
}

func TestDestroyWaitWaitsUntilTheSpriteIsGone(t *testing.T) {
	fastDestroy(t, 10*time.Second)

	for _, tc := range []struct {
		name  string
		looks []http.HandlerFunc
		gets  int
		waits bool
	}{
		{"gone at once", nil, 1, false},
		{"deleting", []http.HandlerFunc{statusReply("deleting"), statusReply("deleting")}, 3, true},
		{"failed checks", []http.HandlerFunc{errorReply(429), errorReply(500), errorReply(503)}, 4, false},
		{"name used again", []http.HandlerFunc{statusReply("deleting"), statusReply("running"), statusReply("running")}, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPI(t, destroyReplies(tc.looks))

			e := newEnv(t, newDestroy(), "--yes", "--wait", "--json", "dev")
			require.NoError(t, runDestroy(e.ctx, testSession(api)))

			assert.Len(t, api.requests, 1+tc.gets)
			assert.JSONEq(t, `{"sprite":"dev","destroyed":true}`, e.out.String())

			if tc.waits {
				assert.Equal(t, "Sprite dev is being deleted; waiting for it to finish...\n", e.errOut.String())
			} else {
				assert.Empty(t, e.errOut.String())
			}
		})
	}
}

func TestDestroyWaitFailsWhenTheSpriteStays(t *testing.T) {
	fastDestroy(t, 50*time.Millisecond)

	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		statusReply("deleting")(w, r)
	})

	e := newEnv(t, newDestroy(), "--yes", "--wait")
	require.NoError(t, writeSpriteFile(e.workDir, "acme", "dev"))

	err := runDestroy(e.ctx, testSession(api))
	require.ErrorContains(t, err, "not seen to finish within 50ms")
	assert.Contains(t, flyerr.GetErrorSuggestion(err), "'fly sprites info dev --org acme'")
	assert.NotContains(t, e.out.String(), "destroyed")

	// The delete was accepted, so the directory no longer has a sprite.
	assert.NoFileExists(t, filepath.Join(e.workDir, ".sprite"))
}

func TestDestroyWaitSaysWhyChecksFailedWhenTimeRunsOut(t *testing.T) {
	fastDestroy(t, 50*time.Millisecond)

	api := newFakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		errorReply(http.StatusInternalServerError)(w, r)
	})

	e := newEnv(t, newDestroy(), "--yes", "--wait", "dev")
	err := runDestroy(e.ctx, testSession(api))
	require.ErrorContains(t, err, "not seen to finish within 50ms; the last check failed:")
	assert.Greater(t, len(api.requests), 2, "a server error is tried again")
}

func TestDestroyWaitStopsOnAFailureThatWontPass(t *testing.T) {
	fastDestroy(t, 10*time.Second)

	api := newFakeAPI(t, destroyReplies([]http.HandlerFunc{func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("not json"))
	}}))

	e := newEnv(t, newDestroy(), "--yes", "--wait", "dev")
	require.ErrorContains(t, runDestroy(e.ctx, testSession(api)), "could not check that it is gone")
	assert.Len(t, api.requests, 2, "an unreadable answer is not tried again")
}

func TestDestroyWaitWithATokenThatCannotReadTheSprite(t *testing.T) {
	api := newFakeAPI(t, destroyReplies([]http.HandlerFunc{errorReply(http.StatusForbidden)}))

	e := newEnv(t, newDestroy(), "--yes", "--wait", "dev")
	require.ErrorContains(t, runDestroy(e.ctx, testSession(api)), "could not check that it is gone")
	assert.Len(t, api.requests, 2, "a refusal is not tried again")
}

func TestDestroyInterruptedWhileWaiting(t *testing.T) {
	fastDestroy(t, 10*time.Second)

	e := newEnv(t, newDestroy(), "--yes", "--wait", "dev")
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()

	api := newFakeAPI(t, destroyReplies([]http.HandlerFunc{func(w http.ResponseWriter, r *http.Request) {
		statusReply("deleting")(w, r)
		cancel()
	}}))

	require.ErrorIs(t, runDestroy(ctx, testSession(api)), context.Canceled)
	assert.NotContains(t, e.out.String(), "destroyed")
}
