package sentry

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/AlecAivazis/survey/v2/terminal"
	getsentry "github.com/getsentry/sentry-go"
	"github.com/hashicorp/go-multierror"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/flyerr"
	"golang.org/x/crypto/ssh"
)

var machineLimit = &flaps.FlapsError{OriginalError: errors.New("Your organization has reached its machine limit. Please contact billing@fly.io"), ResponseStatusCode: 422}

const deprecatedRegionMessage = "Region ord is deprecated and cannot have new resources provisioned. Please consider using an alternate region such as iad"

var deprecatedRegion = &flaps.FlapsError{OriginalError: errors.New(deprecatedRegionMessage), ResponseStatusCode: 400}

const freePlanLimitMessage = "The Free plan is limited to 3 Machines. Upgrade your organization's plan to raise the limit: https://fly.io/change-plan/acme/pay-as-you-go-plan"

func planLimit(message string) error {
	return &flaps.FlapsError{OriginalError: errors.New(message), ResponseStatusCode: 422}
}

var stepLabel = flyerr.StepLabel(errors.New("could not get all green machines to be healthy"))

func TestIgnore(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"cancelled", fmt.Errorf("deploy: %w", context.Canceled), true},
		{"ctrl-c at a prompt", terminal.InterruptErr, true},
		{"wrapped ctrl-c at a prompt", fmt.Errorf("selecting VM: %w", terminal.InterruptErr), true},
		{"interrupt text from elsewhere is reported", errors.New("interrupt"), false},
		{"ctrl-c at a prompt joined with a real error", errors.Join(terminal.InterruptErr, errors.New("flaps 500")), false},
		{"machine limit", fmt.Errorf("could not launch machine: %w", machineLimit), true},
		{"free plan machine limit", fmt.Errorf("failed to launch VM: %w", planLimit(freePlanLimitMessage)), true},
		{"free plan performance machines", planLimit("Performance Machines aren't included in the Free plan. Upgrade your organization's plan to use them: https://fly.io/change-plan/acme/pay-as-you-go-plan"), true},
		{"trial machine limit", planLimit("Your $1 Fly.io trial is limited to 3 Machines. Add a credit card and upgrade your plan to raise the limit: https://fly.io/dashboard/acme/billing"), true},
		{"trial cpu limit", planLimit("Your $1 Fly.io trial is limited to 2 CPU cores per Machine. Add a credit card to raise the limit: https://fly.io/dashboard/acme/billing"), true},
		{"trial memory limit", planLimit("Your $1 Fly.io trial is limited to 2048 MB of memory per Machine. Add a credit card to raise the limit: https://fly.io/dashboard/acme/billing"), true},
		{"trial performance machines", planLimit("Your $1 Fly.io trial can't launch performance Machines. Add a credit card to use them: https://fly.io/dashboard/acme/billing"), true},
		{"plan limit text outside a flaps error is reported", errors.New(freePlanLimitMessage), false},
		{"plan limit text in a flaps 500 is reported", &flaps.FlapsError{OriginalError: errors.New(freePlanLimitMessage), ResponseStatusCode: 500}, false},
		{"plan limit text inside another flaps error is reported", planLimit("lookup failed: " + freePlanLimitMessage), false},
		{"missing billing information is still reported", planLimit("We require your billing information, please add it at https://fly.io/dashboard/acme/billing"), false},
		{"deprecated region with alternative", fmt.Errorf("launch: %w", deprecatedRegion), true},
		{"deprecated region without alternative", &flaps.FlapsError{OriginalError: errors.New("Region lax is deprecated and cannot have new resources provisioned. Please use an alternative region (see `fly platform regions`)."), ResponseStatusCode: 400}, true},
		{"deprecated region text outside the API", errors.New(deprecatedRegionMessage), false},
		{"deprecated region text in a server error", &flaps.FlapsError{OriginalError: deprecatedRegion.OriginalError, ResponseStatusCode: 500}, false},
		{"other placement refusal", &flaps.FlapsError{OriginalError: errors.New("Region ord has insufficient capacity"), ResponseStatusCode: 400}, false},
		{"extra failure detail", &flaps.FlapsError{OriginalError: errors.New(deprecatedRegionMessage + ": lookup failed"), ResponseStatusCode: 400}, false},
		{"machine limit text outside a flaps error is reported", errors.New("builder failed: Your organization has reached its machine limit"), false},
		{"machine limit text in a flaps 500 is reported", &flaps.FlapsError{OriginalError: errors.New("panic handling: reached its machine limit"), ResponseStatusCode: 500}, false},
		{"overdue invoices text without the mark is reported", errors.New("failed to create release (status 403): Your account has overdue invoices."), false},
		{"signal text without a cancellation is reported", errors.New("remote: fatal: interrupt signal received by worker"), false},
		{"forced ssh close, marked at the source", fmt.Errorf("ssh shell: %w", flyerr.Expected(errors.New("session forcibly closed; the remote process may still be running (hangup signal received)"))), true},
		{"remote exit status", fmt.Errorf("ssh shell: %w", &ssh.ExitError{}), true},
		{"not authorized is still reported", errors.New("failed to run create_wg_peers: Not authorized to manage this organization::feature."), false},
		{"marked expected", fmt.Errorf("smoke checks for d89 failed: %w", flyerr.Expected(errors.New("the app appears to be crashing"))), true},
		{"expected text without the mark is reported", errors.New("the app appears to be crashing"), false},
		{"missing exit status is reported", fmt.Errorf("ssh shell: %w", &ssh.ExitMissingError{}), false},
		{"joined noise", errors.Join(context.Canceled, flyerr.Expected(errors.New("the app appears to be crashing"))), true},
		{"joined with a real error", errors.Join(flyerr.Expected(errors.New("the app appears to be crashing")), errors.New("flaps 500")), false},
		{"wrapped multierror with a real error", fmt.Errorf("deploy: %w", multierror.Append(nil, flyerr.Expected(errors.New("the app appears to be crashing")), errors.New("nil pointer dereference"))), false},
		{"wrapped multierror of noise", fmt.Errorf("deploy: %w", multierror.Append(nil, flyerr.Expected(errors.New("the app appears to be crashing")), context.Canceled)), true},
		// Blue-green joins each step's error with a label naming the step.
		{"abort joined with a step label", errors.Join(flyerr.Expected(errors.New("deployment aborted by user")), stepLabel), true},
		{"crash joined with a step label", errors.Join(flyerr.Expected(errors.New("the app appears to be crashing")), stepLabel), true},
		{"real error joined with a step label", errors.Join(errors.New("flaps 500"), stepLabel), false},
		{"step label alone is reported", stepLabel, false},
		{"an error wrapping a step label is a failure of its own", errors.Join(flyerr.Expected(errors.New("the app appears to be crashing")), fmt.Errorf("rollback: %w", stepLabel)), false},
		{"typed-nil flaps error does not panic", flyerr.WithSuggestion((*flaps.FlapsError)(nil), "try again"), false},
		{"joined step labels alone are reported", errors.Join(stepLabel, stepLabel), false},
		{"cancellation joined with a step label", errors.Join(context.Canceled, stepLabel), true},
		// A pool that cancels its siblings on the first failure joins that
		// failure with their cancellations.
		{"cancelled siblings do not hide the failure", fmt.Errorf("deploy: %w", errors.Join(errors.New("flaps 500"), context.Canceled, context.Canceled)), false},
		// A mark outside a combined error covers all of it.
		{"marked expected around a join", flyerr.Expected(errors.Join(errors.New("a"), errors.New("b"))), true},
		{"expected part does not speak for a join", fmt.Errorf("deploy: %w", errors.Join(flyerr.Expected(errors.New("the app appears to be crashing")), errors.New("flaps 500"))), false},
		{"nil pointer", errors.New("runtime error: invalid memory address or nil pointer dereference"), false},
		{"api timeout", errors.New(`Error contacting Fly.io API when probing "personal": timed out (context deadline exceeded)`), false},
		{"handshake", errors.New("error connecting to SSH server: ssh: handshake failed: EOF"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, ignore(tc.err))
		})
	}
}

