package sentry

import (
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flyerr"
	"golang.org/x/crypto/ssh"
)

// planLimitPrefixes are how flaps starts a refusal when a Machine is over the
// $1 trial's or the Free plan's limit on Machine count, size or performance
// Machines. The rest of the message tells the user how to raise the limit.
// Volume size and region refusals are worded differently and still reported.
var planLimitPrefixes = []string{
	"The Free plan is limited to ",
	"Performance Machines aren't included in the Free plan.",
	"Your $1 Fly.io trial is limited to ",
	"Your $1 Fly.io trial can't launch performance Machines.",
}

// machineLimitMessage is how flaps says an organization is at its Machine
// limit. flaps gives the refusal no status code of its own.
const machineLimitMessage = "reached its machine limit"

// The API gives this refusal no separate error code. Match only the two
// complete suggestions it returns when a region is closed to new resources.
var deprecatedRegionRefusal = regexp.MustCompile("^Region [a-z]{3} is deprecated and cannot have new resources provisioned\\. " +
	"(Please consider using an alternate region such as [a-z]{3}|Please use an alternative region \\(see `fly platform regions`\\)\\.)$")

// ignore reports whether err is an expected outcome that should not be sent
// to Sentry.
func ignore(err error) bool {
	if err == nil {
		return true
	}

	// Walk the wrappers one at a time rather than with errors.As, which also
	// looks inside a combined error and would let one expected part speak for
	// the rest.
	for e := err; e != nil; e = errors.Unwrap(e) {
		if _, ok := e.(interface{ ExpectedOutcome() }); ok {
			return true
		}

		// A remote command exiting non-zero is its result, not a client bug.
		// ExitMissingError is still reported: a channel closing without an
		// exit status usually means the tunnel, agent or hallpass dropped it.
		if _, ok := e.(*ssh.ExitError); ok {
			return true
		}

		// An account state flaps already explains to the user. Matched on
		// the flaps error itself, so the phrase turning up in some other
		// error's text does not drop that error.
		if fe, ok := e.(*flaps.FlapsError); ok {
			// A nil *FlapsError stored in an error can't be unwrapped any
			// further without panicking. Report it.
			if fe == nil {
				return false
			}

			if fe.ResponseStatusCode < 500 && isAccountLimit(fe.Error()) {
				return true
			}
			if fe.ResponseStatusCode == http.StatusBadRequest && deprecatedRegionRefusal.MatchString(fe.Error()) {
				return true
			}
		}

		if parts := multi(e); parts != nil {
			return ignoreAll(parts)
		}
	}

	// Only reached for a plain chain. A cancellation inside a combined error
	// is judged as one part of it: deploy pools cancel their siblings when one
	// machine fails, and those cancellations must not hide that failure.
	//
	// This also covers Ctrl-C and SIGTERM: the cause signal.NotifyContext
	// cancels with ("interrupt signal received") reports itself as
	// context.Canceled.
	return flyerr.IsCancelledError(err)
}

// isAccountLimit reports whether msg, the text of a flaps error, refuses a
// request because of the organization's plan or Machine limit.
func isAccountLimit(msg string) bool {
	for _, prefix := range planLimitPrefixes {
		if strings.HasPrefix(msg, prefix) {
			return true
		}
	}

	return strings.Contains(msg, machineLimitMessage)
}

// ignoreAll reports whether a combined error (errors.Join, multierror) is
// noise. Every part must be: one crashing machine must not hide a real
// failure on another. Step labels don't count either way, and a combined
// error with nothing but labels is reported.
func ignoreAll(parts []error) bool {
	noise := false

	for _, p := range parts {
		if p == nil || isStepLabel(p) {
			continue
		}

		if !ignore(p) {
			return false
		}

		noise = true
	}

	return noise
}

// isStepLabel reports whether err is itself a step label. An error that only
// wraps one is a failure in its own right.
func isStepLabel(err error) bool {
	_, ok := err.(interface{ StepLabel() })

	return ok
}

func multi(err error) []error {
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		return e.Unwrap()
	case interface{ WrappedErrors() []error }:
		return e.WrappedErrors()
	}

	return nil
}
