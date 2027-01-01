package mpg

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	fly "github.com/superfly/fly-go"
)

const (
	clusterWakingMessage = "The cluster is waking up. Please retry shortly."
	// FlapsError drops the public API's Retry-After header. Match its
	// five-second wake interval when no delay is available.
	defaultCreateUserDelay   = 5 * time.Second
	maxCreateUserAttempts    = 3
	maxCreateUserRetryWindow = 30 * time.Second
)

type clusterWakingError struct {
	*createUserErr
	retryAfter string
}

// V2CreateUserError classifies a response from the v2 fallback endpoint.
func V2CreateUserError(clusterID string, status int, body []byte, retryAfter string) error {
	return v2CreateUserError(clusterID, status, body, retryAfter, nil)
}

func v2CreateUserError(clusterID string, status int, body []byte, retryAfter string, cause error) error {
	// Only the waking response guarantees the request did not reach the
	// database. The API sends it as a 409, or as a 503 when the resume
	// request fails. Other 503s can carry the same Retry-After header.
	var payload struct {
		Error string `json:"error"`
	}
	waking := (status == http.StatusConflict || status == http.StatusServiceUnavailable) &&
		json.Unmarshal(body, &payload) == nil && payload.Error == clusterWakingMessage
	err := &createUserErr{
		msg: createUserErrorMessage(clusterID, status, body, userMayExist(status) && !waking),
		err: cause,
	}
	if waking {
		return &clusterWakingError{createUserErr: err, retryAfter: retryAfter}
	}

	return err
}

// RetryCreateV2User is for the older API, whose responses have a Retry-After
// header. It retries only the API's explicit waking-up response, a 409 or 503
// carrying clusterWakingMessage.
// Each attempt disables the shared HTTP client's automatic retries because
// an ambiguous response may mean that the user has already been created.
func RetryCreateV2User[T any](ctx context.Context, create func(context.Context) (T, error)) (T, error) {
	ctx = fly.WithoutHTTPRetries(ctx)
	retryUntil := time.Now().Add(maxCreateUserRetryWindow)
	for attempt := 1; ; attempt++ {
		result, err := create(ctx)
		var waking *clusterWakingError
		if attempt == maxCreateUserAttempts || !errors.As(err, &waking) {
			return result, err
		}

		delay := defaultCreateUserDelay
		if waking.retryAfter != "" {
			// The endpoint sends delta-seconds. If they exceed the retry
			// budget, return the API error instead of retrying early.
			seconds, parseErr := strconv.ParseUint(waking.retryAfter, 10, 64)
			if parseErr != nil || seconds > uint64(maxCreateUserRetryWindow/time.Second) {
				return result, err
			}
			delay = time.Duration(seconds) * time.Second
		}
		if delay > time.Until(retryUntil) {
			return result, err
		}

		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return result, ctxErr
		}
		if time.Now().After(retryUntil) {
			return result, err
		}
	}
}
