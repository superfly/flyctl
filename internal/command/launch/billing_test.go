package launch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/command/launch/plan"
	"github.com/superfly/flyctl/internal/flyerr"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/iostreams"
	"github.com/superfly/flyctl/scanner"
)

func TestTrialAddOnAdvice(t *testing.T) {
	const both = "Tigris object storage and Upstash Redis"
	for _, tc := range []struct {
		name, step string
		args       []string
		status     uiex.BillingStatus
		want       string
		inferred   bool
	}{
		{"both", "", nil, uiex.BillingStatusTrialActive, both, true},
		{"yes", "", []string{"--yes"}, uiex.BillingStatusTrialActive, both, true},
		{"current", "", nil, uiex.BillingStatusCurrent, "", false},
		{"local only", "", []string{"--no-create-app"}, uiex.BillingStatusTrialActive, "", false},
		{"manifest", "", []string{"--from-manifest", "plan.json"}, uiex.BillingStatusTrialActive, both, false},
		{"create only", "create", nil, uiex.BillingStatusTrialActive, "", false},
		{"bucket only", "tigris", nil, uiex.BillingStatusTrialActive, "Tigris object storage", false},
		{"redis only", "redis", nil, uiex.BillingStatusTrialActive, "Upstash Redis", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newManifestEnv()
			env.org.BillingStatus = tc.status
			ctx, _, stderr := env.launchContext(t, t.TempDir(), tc.args...)
			ctx = context.WithValue(ctx, plan.PlanStepKey, tc.step)
			p := &plan.LaunchPlan{OrgSlug: env.org.Slug}
			p.ObjectStorage, p.Redis = plan.DefaultObjectStorage(p), plan.DefaultRedis(p)
			state := &launchState{LaunchManifest: LaunchManifest{Plan: p}, cache: map[string]any{}}
			if tc.step == "" {
				state.sourceInfo = &scanner.SourceInfo{DatabaseDesired: scanner.DatabaseKindSqlite}
			}
			require.NoError(t, state.warnTrialAddOns(ctx, nil))
			got := stderr.String()
			if tc.want == "" {
				require.Empty(t, got)
				return
			}
			require.Equal(t, 1, strings.Count(got, "https://fly.io/dashboard/personal/billing"))
			require.Contains(t, got, "On a trial, "+tc.want+" may require a payment method")
			require.Equal(t, tc.inferred, strings.Contains(got, "--no-object-storage"))
			require.Equal(t, tc.inferred, strings.Contains(got, "--no-redis"))
			require.Equal(t, tc.step == "", strings.Contains(got, "Litestream"))
			require.Equal(t, tc.step == "", strings.Contains(got, "app will already exist"))
		})
	}
}

func TestHeadlessLaunchBillingErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  uiex.BillingStatus
		message string
	}{
		{"trial ended", uiex.BillingStatusTrialEnded, "the trial for organization example-org has ended; a payment method is required to launch apps"},
		{"payment method missing", uiex.BillingStatusSourceRequired, "organization example-org needs a payment method to launch apps"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ios, _, stdout, stderr := iostreams.Test()
			ctx := iostreams.NewContext(context.Background(), ios)
			err := checkBillingStatus(ctx, &uiex.Organization{Slug: "example-org", BillingStatus: tc.status}, false)
			require.EqualError(t, err, tc.message)
			require.Equal(t, "Add one at https://fly.io/dashboard/example-org/billing, then run 'fly launch' again.", flyerr.GetErrorSuggestion(err))
			require.Empty(t, stdout.String(), "headless billing checks must not prompt or open a browser")
			require.Empty(t, stderr.String(), "the caller renders the returned error")
		})
	}
}