// The app-info helpers report only the FlapsError inside an error. Filtering
// that narrowed error again dropped events whose other parts were real.
func TestAppInfoHelpersFilterTheWholeErrorOnce(t *testing.T) {
	var sent []string
	client, err := getsentry.NewClient(getsentry.ClientOptions{BeforeSend: func(event *getsentry.Event, _ *getsentry.EventHint) *getsentry.Event {
		var text []string
		for _, e := range event.Exception {
			text = append(text, e.Value)
		}
		sent = append(sent, strings.Join(text, " | "))

		return nil
	}})
	require.NoError(t, err)
	hub := getsentry.CurrentHub()
	previous := hub.Client()
	hub.BindClient(client)
	t.Cleanup(func() { hub.BindClient(previous) })

	limit := &flaps.FlapsError{OriginalError: errors.New("Your organization has reached its machine limit"), ResponseStatusCode: 422}
	internal := &flaps.FlapsError{OriginalError: errors.New("internal error"), ResponseStatusCode: 500}

	for _, tc := range []struct {
		name string
		err  error
		want string // text the one event must carry; "" for no event
	}{
		{"machine limit alone", fmt.Errorf("launch: %w", limit), ""},
		{"plan limit alone", fmt.Errorf("launch: %w", planLimit(freePlanLimitMessage)), ""},
		{"plan limit before a flaps 500", errors.Join(planLimit(freePlanLimitMessage), internal), "internal error"},
		{"deprecated region alone", deprecatedRegion, ""},
		{"deprecated region before a server error", errors.Join(deprecatedRegion, internal), "internal error"},
		{"machine limit beside a real failure", errors.Join(errors.New("nil pointer dereference"), limit), "nil pointer dereference"},
		{"machine limit before a flaps 500", errors.Join(limit, internal), "internal error"},
		{"a real flaps error is still reported on its own", fmt.Errorf("launch: %w", internal), "internal error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, report := range []func(){
				func() { CaptureExceptionWithFlapsAppInfo(context.Background(), tc.err, "test", &flaps.App{}) },
				func() {
					CaptureExceptionWithAppInfo(context.Background(), tc.err, "test", &fly.AppCompact{Organization: &fly.OrganizationBasic{}})
				},
			} {
				sent = nil
				report()

				if tc.want == "" {
					require.Empty(t, sent)

					continue
				}
				require.Len(t, sent, 1)
				require.Contains(t, sent[0], tc.want)
			}
		})
	}
}
