package pages

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/flyctl/internal/config"
	"github.com/superfly/flyctl/internal/flag/flagctx"
	"github.com/superfly/flyctl/internal/flypages"
	"github.com/superfly/flyctl/internal/prompt"
	"github.com/superfly/flyctl/iostreams"
)

// fakeAPI serves canned responses by "METHOD /path" and records requests.
type fakeAPI struct {
	mu       sync.Mutex
	routes   map[string]string
	requests []string
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := r.Method + " " + r.URL.Path
	f.mu.Lock()
	f.requests = append(f.requests, key)
	body, ok := f.routes[key]
	f.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"error":"site not found"}`)

		return
	}
	io.WriteString(w, body)
}

// testRun runs cmd's run function with args against routes.
func testRun(t *testing.T, cmd *cobra.Command, fn func(context.Context) error, jsonOut bool, routes map[string]string, args ...string) (stdout, stderr string, api *fakeAPI, err error) {
	t.Helper()
	api = &fakeAPI{routes: routes}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	client, cerr := flypages.New(context.Background(), flypages.Options{BaseURL: srv.URL, Authorization: "Bearer t"})
	require.NoError(t, cerr)

	ios, _, out, errOut := iostreams.Test()
	ctx := iostreams.NewContext(context.Background(), ios)
	ctx = config.NewContext(ctx, &config.Config{JSONOutput: jsonOut})
	require.NoError(t, cmd.Flags().Parse(args))
	ctx = flagctx.NewContext(ctx, cmd.Flags())
	ctx = withClient(ctx, client)

	err = fn(ctx)

	return out.String(), errOut.String(), api, err
}

const twoSites = `{"sites":[
 {"id":"s1","name":"blog","subdomain":"blog","default_url":"https://blog.pages.dev","current_deployment_id":"d2"},
 {"id":"s2","name":"docs","subdomain":"docs-x","default_url":"https://docs-x.pages.dev","suspended":true}]}`

func TestSitesList(t *testing.T) {
	out, _, _, err := testRun(t, newSitesList(), runSitesList, false, map[string]string{"GET /v1/sites": twoSites})
	require.NoError(t, err)
	assert.Contains(t, out, "blog")
	assert.Contains(t, out, "https://docs-x.pages.dev")
	assert.Contains(t, out, "suspended")

	out, _, _, err = testRun(t, newSitesList(), runSitesList, true, map[string]string{"GET /v1/sites": twoSites})
	require.NoError(t, err)
	var sites []flypages.Site
	require.NoError(t, json.Unmarshal([]byte(out), &sites))
	assert.Len(t, sites, 2)
	assert.Equal(t, "docs-x", sites[1].Subdomain)
}

func TestSitesListEmpty(t *testing.T) {
	for _, tc := range []struct {
		json bool
		want string
	}{{true, "[]\n"}, {false, "No sites yet. Deploy one with: cd my-site && fly pages deploy\n"}} {
		out, _, _, err := testRun(t, newSitesList(), runSitesList, tc.json, map[string]string{"GET /v1/sites": `{"sites":[]}`})
		require.NoError(t, err)
		assert.Equal(t, tc.want, out)
	}
}

func TestRollbackPicksPreviousDeployment(t *testing.T) {
	routes := map[string]string{
		"GET /v1/sites":              twoSites,
		"GET /v1/sites/s1":           `{"site":{"id":"s1","name":"blog","current_deployment_id":"d2"},"deployments":[{"id":"d2"},{"id":"d1"}]}`,
		"POST /v1/sites/s1/rollback": `{"deployment":{"id":"d1"},"url":"https://blog.pages.dev"}`,
	}
	out, _, api, err := testRun(t, newRollback(), runRollback, false, routes, "--name", "blog")
	require.NoError(t, err)
	assert.Contains(t, out, "rolled back to d1, live at https://blog.pages.dev")
	assert.Equal(t, []string{"GET /v1/sites", "GET /v1/sites/s1", "POST /v1/sites/s1/rollback"}, api.requests)
}

func TestSiteNotFound(t *testing.T) {
	_, _, _, err := testRun(t, newSitesShow(), runSitesShow, false, map[string]string{"GET /v1/sites": twoSites}, "--name", "nope")
	require.Error(t, err)
	assert.True(t, flypages.IsCode(err, flypages.CodeSiteNotFound))
}

func TestDomainsRemoveNeedsYes(t *testing.T) {
	routes := map[string]string{
		"GET /v1/sites":                    twoSites,
		"GET /v1/sites/s1/domains":         `{"domains":[{"id":"dom1","hostname":"www.example.com","cert_status":"active"}]}`,
		"DELETE /v1/sites/s1/domains/dom1": `{"deleted":true}`,
	}
	_, _, api, err := testRun(t, newDomainsRemove(), runDomainsRemove, false, routes, "www.example.com", "--name", "blog")
	require.Error(t, err)
	assert.True(t, prompt.IsNonInteractive(err))
	assert.NotContains(t, api.requests, "DELETE /v1/sites/s1/domains/dom1")

	out, _, api, err := testRun(t, newDomainsRemove(), runDomainsRemove, false, routes, "WWW.example.com", "--name", "blog", "--yes")
	require.NoError(t, err)
	assert.Contains(t, out, "www.example.com removed from blog")
	assert.Contains(t, api.requests, "DELETE /v1/sites/s1/domains/dom1")
}

func TestOrgRequiredIsExplained(t *testing.T) {
	err := explain(&flypages.Error{Status: 400, Code: flypages.CodeOrgRequired, Message: "pass an org", Orgs: []string{"acme", "personal"}})
	assert.True(t, prompt.IsNonInteractive(err))
	assert.Contains(t, err.Error(), "pass --org (one of acme, personal)")
}

func TestDeployCommand(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "public"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "public", "index.html"), []byte("hi"), 0o644))
	t.Chdir(dir)

	routes := map[string]string{
		"POST /v1/deploy/plan":        `{"created":true,"site":{"id":"s1"},"missing":[],"reused":1,"total":1,"commit":"/v1/deploy/commit?name=blog","upload":"/v1/deploy/archive?name=blog"}`,
		"POST /v1/deploy/commit":      `{"created":true,"site":{"id":"s1"},"deploy":{"id":"j1","status":"queued","poll":"/v1/sites/s1/deploys/j1"}}`,
		"GET /v1/sites/s1/deploys/j1": `{"id":"j1","status":"active","url":"https://blog.pages.dev","rules":{"count":0}}`,
	}
	out, stderr, api, err := testRun(t, newDeploy(), runDeploy, true, routes, "--name", "blog")
	require.NoError(t, err)
	var res flypages.DeployResult
	require.NoError(t, json.Unmarshal([]byte(out), &res), "stdout is only the JSON result")
	assert.Equal(t, "https://blog.pages.dev", res.URL)
	assert.True(t, res.Created)
	assert.Contains(t, stderr, `Deploying "blog" (1 file from public)`)
	assert.Equal(t, []string{"POST /v1/deploy/plan", "POST /v1/deploy/commit", "GET /v1/sites/s1/deploys/j1"}, api.requests)

	out, _, _, err = testRun(t, newDeploy(), runDeploy, false, routes, "--name", "blog")
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(out, "created, live at https://blog.pages.dev\n"), out)
}

func TestRulesCheckInvalidExitsNonZero(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "_rules")
	require.NoError(t, os.WriteFile(file, []byte("bogus\n"), 0o644))
	routes := map[string]string{
		"POST /v1/rules/check": `{"valid":false,"count":0,"errors":[{"file":"_rules","line":1,"reason":"unknown action"}],"rules":[]}`,
	}
	out, stderr, _, err := testRun(t, newRulesCheck(), runRulesCheck, false, routes, file)
	require.Error(t, err)
	assert.Equal(t, file+":1: unknown action\n", out)
	assert.Contains(t, stderr, "1 error")
}