func TestInteractiveLaunchBillingPayment(t *testing.T) {
	for _, status := range []uiex.BillingStatus{uiex.BillingStatusTrialEnded, uiex.BillingStatusSourceRequired} {
		for _, answer := range []string{"decline", "accept", "cancel"} {
			t.Run(fmt.Sprintf("%s/%s", status, answer), func(t *testing.T) {
				// Keep the browser path deterministic and prevent opening a real browser.
				t.Setenv("PATH", t.TempDir())
				ios, _, stdout, stderr := iostreams.Test()
				ctx := iostreams.NewContext(context.Background(), ios)
				promptErr := errors.New("prompt canceled")
				calls := 0
				confirm := func(gotCtx context.Context, message string) (bool, error) {
					calls++
					require.Equal(t, ctx, gotCtx)
					require.Equal(t, "Would you like to do this now?", message)
					if answer == "cancel" {
						return false, promptErr
					}

					return answer == "accept", nil
				}
				err := checkBillingStatusWithConfirm(ctx, &uiex.Organization{Slug: "example-org", BillingStatus: status}, true, confirm)
				require.Equal(t, 1, calls)
				want := "organization example-org needs a payment method to launch apps"
				if status == uiex.BillingStatusTrialEnded {
					want = "the trial for organization example-org has ended; a payment method is required to launch apps"
				}
				prompt := "! You'll need to add a payment method in order to proceed."
				if status == uiex.BillingStatusTrialEnded {
					prompt = "! Your free trial has ended. You'll need to add a payment method in order to proceed."
				}
				require.Contains(t, stdout.String(), prompt)
				// The returned error carries the reason and the recovery step;
				// the prompt output must not repeat either.
				require.NotContains(t, stdout.String(), want)
				require.NotContains(t, stdout.String(), "'fly launch' again")
				if answer == "cancel" {
					require.ErrorIs(t, err, promptErr)
				} else {
					require.EqualError(t, err, want)
					require.Equal(t, "Add one at https://fly.io/dashboard/example-org/billing, then run 'fly launch' again.", flyerr.GetErrorSuggestion(err))
				}
				if answer == "accept" {
					require.Contains(t, stdout.String(), "Opening billing dashboard: https://fly.io/dashboard/example-org/billing")
					require.Contains(t, stderr.String(), "Please visit: https://fly.io/dashboard/example-org/billing")
				} else {
					require.NotContains(t, stdout.String(), "Opening billing dashboard")
					require.Empty(t, stderr.String())
				}
			})
		}
	}
}

func TestOverdueLaunchBillingRemainsAdvisory(t *testing.T) {
	for _, status := range []uiex.BillingStatus{uiex.BillingStatusPastDue, uiex.BillingStatusDelinquent} {
		for _, canPrompt := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/prompt=%t", status, canPrompt), func(t *testing.T) {
				ios, _, stdout, stderr := iostreams.Test()
				ctx := iostreams.NewContext(context.Background(), ios)
				err := checkBillingStatus(ctx, &uiex.Organization{Slug: "example-org", BillingStatus: status}, canPrompt)
				require.NoError(t, err, "billing status alone must not block API-permitted operations")
				require.Empty(t, stdout.String())
				require.Equal(t, "Warning: organization example-org has overdue invoices. Review billing and pay any outstanding invoices at https://fly.io/dashboard/example-org/billing/invoices. Some billable operations may be blocked until billing is resolved.\n", stderr.String())
			})
		}
	}
}

func TestHeadlessLaunchOtherBillingStatusesUnchanged(t *testing.T) {
	for _, status := range []uiex.BillingStatus{uiex.BillingStatusCurrent, uiex.BillingStatusTrialActive, uiex.BillingStatusSuspended, "FUTURE_STATUS"} {
		t.Run(string(status), func(t *testing.T) {
			ios, _, stdout, stderr := iostreams.Test()
			ctx := iostreams.NewContext(context.Background(), ios)
			require.NoError(t, checkBillingStatus(ctx, &uiex.Organization{Slug: "example-org", BillingStatus: status}, false))
			require.Empty(t, stdout.String())
			require.Empty(t, stderr.String())
		})
	}
}

func TestInteractiveLaunchKnownBillingStatuses(t *testing.T) {
	outOfCredit := "Warning: organization example-org is out of credit, so new Machines can't start. Review billing at https://fly.io/dashboard/example-org/billing.\n"
	for status, want := range map[uiex.BillingStatus]string{"CREDITS_EXHAUSTED": outOfCredit, "PREPAID_CREDITS_EXHAUSTED": outOfCredit, "SUSPENDED": "", "BILLING_SUSPENDED": "", "SPEND_LIMIT_REACHED": ""} {
		t.Run(string(status), func(t *testing.T) {
			ios, _, stdout, stderr := iostreams.Test()
			ctx := iostreams.NewContext(context.Background(), ios)
			require.NoError(t, checkBillingStatus(ctx, &uiex.Organization{Slug: "example-org", BillingStatus: status}, true))
			require.Empty(t, stdout.String())
			require.Equal(t, want, stderr.String())
		})
	}
}

func TestInteractiveLaunchUnknownBillingStatusWarns(t *testing.T) {
	ios, _, _, stderr := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), ios)
	require.NoError(t, checkBillingStatus(ctx, &uiex.Organization{Slug: "example-org", BillingStatus: "FUTURE_STATUS"}, true))
	require.Equal(t, "Warning: Unknown billing status: FUTURE_STATUS\n", stderr.String())
}
