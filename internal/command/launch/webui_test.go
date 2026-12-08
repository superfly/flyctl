package launch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	fly "github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/internal/command/launch/plan"
	"github.com/superfly/flyctl/internal/flapsutil"
	"github.com/superfly/flyctl/internal/logger"
	"github.com/superfly/flyctl/internal/mock"
	"github.com/superfly/flyctl/internal/uiex"
	"github.com/superfly/flyctl/iostreams"
)

// cliSessionServer answers session polls with status, the way the API answers
// 404 until someone confirms the launch page.
func cliSessionServer(t *testing.T, status int, body string) {
	t.Helper()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(ts.Close)

	fly.SetBaseURL(ts.URL)
	t.Cleanup(func() { fly.SetBaseURL("") })
}

func TestWaitForCLISessionReportsWhyTheWaitEnded(t *testing.T) {
	cliSessionServer(t, http.StatusNotFound, "")
	log := logger.New(io.Discard, logger.Error, false)

	t.Run("deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		_, err := waitForCLISession(ctx, log, io.Discard, "sess1")

		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected the deadline, got %v", err)
		}
	})

	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(50*time.Millisecond, cancel)

		_, err := waitForCLISession(ctx, log, io.Discard, "sess1")

		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected the cancellation, got %v", err)
		}
	})

	t.Run("already ended", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := waitForCLISession(ctx, log, io.Discard, "sess1")

		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected the cancellation, got %v", err)
		}
	})
}

func TestWaitForCLISessionReturnsConfirmedSession(t *testing.T) {
	cliSessionServer(t, http.StatusOK, `{"id":"sess1","metadata":{"name":"my-app"}}`)

	session, err := waitForCLISession(context.Background(), logger.New(io.Discard, logger.Error, false), io.Discard, "sess1")

	if err != nil {
		t.Fatal(err)
	}
	if session.ID != "sess1" || session.Metadata["name"] != "my-app" {
		t.Fatalf("unexpected session: %+v", session)
	}
}

// TestWebUIManagedPostgresPlan checks that a launch edited in the web UI
// without a plan doesn't fall back to Basic, which Free organizations can't use.
func TestWebUIManagedPostgresPlan(t *testing.T) {
	freeOrgPlans := func(context.Context, string) ([]flaps.ManagedPostgresPlan, error) {
		return []flaps.ManagedPostgresPlan{{Plan: "dev-256"}}, nil
	}
	oldPlan := &plan.LaunchPlan{
		OrgSlug:  "free-org",
		Postgres: plan.PostgresPlan{ManagedPostgres: &plan.ManagedPostgresPlan{Plan: "dev-256"}},
	}
	org := &uiex.Organization{RawSlug: "free-org", InternalNumericID: 1}

	tests := []struct {
		name     string
		oldPlan  *plan.LaunchPlan
		orgSlug  string
		formPlan string
		plans    func(context.Context, string) ([]flaps.ManagedPostgresPlan, error)
		want     string
		wantErr  bool
	}{
		{name: "form plan wins", oldPlan: oldPlan, orgSlug: "free-org", formPlan: "starter", want: "starter"},
		{name: "same organization keeps the earlier plan", oldPlan: oldPlan, orgSlug: "free-org", want: "dev-256"},
		{name: "changed organization gets its default", oldPlan: &plan.LaunchPlan{OrgSlug: "paid-org"}, orgSlug: "free-org", plans: freeOrgPlans, want: "dev-256"},
		{name: "no earlier Managed Postgres plan gets the default", oldPlan: &plan.LaunchPlan{OrgSlug: "free-org"}, orgSlug: "free-org", plans: freeOrgPlans, want: "dev-256"},
		{name: "failed lookup falls back to Basic", oldPlan: &plan.LaunchPlan{}, orgSlug: "free-org", plans: func(context.Context, string) ([]flaps.ManagedPostgresPlan, error) {
			return nil, errors.New("lookup failed")
		}, want: "basic"},
		{name: "no plans fails", oldPlan: &plan.LaunchPlan{}, orgSlug: "free-org", plans: func(context.Context, string) ([]flaps.ManagedPostgresPlan, error) {
			return []flaps.ManagedPostgresPlan{}, nil
		}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := iostreams.NewContext(context.Background(), iostreams.System())
			ctx = flapsutil.NewContextWithClient(ctx, &mock.FlapsClient{ListManagedPostgresPlansFunc: tt.plans})

			got, err := webUIManagedPostgresPlan(ctx, org, tt.oldPlan, tt.orgSlug, tt.formPlan)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("plan = %q, want %q", got, tt.want)
			}
		})
	}
}
