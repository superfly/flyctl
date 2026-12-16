package statics

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/superfly/fly-go"
	"github.com/superfly/fly-go/flaps"
	"github.com/superfly/flyctl/gql"
	"github.com/superfly/flyctl/internal/appconfig"
	"github.com/superfly/flyctl/iostreams"
)

// fakeS3 is a minimal path-style S3 server which, like the real one, groups
// keys into common prefixes when a delimiter is given.
type fakeS3 struct {
	mu           sync.Mutex
	rejectKey    string
	unsafeWrite  bool
	pageSize     int
	failPage     bool
	injectKey    string
	dropWrites   bool
	beforeRead   func(http.ResponseWriter) bool
	beforeWrite  func()
	afterWrite   func(http.ResponseWriter, *http.Request)
	contentTypes map[string]string
	objects      map[string]string // "bucket/key" -> content
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	query := r.URL.Query()

	switch {
	case r.Method == http.MethodGet && query.Get("list-type") == "2":
		type object struct {
			Key, ETag string
			Size      int
		}
		type commonPrefix struct{ Prefix string }
		result := struct {
			XMLName               xml.Name `xml:"ListBucketResult"`
			Contents              []object
			IsTruncated           bool
			NextContinuationToken string
			CommonPrefixes        []commonPrefix
		}{}

		prefix, delimiter := query.Get("prefix"), query.Get("delimiter")
		seen := map[string]bool{}
		for path := range f.objects {
			k, ok := strings.CutPrefix(path, bucket+"/")
			if !ok || !strings.HasPrefix(k, prefix) {
				continue
			}
			if delimiter != "" {
				if head, _, found := strings.Cut(k[len(prefix):], delimiter); found {
					if p := prefix + head + delimiter; !seen[p] {
						seen[p] = true
						result.CommonPrefixes = append(result.CommonPrefixes, commonPrefix{p})
					}
					continue
				}
			}
			result.Contents = append(result.Contents, object{k, "etag", len(f.objects[path])})
		}
		slices.SortFunc(result.Contents, func(a, b object) int { return strings.Compare(a.Key, b.Key) })
		if token := query.Get("continuation-token"); token != "" {
			if f.failPage {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			result.Contents = slices.DeleteFunc(result.Contents, func(o object) bool { return o.Key <= token })
		}
		if f.pageSize > 0 && len(result.Contents) > f.pageSize {

			result.Contents = result.Contents[:f.pageSize]
			result.IsTruncated = true
			result.NextContinuationToken = result.Contents[f.pageSize-1].Key
		}
		_ = xml.NewEncoder(w).Encode(result)

	case r.Method == http.MethodGet:
		if f.beforeRead != nil && f.beforeRead(w) {
			return
		}
		if typ := f.contentTypes[bucket+"/"+key]; typ != "" {
			w.Header().Set("Content-Type", typ)
		}
		w.Header().Set("ETag", "etag")
		_, _ = io.WriteString(w, f.objects[bucket+"/"+key])

	case r.Method == http.MethodPut:
		if f.beforeWrite != nil {
			f.beforeWrite()
		}
		if r.Header.Get("If-None-Match") != "*" {
			f.unsafeWrite = true
		}
		if f.rejectKey == "*" || (f.rejectKey != "" && strings.HasSuffix(key, f.rejectKey)) {
			if f.injectKey != "" {
				f.objects[f.injectKey] = "other"
			}
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if _, ok := f.objects[bucket+"/"+key]; ok && r.Header.Get("If-None-Match") == "*" {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		// S3 rejects uploads of unknown length.
		if r.ContentLength < 0 {
			w.WriteHeader(http.StatusLengthRequired)
			return
		}
		content, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("ETag", "etag")
		if !f.dropWrites {
			f.objects[bucket+"/"+key] = string(content)
			f.contentTypes[bucket+"/"+key] = r.Header.Get("Content-Type")
			if f.afterWrite != nil {
				f.afterWrite(w, r)
			}
		}

	default:
		f.unsafeWrite = true
		w.WriteHeader(http.StatusNotImplemented)
	}
}

func (f *fakeS3) keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	keys := make([]string, 0, len(f.objects))
	for k := range f.objects {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	return keys
}

func newFakeS3(t *testing.T, objects map[string]string) (*fakeS3, *s3.Client) {
	fake := &fakeS3{objects: objects, contentTypes: map[string]string{}}
	// The SDK sees an HTTP endpoint behind the tokenizer proxy.
	server := httptest.NewServer(fake)
	t.Cleanup(func() { server.Close(); assert.False(t, fake.unsafeWrite) })

	client := s3.New(s3.Options{
		BaseEndpoint: new(server.URL),
		HTTPClient:   server.Client(),
		Region:       "auto",
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider("id", "secret", ""),
	})

	return fake, client
}

func moveContext(t *testing.T) context.Context {
	ios, _, _, _ := iostreams.Test()
	return iostreams.NewContext(t.Context(), ios)
}

func addon(name string) *gql.StaticsAddOn {
	return &gql.StaticsAddOn{Name: name, Options: map[string]any{"public": true}, Metadata: map[string]any{staticsMetaBucketName: name, staticsMetaTokenizedAuth: "fixture"}}
}

func TestTransferFilesCopiesNestedKeys(t *testing.T) {
	const live = "/fly-statics/app/3/0/"
	a, src := newFakeS3(t, map[string]string{
		"old" + live + "index.html":             "index",
		"old" + live + "assets/app.js":          "code",
		"old/fly-statics/app/3/1/other":         "unused slot",
		"old/fly-statics/app/3/00/file":         "other",
		"old/fly-statics/app/10/0/index.html":   "another version",
		"old/fly-statics/app2/3/0/file":         "neighbor",
		"old/private":                           "unrelated",
		"old/fly-statics/app/1/2/assets/app.js": "previous",
	})
	a.pageSize = 1
	b, dst := newFakeS3(t, map[string]string{"new" + live + "index.html": "untouched"})
	current := &fly.Static{GuestPath: live, TigrisBucket: "old"}
	previous := &fly.Static{GuestPath: "/fly-statics/app/1/2/", TigrisBucket: "old"}
	empty := &fly.Static{GuestPath: "/fly-statics/app/3/5/", TigrisBucket: "old"}
	duplicate := *current
	other := &fly.Static{GuestPath: live, TigrisBucket: "other"}
	machines := []*fly.Machine{{Config: &fly.MachineConfig{Statics: []*fly.Static{current, previous, other, &duplicate, empty}}}}
	copySlots := func(from, to string, source, target *s3.Client) {
		plan, err := PlanMove(addon(from), "app", machines)
		require.NoError(t, err)
		require.Len(t, plan.slots, 3)
		require.NoError(t, plan.copySlots(moveContext(t), source, &DeployerState{app: &flaps.App{Name: "app"}, s3: target, bucket: to, releaseVersion: 3}))
		require.Equal(t, *current, duplicate)
		require.Equal(t, to, current.TigrisBucket)
		require.Equal(t, to, empty.TigrisBucket)
		require.NotEqual(t, empty.GuestPath, current.GuestPath)
		require.Equal(t, "other", other.TigrisBucket)
		require.Equal(t, live, other.GuestPath)
	}
	copySlots("old", "new", src, dst)
	require.Equal(t, map[string]string{
		"new" + live + "index.html":                  "untouched",
		"new" + current.GuestPath + "assets/app.js":  "code",
		"new" + current.GuestPath + "index.html":     "index",
		"new" + previous.GuestPath + "assets/app.js": "previous",
	}, b.objects)
	first := current.GuestPath
	copySlots("new", "old", dst, src)
	require.NotEqual(t, first, current.GuestPath)
	require.Len(t, a.keys(), 11)
	require.Equal(t, "index", a.objects["old"+live+"index.html"])
	require.Equal(t, "code", a.objects["old"+current.GuestPath+"assets/app.js"])
	require.Len(t, b.keys(), 4)
}

func TestMovePlanRejectsAmbiguousStatics(t *testing.T) {
	st := &fly.Static{TigrisBucket: "old", GuestPath: "/fly-statics/app/1/0/"}
	machines := []*fly.Machine{{Config: &fly.MachineConfig{Statics: []*fly.Static{st}}}}
	bucket := addon("old")
	for _, options := range []any{nil, map[string]any{"public": false}, map[string]any{"public": true, "shadow_bucket": map[string]any{"name": "shadow"}}} {
		bucket.Options = options
		_, err := PlanMove(bucket, "app", machines)
		require.Error(t, err)
	}
	for _, path := range []string{"/", "/fly-statics/app/1/0", "/fly-statics/app/1/../", "/fly-statics/other/1/0/", "/fly-statics/app/1/0/assets/"} {
		st.GuestPath = path
		_, err := PlanMove(addon("old"), "app", machines)
		require.Error(t, err)
	}
	plan, err := PlanMove(addon("other"), "app", machines)
	require.NoError(t, err)
	require.Nil(t, plan)
}

func TestTransferFilesStopsOnFailure(t *testing.T) {
	for _, tc := range []struct {
		name             string
		reject, failPage bool
		want             string
	}{
		{"rejected upload", true, false, "PutObject"},
		{"second page", false, true, "ListObjectsV2"},
		{"all pages", false, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := map[string]string{}
			for i := range 61 {
				objects[fmt.Sprintf("old/fly-statics/app/1/0/%d.js", i)] = "body"
			}
			src, oldClient := newFakeS3(t, objects)
			src.pageSize, src.failPage = 30, tc.failPage
			dst, newClient := newFakeS3(t, map[string]string{})
			if tc.reject {
				dst.rejectKey = "*"
			}
			done := make(chan error, 1)
			go func() {
				verify, err := transferFiles(t.Context(), location{oldClient, "old", "fly-statics/app/1/0/"}, location{newClient, "new", "fly-statics/app/2/0/"})
				if err == nil {
					err = verify()
				}
				done <- err
			}()
			select {
			case err := <-done:
				if tc.want == "" {
					require.NoError(t, err)
					require.Len(t, dst.keys(), 61)
				} else {
					require.ErrorContains(t, err, tc.want)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("workers did not finish")
			}
			require.Len(t, src.keys(), 61)
		})
	}
}

func TestMoveFailedVerificationKeepsOriginalConfig(t *testing.T) {
	const path = "/fly-statics/app/1/0/"
	_, src := newFakeS3(t, map[string]string{"old" + path + "file": "file"})
	dest, dst := newFakeS3(t, map[string]string{})
	dest.dropWrites = true
	st := &fly.Static{TigrisBucket: "old", GuestPath: path}
	plan, err := PlanMove(addon("old"), "app", []*fly.Machine{{Config: &fly.MachineConfig{Statics: []*fly.Static{st}}}})
	require.NoError(t, err)
	err = plan.copySlots(moveContext(t), src, &DeployerState{app: &flaps.App{Name: "app"}, bucket: "new", s3: dst})
	require.ErrorContains(t, err, "changed")
	require.Equal(t, path, st.GuestPath)
	require.Equal(t, "old", st.TigrisBucket)
}

func TestMoveVerifiesRetriedCopy(t *testing.T) {
	const prefix = "/fly-statics/app/1/0/"
	const key = "old" + prefix + "assets/test.js"
	for _, tc := range []string{"lost response", "first conflict", "wrong marker", "wrong bytes", "wrong type", "read denied", "changed listing"} {
		t.Run(tc, func(t *testing.T) {
			src, from := newFakeS3(t, map[string]string{key: "abc"})
			src.contentTypes[key] = "text/javascript"
			dst, to := newFakeS3(t, map[string]string{})
			writes, reads := 0, 0
			var marker, storedPath string
			dst.beforeWrite = func() { writes++ }
			dst.afterWrite = func(w http.ResponseWriter, r *http.Request) {
				if tc == "first conflict" {
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
				marker = r.Header.Get("X-Amz-Meta-Fly-Statics-Upload")
				storedPath = strings.TrimPrefix(r.URL.Path, "/")
				if tc == "wrong bytes" {
					dst.objects[storedPath] = "xyz"
				}
				if tc == "wrong type" {
					dst.contentTypes[storedPath] = "text/plain"
				}
				panic(http.ErrAbortHandler)
			}
			dst.beforeRead = func(w http.ResponseWriter) bool {
				reads++
				if tc == "read denied" {
					w.WriteHeader(http.StatusForbidden)
					return true
				}
				if tc == "wrong marker" {
					marker = "different"
				}
				w.Header().Set("X-Amz-Meta-Fly-Statics-Upload", marker)
				if tc == "changed listing" {
					dst.objects[storedPath+".other"] = "extra"
				}

				return false
			}
			st := &fly.Static{GuestPath: prefix, TigrisBucket: "old"}
			plan, err := PlanMove(addon("old"), "app", []*fly.Machine{{Config: &fly.MachineConfig{Statics: []*fly.Static{st}}}})
			require.NoError(t, err)
			err = plan.copySlots(moveContext(t), from, &DeployerState{app: &flaps.App{Name: "app"}, bucket: "new", s3: to, releaseVersion: 1})
			require.Equal(t, map[string]string{key: "abc"}, src.objects)
			if tc == "first conflict" {
				require.Equal(t, 1, writes)
				require.Zero(t, reads)
			} else {
				require.Equal(t, 2, writes)
				require.Equal(t, 1, reads)
			}
			if tc == "lost response" {
				require.NoError(t, err)
				require.NotEmpty(t, marker)
				require.Equal(t, "new", st.TigrisBucket)
				require.Equal(t, "abc", dst.objects["new"+st.GuestPath+"assets/test.js"])
				return
			}
			if tc == "changed listing" {
				require.ErrorContains(t, err, "changed during the move")
			} else {
				require.ErrorContains(t, err, "PreconditionFailed")
			}
			require.Equal(t, prefix, st.GuestPath)
			require.Equal(t, "old", st.TigrisBucket)
		})
	}
}

func TestPushRetainsExistingAndPartialUploads(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, dir := range []string{"one", "two"} {
		require.NoError(t, os.MkdirAll(dir+"/assets", 0700))
		require.NoError(t, os.WriteFile(dir+"/assets/file.js", []byte("body"), 0600))
	}
	const live = "bucket/fly-statics/app/1/0/assets/file.js"
	fake, client := newFakeS3(t, map[string]string{live: "live", "bucket/fly-statics/app/10/0/file": "newer"})
	fake.rejectKey = "/1/assets/file.js"
	fake.injectKey = "bucket/other"
	d := &DeployerState{app: &flaps.App{Name: "app"}, bucket: "bucket", s3: client, releaseVersion: 1, originalStatics: []appconfig.Static{{GuestPath: "one"}, {GuestPath: "two"}}}
	for i := range 3 {
		d.appConfig = &appconfig.Config{}
		err := d.Push(moveContext(t))
		if i == 0 {
			require.ErrorContains(t, err, "PutObject")
			require.Empty(t, d.appConfig.Statics)
			fake.rejectKey = ""
		} else {
			require.NoError(t, err)
			require.Len(t, d.appConfig.Statics, 2)
			for _, st := range d.appConfig.Statics {
				require.Equal(t, "body", fake.objects["bucket"+st.GuestPath+"assets/file.js"])
			}
		}
		require.Len(t, fake.keys(), 4+2*i)
		require.Equal(t, "live", fake.objects[live])
		require.Equal(t, "other", fake.objects[fake.injectKey])
	}
}

func TestPushVerifiesConflictingWrite(t *testing.T) {
	for _, tc := range []string{"lost response", "first conflict", "same bytes, different upload", "changed bytes", "redirect", "read denied", "canceled", "empty file"} {
		t.Run(tc, func(t *testing.T) {
			t.Chdir(t.TempDir())
			require.NoError(t, os.Mkdir("public", 0700))
			body := "abc"
			if tc == "empty file" {
				body = ""
			}
			require.NoError(t, os.WriteFile("public/file", []byte(body), 0600))
			f, client := newFakeS3(t, map[string]string{})
			// Drop the first response after storing the file. The SDK must
			// retry the same PUT and hit the create-only condition.
			ctx, cancel := context.WithCancel(moveContext(t))
			defer cancel()
			writes, reads := 0, 0
			f.beforeWrite = func() { writes++ }
			var marker string
			f.afterWrite = func(w http.ResponseWriter, r *http.Request) {
				if tc == "empty file" {
					return
				}
				marker = r.Header.Get("X-Amz-Meta-Fly-Statics-Upload")
				if tc == "first conflict" {
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
				if tc == "changed bytes" {
					f.objects[strings.TrimPrefix(r.URL.Path, "/")] = "xyz"
				}
				panic(http.ErrAbortHandler)
			}
			f.beforeRead = func(w http.ResponseWriter) bool {
				reads++
				if tc == "canceled" {
					cancel()
				}
				if tc == "read denied" || tc == "canceled" {
					w.WriteHeader(http.StatusForbidden)
					return true
				}
				if tc != "same bytes, different upload" {
					w.Header().Set("X-Amz-Meta-Fly-Statics-Upload", marker)
				}
				if tc == "redirect" {
					w.Header().Set("X-Amz-Website-Redirect-Location", "/other")
				}

				return false
			}
			d := &DeployerState{
				app: &flaps.App{Name: "app"}, s3: client, bucket: "assets", releaseVersion: 1,
				appConfig: &appconfig.Config{}, originalStatics: []appconfig.Static{{GuestPath: "public", UrlPrefix: "/"}},
			}
			err := d.Push(ctx)
			require.Len(t, f.keys(), 1)
			if tc == "first conflict" || tc == "empty file" {
				require.Equal(t, 1, writes)
				require.Zero(t, reads)
			} else {
				require.Equal(t, 2, writes)
				require.Equal(t, 1, reads)
			}
			switch tc {
			case "lost response", "empty file":
				require.NoError(t, err)
				require.Len(t, d.appConfig.Statics, 1)
				require.Equal(t, body, f.objects["assets"+d.appConfig.Statics[0].GuestPath+"file"])
			case "canceled":
				require.ErrorIs(t, err, context.Canceled)
				require.Empty(t, d.appConfig.Statics)
			default:
				require.ErrorContains(t, err, "PreconditionFailed")
				require.Empty(t, d.appConfig.Statics)
				if tc == "changed bytes" {
					require.Equal(t, "xyz", f.objects[f.keys()[0]])
				}
			}
		})
	}
}
