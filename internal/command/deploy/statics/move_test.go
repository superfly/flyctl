package statics

import (
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeS3 is a minimal path-style S3 server which, like the real one, groups
// keys into common prefixes when a delimiter is given.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string]string // "bucket/key" -> content
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	query := r.URL.Query()

	switch {
	case r.Method == http.MethodGet && query.Get("list-type") == "2":
		type object struct{ Key string }
		type commonPrefix struct{ Prefix string }
		result := struct {
			XMLName        xml.Name `xml:"ListBucketResult"`
			Contents       []object
			CommonPrefixes []commonPrefix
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
			result.Contents = append(result.Contents, object{k})
		}
		_ = xml.NewEncoder(w).Encode(result)

	case r.Method == http.MethodGet:
		_, _ = io.WriteString(w, f.objects[bucket+"/"+key])

	case r.Method == http.MethodPut:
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
		f.objects[bucket+"/"+key] = string(content)

	case r.Method == http.MethodPost && query.Has("delete"):
		var req struct {
			Objects []struct{ Key string } `xml:"Object"`
		}
		if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, o := range req.Objects {
			delete(f.objects, bucket+"/"+o.Key)
		}
		_, _ = io.WriteString(w, "<DeleteResult></DeleteResult>")

	default:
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
	fake := &fakeS3{objects: objects}
	// TLS, like Tigris: the SDK only sends unseekable bodies over HTTPS.
	server := httptest.NewTLSServer(fake)
	t.Cleanup(server.Close)

	client := s3.New(s3.Options{
		BaseEndpoint: aws.String(server.URL),
		HTTPClient:   server.Client(),
		Region:       "auto",
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider("id", "secret", ""),
	})

	return fake, client
}

func TestTransferFilesCopiesNestedKeys(t *testing.T) {
	_, oldClient := newFakeS3(t, map[string]string{
		"old/fly-statics/app/3/0/index.html":    "<html></html>",
		"old/fly-statics/app/3/0/assets/app.js": "console.log(1)",
	})
	newFake, newClient := newFakeS3(t, map[string]string{})

	require.NoError(t, transferFiles(context.Background(), oldClient, "old", newClient, "new"))

	assert.Equal(t, map[string]string{
		"new/fly-statics/app/3/0/index.html":    "<html></html>",
		"new/fly-statics/app/3/0/assets/app.js": "console.log(1)",
	}, newFake.objects)
}

func TestDeleteDirectoryDeletesNestedKeys(t *testing.T) {
	fake, client := newFakeS3(t, map[string]string{
		"bucket/fly-statics/app/1/0/index.html":    "a",
		"bucket/fly-statics/app/1/0/assets/app.js": "b",
		"bucket/fly-statics/app/2/0/index.html":    "c",
	})
	deployer := &DeployerState{s3: client, bucket: "bucket"}

	require.NoError(t, deployer.deleteDirectory(context.Background(), "fly-statics/app/1"))

	assert.Equal(t, []string{"bucket/fly-statics/app/2/0/index.html"}, fake.keys())
}
