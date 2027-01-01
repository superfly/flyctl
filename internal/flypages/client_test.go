package flypages

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestClient(t *testing.T, h http.Handler) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := New(context.Background(), Options{BaseURL: srv.URL, Authorization: "Bearer tok", Org: "my-org"})
	require.NoError(t, err)

	return c
}

func TestRequestsCarryAuthAndOrg(t *testing.T) {
	c := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer tok", r.Header.Get("Authorization"))
		assert.Equal(t, "my-org", r.Header.Get("Fly-Org"))
		assert.NotEmpty(t, r.Header.Get("User-Agent"))
		assert.Equal(t, "/v1/sites", r.URL.Path)
		io.WriteString(w, `{"sites":[{"id":"s1","name":"blog","subdomain":"blog-x","default_url":"https://blog-x.example"}]}`)
	}))

	site, err := c.FindSite(context.Background(), "blog-x")
	require.NoError(t, err)
	assert.Equal(t, "s1", site.ID)

	_, err = c.FindSite(context.Background(), "nope")
	assert.True(t, IsCode(err, CodeSiteNotFound), "got %v", err)
}

func TestParseError(t *testing.T) {
	for _, tc := range []struct {
		name, body       string
		status           int
		code, msg, wants string
	}{
		{"error_code", `{"error":"this token can act for several orgs","error_code":"org_required","orgs":["a","b"]}`, 400, "org_required", "this token can act for several orgs", "(org_required)"},
		{"rules code", `{"error":"bad ip","code":"invalid_ip"}`, 422, "invalid_ip", "bad ip", "bad ip (invalid_ip)"},
		{"code in error", `{"error":"backend_not_found"}`, 404, "backend_not_found", "", "backend_not_found"},
		{"code and message", `{"error":"app_has_no_flycast","message":"no flycast IP","fix":"fly ips allocate-v6 --private"}`, 422, "app_has_no_flycast", "no flycast IP", "fly ips allocate-v6"},
		{"message only", `{"error":"site not found"}`, 404, "not_found", "site not found", "site not found"},
		{"not json", `<html>oops</html>`, 502, "", "", "<html>oops</html>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := parseError(tc.status, []byte(tc.body))
			assert.Equal(t, tc.code, e.Code)
			assert.Equal(t, tc.msg, e.Message)
			assert.Contains(t, e.Error(), tc.wants)
		})
	}

	e := parseError(400, []byte(`{"error":"x","error_code":"org_required","orgs":["a","b"]}`))
	assert.Equal(t, []string{"a", "b"}, e.Orgs)
}

func TestViolationsError(t *testing.T) {
	e := parseError(422, []byte(`{"error":"too big","violations":[{"path":"a.mp4","size":10485760,"limit":5242880,"reason":"media","type":"video/mp4"}],"limits_doc":"https://x/limits"}`))
	assert.Contains(t, e.Error(), "a.mp4  video/mp4, 10.0 MiB (media limit 5.0 MiB)")
	assert.Contains(t, e.Error(), "Limits: https://x/limits")
}

// fakeAPI is a Fly Pages API and object store that records what it's sent.
type fakeAPI struct {
	t       *testing.T
	srv     *httptest.Server
	missing []string
	direct  map[string]bool // paths that get presigned URLs
	noPlan  bool

	mu       sync.Mutex
	calls    []string
	puts     map[string][]byte
	archive  map[string][]byte
	manifest []File
	polls    int
}

func newFakeAPI(t *testing.T) *fakeAPI {
	f := &fakeAPI{t: t, puts: map[string][]byte{}, direct: map[string]bool{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)

	return f
}

func (f *fakeAPI) record(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, s)
}

