package uiex

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/flyerr"
)

// Overdue invoices are an account state the API explains to the user, so the
// refusal is marked expected and kept out of Sentry. Other refusals are not.
func TestCreateReleaseMarksOverdueInvoicesExpected(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		expected bool
	}{
		{"overdue invoices", http.StatusForbidden, "Your account has overdue invoices. Please update your payment information: https://fly.io/dashboard/example/billing", true},
		{"another 403", http.StatusForbidden, "Not authorized to deploy this app.", false},
		{"overdue invoices text in a 500", http.StatusInternalServerError, "error while checking for overdue invoices", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, client := newLaunchChecksTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})

			_, err := client.CreateRelease(ctx, CreateReleaseRequest{})
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.body)
			require.Equal(t, tc.expected, flyerr.IsExpected(err))
		})
	}
}

func TestReleaseConfig(t *testing.T) {
	for _, tc := range []struct {
		data            string
		knownNonCompose bool
	}{
		{`{"app":"legacy","build":{}}`, true},
		{`{"app":"legacy","build":{"compose":{}}}`, false},
		{`{"app":"reconstructed"}`, false},
		{`{}`, false},
		{`null`, false},
		{`"unrecognized"`, false},
		{`{"app":"sample","build":{"flyctl_compose_project_image":"invalid"}}`, false},
	} {
		var release Release
		require.NoError(t, json.Unmarshal([]byte(`{"image_ref":"web","config":`+tc.data+`}`), &release))
		require.Equal(t, "web", release.ImageRef)
		require.Nil(t, release.Config.Build.ComposeProjectImage)
		require.Equal(t, tc.knownNonCompose, release.Config.NonCompose)
	}
}

func TestComposeReleaseHistory(t *testing.T) {
	ctx, client := newLaunchChecksTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RequestURI() {
		case "/api/v1/apps/sample/releases?limit=1":
			_, _ = w.Write([]byte(`{"releases":[{"id":"attempt","status":"failed","config":{"build":{"flyctl_compose_project_image":false}}}]}`))
		case "/api/v1/apps/sample/releases/current":
			_, _ = w.Write([]byte(`{"id":"good","status":"complete","config":{"build":{"flyctl_compose_project_image":true}}}`))
		case "/api/v1/apps/new/releases/current":
			http.NotFound(w, r)
		default:
			t.Errorf("unexpected release lookup %s", r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	latest, err := client.ListReleases(ctx, "sample", 1)
	require.NoError(t, err)
	require.Len(t, latest, 1)
	require.Equal(t, "attempt", latest[0].ID)
	require.Equal(t, new(false), latest[0].Config.Build.ComposeProjectImage)
	current, err := client.GetCurrentRelease(ctx, "sample")
	require.NoError(t, err)
	require.NotNil(t, current)
	require.Equal(t, "good", current.ID)
	require.Equal(t, new(true), current.Config.Build.ComposeProjectImage)
	current, err = client.GetCurrentRelease(ctx, "new")
	require.NoError(t, err)
	require.Nil(t, current)
}
