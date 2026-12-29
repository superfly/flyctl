package cmdv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flyerr"
	mpgv2 "github.com/superfly/flyctl/internal/uiex/mpg/v2"
)

// apiAnswer builds the error fly-go returns for an API answer: the status,
// the body, and the body's "error" text as the message.
func apiAnswer(status int, body string) *flaps.FlapsError {
	var answer struct {
		Error string `json:"error"`
	}
	if json.Unmarshal([]byte(body), &answer) != nil || answer.Error == "" {
		answer.Error = strings.ToLower(http.StatusText(status))
	}

	return &flaps.FlapsError{
		ResponseStatusCode: status,
		ResponseBody:       []byte(body),
		OriginalError:      errors.New(answer.Error),
	}
}

const (
	wakingBody   = `{"status":"cluster_waking","error":"The cluster is waking up. Please retry shortly."}`
	wakingNotice = "Cluster mpg-123 is paused and waking up, waiting for it...\n"
)

func TestWhileWaking(t *testing.T) {
	for _, tt := range []struct {
		name      string
		answers   []error // one per call; the calls after them succeed
		cancelled bool
		wantCalls int
		wantErr   error
		wantOut   string
	}{
		{name: "wakes up", answers: []error{apiAnswer(409, wakingBody), apiAnswer(409, wakingBody)}, wantCalls: 3, wantOut: wakingNotice},
		{name: "503 form", answers: []error{apiAnswer(503, wakingBody)}, wantCalls: 2, wantOut: wakingNotice},
		{name: "paused for good", answers: []error{apiAnswer(409, `{"error":"The cluster is paused."}`)}, wantCalls: 1, wantErr: errors.New("The cluster is paused.")},
		{name: "another 409", answers: []error{apiAnswer(409, `{"error":"Role already exists"}`)}, wantCalls: 1, wantErr: errors.New("Role already exists")},
		{name: "cancelled", answers: []error{apiAnswer(409, wakingBody)}, cancelled: true, wantCalls: 1, wantErr: context.Canceled, wantOut: wakingNotice},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, stdout, stderr := usersTestContext(t, false)
			// A long wait, so a slow machine doesn't end it early. A call
			// that succeeds never waits for it.
			ctx = mpgv2.WithWakeWait(ctx, mpgv2.WakeWait{Timeout: time.Minute, Interval: time.Millisecond})
			if tt.cancelled {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}

			calls := 0
			result, err := whileWaking(ctx, "mpg-123", func(context.Context) (string, error) {
				calls++
				if calls <= len(tt.answers) {
					return "", tt.answers[calls-1]
				}

				return "ok", nil
			})

			require.Equal(t, tt.wantCalls, calls)
			switch {
			case tt.wantErr == nil:
				require.NoError(t, err)
				require.Equal(t, "ok", result)
			case tt.cancelled:
				require.ErrorIs(t, err, tt.wantErr)
			default:
				require.EqualError(t, err, tt.wantErr.Error())
			}
			require.Equal(t, tt.wantOut, stderr.String())
			require.Empty(t, stdout.String())
		})
	}
}

// A cluster that never wakes gets the API's own error after the wait.
func TestWhileWakingGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, _, stderr := usersTestContext(t, false)
		ctx = mpgv2.WithWakeWait(ctx, mpgv2.WakeWait{Timeout: 45 * time.Second, Interval: 5 * time.Second})
		waking := apiAnswer(409, wakingBody)

		calls := 0
		start := time.Now()
		_, err := whileWaking(ctx, "mpg-123", func(context.Context) (string, error) {
			calls++

			return "", waking
		})

		require.Same(t, waking, err)
		require.Equal(t, 45*time.Second, time.Since(start))
		require.Equal(t, 10, calls)
		require.Equal(t, wakingNotice, stderr.String())
	})
}

func TestAPICallError(t *testing.T) {
	const what = "failed to create role analytics in cluster mpg-123"
	const unavailable = `{"error":"Customer roles are not available on this cluster yet","status":"maintenance_required"}`

	for _, tt := range []struct {
		name     string
		err      error
		write    bool
		want     string
		wantHint string
	}{
		{name: "nil"},
		{name: "not an API answer", err: errors.New("connection reset"), write: true, want: what + ": connection reset"},
		{name: "no route", err: apiAnswer(404, "404 page not found"), write: true, want: what + ": the Machines API doesn't offer this yet"},
		{name: "not updated yet, write", err: apiAnswer(422, unavailable), write: true, want: what + ": Customer roles are not available on this cluster yet", wantHint: "Nothing was changed."},
		{name: "not updated yet, read", err: apiAnswer(422, unavailable), want: what + ": Customer roles are not available on this cluster yet"},
		{name: "cluster not found", err: apiAnswer(404, `{"error":"Cluster not found"}`), write: true, want: what + ": the cluster was not found, or your token doesn't have access to do this"},
		{name: "cluster deleted", err: apiAnswer(410, `{"error":"This cluster has been deleted"}`), write: true, want: "cluster mpg-123 has been deleted"},
		{name: "another 404", err: apiAnswer(404, `{"error":"role \"x\" does not exist"}`), write: true, want: what + `: role "x" does not exist`},
		{name: "another refusal", err: apiAnswer(400, `{"error":"a role can't be a member of itself"}`), write: true, want: what + ": a role can't be a member of itself"},
		// fly-go puts its own words around the API's error.
		{name: "wrapped answer", err: fmt.Errorf("failed to create Managed Postgres role: %w", apiAnswer(409, `{"error":"Role already exists"}`)), write: true, want: what + ": Role already exists"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := apiCallError(what, "mpg-123", tt.write, tt.err)
			if tt.want == "" {
				require.NoError(t, err)

				return
			}
			require.EqualError(t, err, tt.want)
			require.Equal(t, tt.wantHint, flyerr.GetErrorSuggestion(err))

			var answer *flaps.FlapsError
			if errors.As(tt.err, &answer) {
				var got *flaps.FlapsError
				require.ErrorAs(t, err, &got)
				require.Same(t, answer, got)
			} else {
				require.ErrorIs(t, err, tt.err)
			}
		})
	}
}

func TestUseLegacyAPI(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "no route", err: apiAnswer(404, ""), want: true},
		{name: "unknown cluster", err: apiAnswer(404, `{"error":"Cluster not found"}`), want: true},
		{name: "unknown user", err: apiAnswer(404, `{"error":"User not found"}`)},
		{name: "server error", err: apiAnswer(500, "")},
		{name: "not an API answer", err: errors.New("connection reset")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, useLegacyAPI(tt.err))
		})
	}
}