func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	t := f.t
	switch {
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/storage/"):
		assert.Empty(t, r.Header.Get("Authorization"), "storage must not get the API token")
		assert.NotEmpty(t, r.Header.Get("x-amz-checksum-sha256"))
		assert.Empty(t, r.TransferEncoding, "uploads must not be chunked")
		b, _ := io.ReadAll(r.Body)
		assert.Equal(t, r.ContentLength, int64(len(b)))
		f.mu.Lock()
		f.puts[strings.TrimPrefix(r.URL.Path, "/storage/")] = b
		f.mu.Unlock()
		f.record("PUT " + strings.TrimPrefix(r.URL.Path, "/storage/"))

		return
	}

	f.record(r.Method + " " + r.URL.Path)
	assert.Equal(t, "Bearer tok", r.Header.Get("Authorization"))

	switch r.URL.Path {
	case "/v1/deploy/plan":
		if f.noPlan {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"errors":{"detail":"Not Found"}}`)

			return
		}
		assert.Equal(t, "blog", r.URL.Query().Get("name"))
		var in struct {
			Files         []File `json:"files"`
			UploadHeaders bool   `json:"upload_headers"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&in))
		assert.True(t, in.UploadHeaders)
		var uploads []UploadTarget
		for _, p := range f.missing {
			if f.direct[p] {
				var sum string
				for _, fl := range in.Files {
					if fl.Path == p {
						sum = fl.Sha256
					}
				}
				uploads = append(uploads, UploadTarget{Path: p, Sha256: sum, URL: f.srv.URL + "/storage/" + p,
					Headers: map[string]string{"x-amz-checksum-sha256": "abc", "Content-Length": "999"}})
			}
		}
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"created": true, "site": map[string]string{"id": "s1"},
			"missing": f.missing, "reused": len(in.Files) - len(f.missing), "total": len(in.Files),
			"uploads": uploads, "limits": map[string]int64{"max_file_bytes": 1 << 20},
			"commit": "/v1/deploy/commit?name=blog", "upload": "/v1/deploy/archive?name=blog",
		}))
	case "/v1/deploy/commit":
		var in struct {
			Files []File `json:"files"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&in))
		f.manifest = in.Files
		w.WriteHeader(http.StatusAccepted)
		io.WriteString(w, `{"created":true,"site":{"id":"s1"},"deploy":{"id":"j1","status":"queued","poll":"/v1/sites/s1/deploys/j1"}}`)
	case "/v1/deploy/archive", "/v1/deploy":
		assert.Equal(t, "application/gzip", r.Header.Get("Content-Type"))
		f.archive = readTarGz(t, r.Body)
		w.WriteHeader(http.StatusAccepted)
		io.WriteString(w, `{"created":false,"site":{"id":"s1"},"deploy":{"id":"j1","status":"queued","poll":"/v1/sites/s1/deploys/j1"}}`)
	case "/v1/sites/s1/deploys/j1":
		f.polls++
		if f.polls < 2 {
			io.WriteString(w, `{"id":"j1","status":"running"}`)

			return
		}
		io.WriteString(w, `{"id":"j1","status":"active","url":"https://blog.example","rules":{"count":2,"errors":[]},"warnings":["near the bandwidth limit"]}`)
	default:
		t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusTeapot)
	}
}

func readTarGz(t *testing.T, r io.Reader) map[string][]byte {
	gz, err := gzip.NewReader(r)
	require.NoError(t, err)
	tr := tar.NewReader(gz)
	out := map[string][]byte{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		require.NoError(t, err)
		b, _ := io.ReadAll(tr)
		out[h.Name] = b
	}
}

func writeSite(t *testing.T, files map[string]string) string {
	dir := t.TempDir()
	for p, content := range files {
		full := filepath.Join(dir, p)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
	}

	return dir
}

func deployFake(t *testing.T, api *fakeAPI, dir string) (*DeployResult, []DeployEvent) {
	t.Helper()
	c, err := New(context.Background(), Options{BaseURL: api.srv.URL, Authorization: "Bearer tok"})
	require.NoError(t, err)
	files, err := WalkFiles(dir)
	require.NoError(t, err)
	var mu sync.Mutex
	var events []DeployEvent
	res, err := c.Deploy(context.Background(), dir, files, DeployOptions{Name: "blog", Progress: func(e DeployEvent) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}})
	require.NoError(t, err)

	return res, events
}

func shortPoll(t *testing.T) {
	old, oldThreshold := pollInterval, directThreshold
	pollInterval, directThreshold = time.Millisecond, 4
	t.Cleanup(func() { pollInterval, directThreshold = old, oldThreshold })
}

func TestDeployDirectThenCommit(t *testing.T) {
	shortPoll(t)
	api := newFakeAPI(t)
	api.missing = []string{"big.bin"}
	api.direct["big.bin"] = true
	dir := writeSite(t, map[string]string{"index.html": "<h1>hi</h1>", "big.bin": "0123456789", ".git/HEAD": "x"})

	res, events := deployFake(t, api, dir)

	assert.Equal(t, []string{
		"POST /v1/deploy/plan", "PUT big.bin", "POST /v1/deploy/commit",
		"GET /v1/sites/s1/deploys/j1", "GET /v1/sites/s1/deploys/j1",
	}, api.calls)
	assert.Equal(t, "0123456789", string(api.puts["big.bin"]))
	paths := []string{}
	for _, f := range api.manifest {
		paths = append(paths, f.Path)
	}
	sort.Strings(paths)
	assert.Equal(t, []string{"big.bin", "index.html"}, paths, ".git is skipped")

	assert.Equal(t, "https://blog.example", res.URL)
	assert.True(t, res.Created)
	assert.Equal(t, "s1", res.SiteID)
	assert.Equal(t, 2, res.RulesCount)
	assert.Equal(t, []string{"near the bandwidth limit"}, res.Warnings)

	var sawBytes bool
	for _, e := range events {
		if e.Phase == "upload" && e.Bytes == 10 {
			sawBytes = true
		}
	}
	assert.True(t, sawBytes, "upload progress reaches the file's size")
}

func TestDeployRelaysSmallFiles(t *testing.T) {
	shortPoll(t)
	api := newFakeAPI(t)
	api.missing = []string{"a.txt", "big.bin"}
	api.direct["big.bin"] = true
	api.direct["a.txt"] = true // small, so relayed even with a URL
	dir := writeSite(t, map[string]string{"a.txt": "a", "big.bin": "0123456789", "same.txt": "unchanged"})

	_, _ = deployFake(t, api, dir)

	assert.Equal(t, []string{
		"POST /v1/deploy/plan", "PUT big.bin", "POST /v1/deploy/archive",
		"GET /v1/sites/s1/deploys/j1", "GET /v1/sites/s1/deploys/j1",
	}, api.calls)
	assert.Contains(t, api.archive, ".fpmanifest.json")
	assert.Equal(t, "a", string(api.archive["a.txt"]))
	assert.NotContains(t, api.archive, "big.bin", "uploaded directly")
	assert.NotContains(t, api.archive, "same.txt", "reused")
}

func TestDeployFallsBackToTarball(t *testing.T) {
	shortPoll(t)
	api := newFakeAPI(t)
	api.noPlan = true
	dir := writeSite(t, map[string]string{"index.html": "hi", "css/site.css": "body{}"})

	res, _ := deployFake(t, api, dir)

	assert.Equal(t, []string{"POST /v1/deploy/plan", "POST /v1/deploy", "GET /v1/sites/s1/deploys/j1", "GET /v1/sites/s1/deploys/j1"}, api.calls)
	assert.Equal(t, "body{}", string(api.archive["css/site.css"]))
	assert.NotContains(t, api.archive, ".fpmanifest.json")
	assert.Equal(t, "https://blog.example", res.URL)
}

func TestDeployChecksLimitsBeforeUploading(t *testing.T) {
	shortPoll(t)
	api := newFakeAPI(t)
	dir := writeSite(t, map[string]string{"huge.bin": strings.Repeat("x", 2<<20)})
	c, err := New(context.Background(), Options{BaseURL: api.srv.URL, Authorization: "Bearer tok"})
	require.NoError(t, err)
	files, err := WalkFiles(dir)
	require.NoError(t, err)

	_, err = c.Deploy(context.Background(), dir, files, DeployOptions{Name: "blog"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "huge.bin  2.0 MiB (limit 1.0 MiB)")
	assert.Equal(t, []string{"POST /v1/deploy/plan"}, api.calls)
}

func TestDeployFailure(t *testing.T) {
	shortPoll(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/deploy/plan":
			io.WriteString(w, `{"missing":[],"total":1,"reused":1,"commit":"/v1/deploy/commit?name=x","upload":"/v1/deploy/archive?name=x"}`)
		case "/v1/deploy/commit":
			io.WriteString(w, `{"site":{"id":"s1"},"deploy":{"id":"j1","poll":"/v1/sites/s1/deploys/j1"}}`)
		default:
			io.WriteString(w, `{"id":"j1","status":"failed","error":"_rules line 3: bad action","error_code":"rules_invalid"}`)
		}
	}))
	defer srv.Close()
	c, err := New(context.Background(), Options{BaseURL: srv.URL})
	require.NoError(t, err)
	dir := writeSite(t, map[string]string{"index.html": "hi"})
	files, _ := WalkFiles(dir)

	_, err = c.Deploy(context.Background(), dir, files, DeployOptions{Name: "x"})
	require.Error(t, err)
	assert.True(t, IsCode(err, "rules_invalid"))
	assert.Contains(t, err.Error(), "bad action")
}

func TestTarGzSkipsJunk(t *testing.T) {
	dir := writeSite(t, map[string]string{"a.html": "a", "node_modules/x.js": "x", "sub/b.html": "b"})
	b, err := TarGz(dir)
	require.NoError(t, err)
	got := readTarGz(t, bytes.NewReader(b))
	assert.Len(t, got, 2)
	assert.Equal(t, "b", string(got["sub/b.html"]))
}
